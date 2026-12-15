package machine

// DEVOLVER LA RAM DE LAS MÁQUINAS OCIOSAS.
//
// Una máquina encendida que nadie usa sigue ocupando lo que su invitado
// ensució la última vez que trabajó: la caché de los ficheros que leyó, los
// montones de sus procesos, y el propio VMM. Nada de eso hace falta en RAM
// mientras no la usen, pero el host no lo sabe: solo lo reclama cuando ya va
// justo, y entonces lo hace deprisa y a costa de quien esté trabajando.
//
// Con daemon.idle_reclaim, el vigilante pide al kernel (memory.reclaim del
// cgroup de la máquina) que saque de RAM lo que tenga una máquina que lleva
// IdleAfter quieta. La máquina no se para ni se entera: lo que vuelva a tocar
// vuelve solo, por un fallo de página. Lo anónimo va a la swap del host, con el
// tope que su cgroup ya tiene (memory.swap.max); las páginas limpias del dorado
// que comparte con otras copias no se sueltan, porque siguen mapeadas en ellas.
//
// QUIETA es más estricto que "sin peticiones": sin nada en curso por el daemon
// (exec, shell, ficheros, sesiones) y con el VMM gastando menos de cpuOciosaPct
// de un núcleo en TODAS las vueltas desde hace IdleAfter. Así vale también para
// las que publican puertos, cuyo tráfico el daemon no ve.
//
// POR QUÉ "auto" NO LO ENCIENDE CON SWAP EN DISCO. La memoria del invitado
// puede llevar secretos, y en un disco sin cifrar sobrevivirían al apagado. El
// host ya puede llevarla ahí bajo presión (SECURITY.md), pero hacerlo por
// costumbre es otra cosa y lo decide quien administra el host ("on"). Con zram
// la swap es RAM comprimida: no llega a ningún disco, y "auto" lo enciende.

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
	"github.com/juan52878911/kindling/pkg/config"
)

const (
	// reclamoOciosaDef es lo que una máquina tiene que llevar quieta.
	reclamoOciosaDef = 2 * time.Minute
	// reclamoTrozo es lo que se pide de una vez. Entre trozos se suelta el
	// cerrojo de la máquina y se mira si alguien la pide: en un host con la
	// swap lenta, una petición no espera más que a un trozo.
	reclamoTrozo = 16 << 20
	// reclamoPorVuelta acota las máquinas de una vuelta: el reclamo cuenta
	// como espera por memoria en el PSI del host, que es lo que miran la
	// admisión y la reacción a la presión.
	reclamoPorVuelta = 4
	// reclamoSwapMaxPct: con la swap del host más llena que esto no se le
	// manda más. Lo que queda es para cuando el host lo necesite de verdad.
	reclamoSwapMaxPct = 50
)

// IdleReclaimConfig es la configuración del reclamo de ociosas.
type IdleReclaimConfig struct {
	Mode      string        // config.IdleReclaimAuto (o ""), On u Off
	IdleAfter time.Duration // 0 = reclamoOciosaDef
}

// quietud es lo que el reclamo sabe de una máquina.
type quietud struct {
	cpu   time.Duration
	desde time.Time // desde cuándo se la ve quieta
	leida time.Time
	hecha bool // ya se reclamó en esta quietud
}

// reclamoOciosas es el estado del reclamo. Solo lo toca el vigilante, salvo
// actuando; por eso no lleva cerrojo propio (lo protege pres.mu).
type reclamoOciosas struct {
	cfg      IdleReclaimConfig
	puesta   bool
	actuando bool
	vistas   map[string]*quietud
	motivo   string // por qué no se reclama; "" = se reclama. Para avisar una vez.

	// Puntos de inyección de las pruebas; nil = los de verdad.
	swaps    func() ([]byte, error)
	reclamar func(dir string, bytes int64) error
}

// SetIdleReclaim fija la configuración. Se llama al arrancar el daemon.
func (m *Manager) SetIdleReclaim(c IdleReclaimConfig) {
	if c.IdleAfter <= 0 {
		c.IdleAfter = reclamoOciosaDef
	}
	m.pres.mu.Lock()
	m.ociosas.cfg, m.ociosas.puesta = c, true
	m.pres.mu.Unlock()
}

