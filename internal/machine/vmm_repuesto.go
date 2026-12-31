//go:build !darwin

package machine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/juan52878911/kindling/internal/fc"
	knet "github.com/juan52878911/kindling/internal/net"
	"github.com/juan52878911/kindling/pkg/api"
)

// EL VMM DE REPUESTO DE UNA CONGELADA (KLING_THAW_SPARE=1; apagado por defecto).
//
// Es el VMM en espera de las altas (vmm_espera.go) para el thaw: al acabar un
// freeze se lanza el Firecracker con el que esa máquina va a despertar, y el
// thaw se ahorra jailer y el arranque del proceso. Cuesta la RAM de un proceso
// por máquina congelada y la CPU de lanzarlo en cada freeze.
//
// Aislamiento: el mismo jailer, usuario, cgroup con sus techos, seccomp y netns
// que lanzaría el thaw. Hasta que el thaw lo toma, su jaula no tiene ni el
// volcado ni el disco de la máquina, ni enlaces ni montajes. Lleva el id de su
// máquina: no puede servir a otra.
//
// Que nadie lo tome por la máquina despierta: su PID se apunta como el de un
// VMM que un freeze dejó vivo (apuntarVMMDeCongelado). Con esa marca, un daemon
// que arranca lo mata en vez de readoptarlo, y un thaw que no lo tenga en su
// registro, también. El thaw la quita al tomarlo; si el daemon muere antes de
// cargar el volcado, el VMM contesta que no ha arrancado nada (estadoNoArrancado).
//
// Vida: muere con la red de la máquina (desmontarRed: stop, rm, un thaw fallido
// o redDormidaMax congelada), con el daemon que se cierra, o al ceder su sitio
// a otro si se llega al tope.

const (
	envRepuesto    = "KLING_THAW_SPARE"
	envRepuestoMax = "KLING_THAW_SPARE_MAX"

	repuestosMax = 16

	// repuestoMiB es lo que se le pide al host por encima de su suelo de memoria
	// libre para lanzar uno: ocupa ~2 MiB, y otros tantos al arrancar.
	repuestoMiB = 4

	// consolaRepuesto es la consola de un repuesto hasta que se estrena: la de
	// la máquina sigue siendo la de su última ejecución.
	consolaRepuesto = "firecracker-repuesto.log"
)

// repuestoCede es lo que un repuesto lleva esperando, como poco, antes de ceder
// su sitio: en una tanda de freezes mayor que el tope, lanzar cada uno para
// matarlo al siguiente gastaría CPU en nada.
var repuestoCede = time.Minute

// topeRepuestos es cuántos puede haber a la vez; 0: apagado.
func topeRepuestos() int {
	if os.Getenv(envRepuesto) != "1" {
		return 0
	}
	if n, err := strconv.Atoi(os.Getenv(envRepuestoMax)); err == nil && n > 0 {
		return n
	}
	return repuestosMax
}

// repuestoLuego lanza el repuesto de id cuando pase demoraVMMEspera: un thaw
// inmediato no compite con él por la CPU ni lo espera.
func (m *Manager) repuestoLuego(id string) {
	if topeRepuestos() == 0 || !m.jailerJailed {
		return
	}
	time.AfterFunc(demoraVMMEspera, func() { m.prepararRepuesto(id) })
}

// prepararRepuesto lanza el repuesto de id si sigue congelada, nadie la tiene
// tomada y hay sitio. Con el cerrojo de la máquina: un thaw que llegue a la vez
// espera lo que falte, que es menos que lanzar el suyo.
func (m *Manager) prepararRepuesto(id string) {
	e := &m.vmmEspera
	e.mu.Lock()
	if e.cerrado {
		e.mu.Unlock()
		return
	}
	e.enVuelo.Add(1)
	e.mu.Unlock()
	defer e.enVuelo.Done()
	e.turno.Lock()
	defer e.turno.Unlock()
	soltar, ok := m.tryLock(id)
	if !ok {
		return
	}
	defer soltar()
	mc, ok := m.get(id)
	if !ok || mc.State != api.StateWarm || m.JailerBlocked != "" {
		return
	}
	n := knet.Plan(mc.NetIndex, id)
	if availableMiB() < minFreeMiB()+repuestoMiB {
		return // lo que hace falta es RAM
	}
	if !redConservada(m, n, id) || m.vmmVivoDe(id) > 0 || !m.sitioParaRepuesto() {
		return
	}
	v, err := m.lanzarRepuesto(mc, n)
	if err != nil {
		log.Printf("warning: %s: could not launch the spare VMM of its next thaw (it launches its own): %v", mc.Name, err)
		return
	}
	e.mu.Lock()
	if e.thaw == nil {
		e.thaw = map[string]*vmmEspera{}
	}
	e.thaw[id] = v
	e.mu.Unlock()
}

