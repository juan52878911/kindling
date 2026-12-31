package machine

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/juan52878911/kindling/internal/fc"
	"github.com/juan52878911/kindling/pkg/api"
)

// EL NIVEL "PAUSADA".
//
// Entre running (gasta CPU y RAM) y warm (congelada: su memoria en disco, sin
// proceso) hay un punto intermedio: el VMM sigue vivo con los vCPU parados
// (PATCH /vm Paused de Firecracker). No gasta CPU, retiene la RAM que el
// invitado ya tocó (~25 MiB de RSS una tarea Chispa, casi todo caché de página
// del mem.file compartible), y despertarla es solo reanudar: sin VMM nuevo,
// sin LoadSnapshot, sin fallos de página. Lo decide el planificador para lo
// pequeño y popular, con presupuesto de memoria (ver pkg/scheduler, pausar), y
// una pausada que se enfría se congela de verdad. docs/despertar.md tiene las
// cifras.
//
// Lo que NO es: un sitio donde dejar una máquina para siempre. Una pausada
// cuenta como viva para el vigilante, el TTL y la reconciliación (si su VMM
// muere, se trata como una running que muere), y Freeze, Stop y Remove la
// aceptan.

// Pause pausa una máquina running sin volcarla.
func (m *Manager) Pause(ctx context.Context, ref string) (*api.Machine, error) {
	mc, ok := m.Get(ref)
	if !ok {
		return nil, noExiste(ref)
	}
	defer m.lock(mc.ID)()
	cur, ok := m.Get(mc.ID)
	if !ok {
		return nil, noExiste(ref)
	}
	if cur.State == api.StatePaused {
		return cur, nil
	}
	if cur.State != api.StateRunning {
		return nil, estadoInvalido("only a running machine can be paused (it is %s)", cur.State)
	}
	if err := m.sinReanudar(cur); err != nil {
		return nil, err
	}
	// Las carpetas vivas hablan con el invitado: pausado no contestaría y su
	// sesión caería por keepalive. No merece la pena: se congela o se deja.
	if hasLiveShares(cur) {
		return nil, estadoInvalido("machine %s has live shared folders; freeze it instead of pausing it", cur.Name)
	}
	m.mu.RLock()
	sock := m.socket[mc.ID]
	m.mu.RUnlock()
	if sock == "" {
		return nil, fmt.Errorf("no socket for %s", mc.ID)
	}
	start := time.Now()
	apretado := m.apretarAntesDePausar(ctx, cur)
	if err := fc.New(sock).Pause(ctx); err != nil {
		m.reanudarTrasPausaFallida(ctx, cur, sock, err)
		return nil, fmt.Errorf("pausing: %w", err)
	}

	m.mu.Lock()
	live := m.byID[mc.ID]
	if live == nil {
		m.mu.Unlock()
		return nil, retiradaDurante(mc.Name, "paused")
	}
	now := time.Now()
	live.State = api.StatePaused
	live.FrozenAt = &now
	m.persist()
	out := *live
	m.mu.Unlock()
	m.invalidarSesiones(mc.ID, "paused")

	msg := fmt.Sprintf("paused in %.1f ms (VMM kept, RAM retained)", msDesde(time.Since(start)))
	if apretado > 0 {
		msg = fmt.Sprintf("paused in %.1f ms (VMM kept; the guest handed back ~%d MiB first)", msDesde(time.Since(start)), apretado)
	}
	m.bus.Publish(api.Event{Time: now, Type: api.EvFrozen, ID: mc.ID, Name: mc.Name, Message: msg})
	return &out, nil
}