// estadoSwap es lo que dice /proc/swaps.
type estadoSwap struct {
	totalKiB, usadaKiB int64
	soloZram           bool // hay swap y toda es zram
}

func leerSwaps(b []byte) (e estadoSwap) {
	lineas := strings.Split(strings.TrimSpace(string(b)), "\n")
	e.soloZram = len(lineas) > 1
	for _, l := range lineas[min(1, len(lineas)):] {
		f := strings.Fields(l)
		if len(f) < 4 {
			continue
		}
		tot, err1 := strconv.ParseInt(f[2], 10, 64)
		us, err2 := strconv.ParseInt(f[3], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		e.totalKiB += tot
		e.usadaKiB += us
		// Dentro de un contenedor el nombre es "none": no se sabe qué hay
		// debajo, así que cuenta como disco.
		if !strings.HasPrefix(filepath.Base(f[0]), "zram") {
			e.soloZram = false
		}
	}
	return e
}

// motivoNoReclamar dice por qué no toca reclamar en este host; "" = toca.
func (m *Manager) motivoNoReclamar(r *reclamoOciosas) string {
	if !r.puesta || r.cfg.Mode == config.IdleReclaimOff {
		return "off"
	}
	if m.cgroupRoot == "" || !m.cgroupMemoria {
		return "this host has no per-machine memory cgroup"
	}
	leer := r.swaps
	if leer == nil {
		leer = func() ([]byte, error) { return os.ReadFile("/proc/swaps") }
	}
	b, err := leer()
	if err != nil {
		return "cannot read /proc/swaps"
	}
	s := leerSwaps(b)
	if r.cfg.Mode != config.IdleReclaimOn && !s.soloZram {
		return "the host swap is not zram (daemon.idle_reclaim=on uses it anyway)"
	}
	if s.totalKiB > 0 && s.usadaKiB*100 >= s.totalKiB*reclamoSwapMaxPct {
		return "the host swap is already " + strconv.Itoa(reclamoSwapMaxPct) + "% full"
	}
	return ""
}

// vueltaReclamo mira quién lleva quieta bastante y devuelve las que toca
// reclamar en esta vuelta. Si devuelve alguna, quien llama DEBE acabar con
// reclamarOciosas, que libera la vuelta siguiente.
func (m *Manager) vueltaReclamo() []string {
	m.pres.mu.Lock()
	defer m.pres.mu.Unlock()
	r := &m.ociosas
	if r.actuando {
		return nil
	}
	motivo := m.motivoNoReclamar(r)
	if motivo != r.motivo && motivo != "off" && r.cfg.Mode == config.IdleReclaimOn {
		if motivo != "" {
			log.Printf("idle reclaim: paused: %s", motivo)
		} else {
			log.Printf("idle reclaim: resumed")
		}
	}
	r.motivo = motivo
	if motivo != "" {
		r.vistas = nil
		return nil
	}
	cpuDe := m.pres.cpuDe
	if cpuDe == nil {
		cpuDe = func(pid int, sock string) (time.Duration, bool) {
			u, ok := cpuVMM(pid, sock)
			return u.total, ok
		}
	}
	type viva struct {
		id, sock string
		pid      int
	}
	var vivas []viva
	m.mu.RLock()
	for _, mc := range m.byID {
		if mc.State == api.StateRunning && mc.PID > 0 {
			vivas = append(vivas, viva{mc.ID, m.socket[mc.ID], mc.PID})
		}
	}
	m.mu.RUnlock()

	ahora := m.pres.now()
	nuevas := make(map[string]*quietud, len(vivas))
	var tocan []string
	for _, v := range vivas {
		cpu, ok := cpuDe(v.pid, v.sock)
		if !ok {
			continue
		}
		q := r.vistas[v.id]
		// Una lectura menor que la anterior es otro VMM con el mismo id (se
		// congeló y despertó entre vueltas): empieza de cero.
		if q == nil || cpu < q.cpu || !m.quieta(v.id, q, cpu, ahora) {
			q = &quietud{desde: ahora}
		}
		q.cpu, q.leida = cpu, ahora
		nuevas[v.id] = q
		if !q.hecha && len(tocan) < reclamoPorVuelta && ahora.Sub(q.desde) >= r.cfg.IdleAfter {
			q.hecha = true
			tocan = append(tocan, v.id)
		}
	}
	r.vistas = nuevas
	r.actuando = len(tocan) > 0
	return tocan
}

// quieta dice si la máquina id sigue quieta desde la vuelta anterior.
func (m *Manager) quieta(id string, q *quietud, cpu time.Duration, ahora time.Time) bool {
	enCurso, ultima, sesiones := m.Actividad(id)
	if enCurso > 0 || sesiones > 0 || ultima.After(q.desde) {
		return false
	}
	return float64(cpu-q.cpu) < float64(ahora.Sub(q.leida))*cpuOciosaPct/100
}

// vigilarOciosas es lo que el vigilante llama en cada vuelta.
func (m *Manager) vigilarOciosas(ctx context.Context) {
	tocan := m.vueltaReclamo()
	if len(tocan) == 0 {
		return
	}
	if !m.lanzarVigilante(ctx, func(ctx context.Context) { m.reclamarOciosas(ctx, tocan) }) {
		m.reclamoAcabado()
	}
}

func (m *Manager) reclamoAcabado() {
	m.pres.mu.Lock()
	m.ociosas.actuando = false
	m.pres.mu.Unlock()
}

// reclamarOciosas saca de RAM lo que tienen las máquinas ids.
func (m *Manager) reclamarOciosas(ctx context.Context, ids []string) {
	defer m.reclamoAcabado()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		mib, err := m.reclamarOciosa(ctx, id)
		if err != nil {
			log.Printf("idle reclaim: %s: %v", id, err)
			continue
		}
		tel.ociosasReclamadas.Add(1)
		tel.ociosasMiB.Add(mib)
	}
}