// sitioParaRepuesto dice si cabe uno más. En el tope, cede el más antiguo.
func (m *Manager) sitioParaRepuesto() bool {
	e := &m.vmmEspera
	e.mu.Lock()
	var viejo string
	for id, v := range e.thaw {
		if viejo == "" || v.desde.Before(e.thaw[viejo].desde) {
			viejo = id
		}
	}
	cabe := len(e.thaw) < topeRepuestos()
	cede := !cabe && viejo != "" && time.Since(e.thaw[viejo].desde) >= repuestoCede
	e.mu.Unlock()
	if !cede {
		return cabe
	}
	soltar, ok := m.tryLock(viejo)
	if !ok {
		return false
	}
	defer soltar()
	m.descartarRepuesto(viejo)
	return true
}

func (m *Manager) lanzarRepuesto(mc *api.Machine, n *knet.Net) (_ *vmmEspera, err error) {
	id := mc.ID
	v := &vmmEspera{deThaw: true, desde: time.Now(), soltar: func() {}}
	if v.binario, err = m.binarioVMM(); err != nil {
		return nil, err
	}
	if src, _ := m.bindAlmacen(id); src != "" {
		if !m.montaEnVMM() {
			return nil, errors.New("this kernel can't mount its disk into a VMM that is already running")
		}
		if v.almacen, err = os.Stat(src); err != nil {
			return nil, err
		}
	}
	techo := mc.CPUPct
	if techo <= 0 {
		techo = techoDelDaemon(mc.VCPUs)
	}
	cg := m.cgroupParaLanzar(id, techo, memoriaCgroup(mc))
	if cg != nil {
		defer cg.Close()
	}
	nada := func() error { return nil }
	v.pid, v.sock, v.enCg, err = m.lanzarEnjaulado(id, n, cg, consolaRepuesto, false, nada)
	if err != nil {
		m.olvidarRepuesto(id, true)
		_ = m.borrarJail(id)
		return nil, err
	}
	m.apuntarVMMDeCongelado(id, v.pid)
	if v.proc, err = os.FindProcess(v.pid); err != nil {
		return nil, err // la marca queda: lo mata quien venga
	}
	defer func() {
		if err != nil {
			m.matarVMMEspera(id, v)
		}
	}()
	if !v.enCg {
		if aviso := m.limitCPU(id, v.pid, techo, memoriaCgroup(mc)); aviso != "" {
			return nil, errors.New(aviso)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err = m.waitSocket(ctx, fc.New(v.sock), id, v.pid); err != nil {
		return nil, fmt.Errorf("its API: %w", err)
	}
	return v, nil
}

// esRepuesto dice si pid es el repuesto de id, aún sin estrenar.
func (m *Manager) esRepuesto(id string, pid int) bool {
	e := &m.vmmEspera
	e.mu.Lock()
	defer e.mu.Unlock()
	v := e.thaw[id]
	return v != nil && v.pid == pid
}

// estrenarRepuesto lo convierte en el VMM de su máquina: su consola pasa a ser
// la de ella y deja de estar apuntado como sobrante. Devuelve por qué no se pudo.
func (m *Manager) estrenarRepuesto(id string) string {
	dir := m.dir(id)
	if err := os.Rename(filepath.Join(dir, consolaRepuesto), filepath.Join(dir, consolaVMM)); err != nil {
		return "its console: " + err.Error()
	}
	m.olvidarVMMDeCongelado(id)
	return ""
}

// olvidarRepuesto quita lo que un repuesto dejó en el directorio de su máquina.
// Si no murió, la marca de su PID se queda para quien vuelva a intentarlo.
func (m *Manager) olvidarRepuesto(id string, murio bool) {
	_ = os.Remove(filepath.Join(m.dir(id), consolaRepuesto))
	if murio {
		m.olvidarVMMDeCongelado(id)
	}
}

// descartarRepuesto mata el de id, si lo hay. Con el cerrojo del registro hasta
// que su jaula no está borrada: un thaw que no lo encuentre hace la suya en el
// mismo sitio.
func (m *Manager) descartarRepuesto(id string) {
	e := &m.vmmEspera
	e.mu.Lock()
	defer e.mu.Unlock()
	if v := e.thaw[id]; v != nil {
		delete(e.thaw, id)
		m.matarVMMEspera(id, v)
	}
}

// cerrarRepuestos mata los que queden al cerrar el daemon. Tras
// cerrarVMMEspera, que impide lanzar más.
func (m *Manager) cerrarRepuestos() {
	e := &m.vmmEspera
	e.enVuelo.Wait()
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, v := range e.thaw {
		delete(e.thaw, id)
		m.matarVMMEspera(id, v)
	}
}