// reanudarTrasPausaFallida reanuda mc tras un Pause que devolvió error (M4),
// como Freeze: la pausa pudo llegar al VMM aunque la respuesta no (un ctx
// cortado, un plazo), y sin esto la máquina quedaba en pausa figurando como
// running, sin que el vigilante lo viera porque el proceso vive. Sin el ctx
// de quien pidió la pausa, que puede ser justo lo que se cortó. Si tampoco
// se puede reanudar y no se sabe si la pausa llegó (no la rechazó el VMM),
// queda pendiente para el vigilante con la transición freezing, como tras un
// volcado fallido (reanudar_pendiente.go).
func (m *Manager) reanudarTrasPausaFallida(ctx context.Context, mc *api.Machine, sock string, causa error) {
	rerr := fc.New(sock).ConPlazo(plazoReintento).Resume(context.WithoutCancel(ctx))
	// Despierta seguro: se reanudó, el VMM rechazó la pausa (no llegó a
	// pausar) o rechazó la reanudación (M2). Un VMM que contesta y rechaza
	// el Resume como petición inválida no está en pausa: en pausa lo habría
	// aceptado. Antes solo se miraba causa, y un Pause cortado por plazo
	// seguido de ese rechazo dejaba pendiente a una máquina sana, que a los
	// diez minutos pasaba a failed.
	if rerr == nil || errorDelVMM(causa) || rechazoDelVMM(rerr) {
		return
	}
	log.Printf("pause %s failed (%v) and resuming it failed too (%v): the watcher will retry", mc.Name, causa, rerr)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reanudaciones == nil {
		m.reanudaciones = map[string]reanudacion{}
	}
	if m.transicion == nil {
		m.transicion = map[string]string{}
	}
	pid := mc.PID
	if live := m.byID[mc.ID]; live != nil {
		pid = live.PID
	}
	m.reanudaciones[mc.ID] = reanudacion{pid: pid, desde: time.Now(),
		causa: fmt.Sprintf("pause failed (%v) and could not resume it either: %v", causa, rerr)}
	m.transicion[mc.ID] = api.TransitionFreezing
}

// reanudarLocked despierta una pausada: Resume y, en el caso normal, nada más
// en el camino de quien la despierta. Es la misma máquina sin clones, así que
// no hace falta entropía nueva; el reloj sí: con kling-hv el contador del
// invitado se para durante la pausa y vuelve atrasado lo que duró. Se pone en
// hora en segundo plano (resyncTrasReanudar), y el agente solo lo toca si va
// desfasado. Si el host durmió desde que se pausó (M8), antes de devolverla:
// dormido, el reloj del invitado no avanza con ningún VMM.
// Se llama con el candado de la máquina tomado.
func (m *Manager) reanudarLocked(ctx context.Context, mc *api.Machine, crono *cronoFases) (*api.Machine, error) {
	// Antes de nada, si el host durmió y nadie lo ha visto aún: es lo que
	// apunta cuándo (y resincroniza las que corren).
	m.revisarSueno(ctx)
	m.mu.RLock()
	sock := m.socket[mc.ID]
	m.mu.RUnlock()
	if sock == "" {
		return nil, fmt.Errorf("no socket for %s", mc.ID)
	}
	if err := fc.New(sock).Resume(ctx); err != nil {
		return nil, fmt.Errorf("resuming: %w", err)
	}
	if crono != nil {
		crono.marca(&crono.p.LoadMS)
	}
	m.mu.Lock()
	live := m.byID[mc.ID]
	if live == nil {
		m.mu.Unlock()
		return nil, retiradaDurante(mc.Name, "resumed")
	}
	now := time.Now()
	live.State = api.StateRunning
	live.StartedAt = &now
	live.FrozenAt = nil
	live.Hold = ""
	m.persist()
	out := *live
	m.mu.Unlock()
	if m.reloj.pausaAntesDelSueno(mc.FrozenAt) {
		// Sin el ctx de quien despierta: reanudada, el reloj tiene que quedar
		// bien aunque se vaya (resyncGuest lleva su plazo). Un agente que
		// sabe que reanudar no es restaurar no sube la generación.
		m.resyncGuest(context.WithoutCancel(ctx), mc.ID, "", m.kindSinRestaurar(mc.ID))
	} else {
		m.resyncTrasReanudar(mc.ID)
	}
	return &out, nil
}

// rechazoDelVMM dice si err es una respuesta 4xx del VMM: contestó y no
// aceptó la petición. Un 5xx o un error de transporte no dicen en qué estado
// quedó el invitado.
func rechazoDelVMM(err error) bool {
	if !errorDelVMM(err) {
		return false
	}
	// "firecracker METODO RUTA: 400 Bad Request[: motivo]" (fc.errorDeFirecracker).
	partes := strings.SplitN(err.Error(), ": ", 3)
	return len(partes) >= 2 && len(partes[1]) >= 3 && partes[1][0] == '4'
}