// reclamarOciosa pide al kernel que saque de RAM lo del cgroup de id, a trozos,
// y devuelve cuántos MiB salieron. Se deja a medias, sin error, si la máquina
// deja de estar quieta u otra operación la tiene.
func (m *Manager) reclamarOciosa(ctx context.Context, id string) (int64, error) {
	dir := m.dirCgroup(id)
	antes, ok := memoriaActual(dir)
	if !ok {
		return 0, errors.New("cannot read the memory of its cgroup")
	}
	_, empezo, _ := m.Actividad(id)
	for falta := antes; falta > 0; falta -= reclamoTrozo {
		sigue, err := m.reclamarTrozo(ctx, id, dir, empezo)
		if err != nil {
			return 0, err
		}
		if !sigue {
			break
		}
	}
	despues, ok := memoriaActual(dir)
	if !ok || despues > antes {
		return 0, nil
	}
	return (antes - despues) >> 20, nil
}

// reclamarTrozo reclama un trozo con el cerrojo de la máquina, para no pisarse
// con un freeze, un commit o un rm. false = no hay que seguir.
func (m *Manager) reclamarTrozo(ctx context.Context, id, dir string, empezo time.Time) (bool, error) {
	soltar, ok := m.tryLock(id)
	if !ok {
		return false, nil
	}
	defer soltar()
	mc, ok := m.Get(id)
	enCurso, ultima, sesiones := m.Actividad(id)
	if !ok || ctx.Err() != nil || mc.State != api.StateRunning || enCurso > 0 || sesiones > 0 || ultima.After(empezo) {
		return false, nil
	}
	reclamar := m.ociosas.reclamar
	if reclamar == nil {
		reclamar = reclamarCgroup
	}
	err := reclamar(dir, reclamoTrozo)
	// EAGAIN: no llegó a lo pedido. Es como acaba siempre: ya no queda nada
	// que se pueda sacar, o se llenó la swap que tiene permitida. EINTR: lo que
	// queda vuelve tan deprisa como sale (plazoReclamo).
	if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR) || errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// memoriaActual es memory.current del cgroup dir, en bytes.
func memoriaActual(dir string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(readFile(filepath.Join(dir, "memory.current"))), 10, 64)
	return n, err == nil
}
