package machine

// DEVOLVER LA RAM DE LAS MÁQUINAS OCIOSAS.
//
// Una máquina encendida que nadie usa sigue ocupando lo que su invitado
// ensució la última vez que trabajó: la caché de los ficheros que leyó, los
// montones de sus procesos, y el propio VMM. Nada de eso hace falta en RAM
// mientras no la usen, pero el host no lo sabe: solo lo reclama cuando ya va
// justo, y entonces lo hace deprisa y a costa de quien esté trabajando.
//
// Con daemon.idle_reclaim, el vigilante actúa sobre una máquina que lleva
// IdleAfter quieta, en dos pasos. La máquina no se para ni se entera.
//
//  1. LA CACHÉ DEL INVITADO. Es casi todo lo que se puede recuperar (node
//     recién usado: 73 MiB propios, 66 de ellos caché de su disco) y está
//     repetida: el host tiene esos mismos ficheros en la suya. Se le pide al
//     agente que la suelte (soltarCacheInvitado) y el informe de páginas libres
//     del globo devuelve esas páginas al host (globo_informe.go). No usa
//     swap ni escribe nada en ningún sitio: lo que haga falta se vuelve a
//     leer de la imagen.
//
//     Salvo en la copia de un dorado que conserva más memoria de él que suya:
//     ahí la caché la comparten todas las copias, y soltarla haría que cada una
//     la leyera otra vez en memoria propia (medido con node: 20 MiB por copia
//     con la caché del dorado y 71 sin ella).
//  2. EL RESTO, A LA SWAP DEL HOST. En la vuelta siguiente, y solo si el modo y
//     la swap del host lo permiten, se pide al kernel (memory.reclaim del
//     cgroup de la máquina) que saque de RAM lo que quede: montones de
//     procesos, kernel del invitado, el propio VMM. Vuelve solo, por un fallo
//     de página, con el tope que su cgroup ya tiene (memory.swap.max); las
//     páginas limpias del dorado se releen del mem.file si hacen falta.
//
// Aparte, una vez por VMM y sin esperar a que esté quieto, se suelta su
// ejecutable (soltarBinarioVMM).
//
// QUIETA es más estricto que "sin peticiones": sin nada en curso por el daemon
// (exec, shell, ficheros, sesiones) y con el VMM gastando menos de cpuOciosaPct
// de un núcleo en TODAS las vueltas desde hace IdleAfter. Una con un puerto
// publicado y poco tráfico cuenta como quieta: no se para, y lo que se le quita
// vuelve solo.
//
// POR QUÉ "auto" NO DA EL SEGUNDO PASO CON SWAP EN DISCO. La memoria del invitado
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
	// binariosPorVuelta acota los ejecutables que se sueltan en una vuelta: son
	// 0,4 ms cada uno, y al readoptar muchas máquinas tocan todas a la vez.
	binariosPorVuelta = 32
	// reclamoCacheMinMiB es lo que tiene que haber crecido la memoria propia
	// de una máquina desde la última vez para volver a soltarle la caché: con
	// menos no compensa lo que tardará en leerla otra vez.
	reclamoCacheMinMiB = 12
	// esperaInforme es lo que se le da al invitado para avisar de lo que quedó
	// libre: el kernel informa de 1/16 de la lista cada 2 s. Antes de eso, el
	// segundo paso mandaría a la swap páginas que no son de nadie.
	esperaInforme = 40 * time.Second
	// reclamoSwapMaxPct: con la swap del host más llena que esto no se le
	// manda más. Lo que queda es para cuando el host lo necesite de verdad.
	reclamoSwapMaxPct = 50
)

// IdleReclaimConfig es la configuración del reclamo de ociosas.
type IdleReclaimConfig struct {
	Mode      string        // config.IdleReclaimAuto (o ""), On u Off
	IdleAfter time.Duration // 0 = reclamoOciosaDef
}

// pasoReclamo es por dónde va una máquina en su quietud.
type pasoReclamo int

const (
	pasoNada   pasoReclamo = iota
	pasoCache              // se le pidió soltar la caché
	pasoMedida             // no hacía falta, o ya se midió lo que le quedó
	pasoSwap               // se mandó el resto a la swap
)

// quietud es lo que el reclamo sabe de una máquina.
type quietud struct {
	cpu   time.Duration
	desde time.Time // desde cuándo se la ve quieta
	leida time.Time
	paso  pasoReclamo // por dónde va en esta quietud
	// soltada es cuándo se le pidió soltar la caché (pasoCache).
	soltada time.Time
	// binario: ya se soltó el ejecutable de su VMM (o no se puede).
	binario bool
	// base son los MiB propios que le quedaron tras soltar la caché. Pasa de
	// una quietud a la siguiente, no de un VMM a otro.
	base int64
}

// reclamoOciosas es el estado del reclamo. Solo lo toca el vigilante, salvo
// actuando; por eso no lleva cerrojo propio (lo protege pres.mu).
type reclamoOciosas struct {
	cfg      IdleReclaimConfig
	puesta   bool
	actuando bool
	vistas   map[string]*quietud
	motivo   string // por qué no se usa la swap; "" = se usa. Para avisar una vez.

	// Puntos de inyección de las pruebas; nil = los de verdad.
	swaps    func() ([]byte, error)
	reclamar func(dir string, bytes int64) error
	propia   func(pid int) (propia, deFichero int64)
	binario  func(pid int) error
}

// reclamoPendiente es una máquina a la que le toca un paso.
type reclamoPendiente struct {
	id   string
	swap bool // el segundo paso; si no, el de la caché
	// decidida es cuándo: si alguien la ha usado después, ya no toca.
	decidida time.Time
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

// motivoSinSwap dice por qué no toca el segundo paso en este host; "" = toca.
func (m *Manager) motivoSinSwap(r *reclamoOciosas) string {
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
	if s.totalKiB == 0 {
		// Sin swap, memory.reclaim solo podría soltar páginas del dorado.
		return "the host has no swap"
	}
	if r.cfg.Mode != config.IdleReclaimOn && !s.soloZram {
		return "the host swap is not zram (daemon.idle_reclaim=on uses it anyway)"
	}
	if s.usadaKiB*100 >= s.totalKiB*reclamoSwapMaxPct {
		return "the host swap is already " + strconv.Itoa(reclamoSwapMaxPct) + "% full"
	}
	return ""
}

// vueltaReclamo mira quién lleva quieta bastante y devuelve lo que toca hacer
// en esta vuelta. Si devuelve algo, quien llama DEBE acabar con
// reclamarOciosas, que libera la vuelta siguiente.
func (m *Manager) vueltaReclamo() []reclamoPendiente {
	m.pres.mu.Lock()
	defer m.pres.mu.Unlock()
	r := &m.ociosas
	if r.actuando || !r.puesta || r.cfg.Mode == config.IdleReclaimOff {
		return nil
	}
	motivo := m.motivoSinSwap(r)
	if motivo != r.motivo && r.cfg.Mode == config.IdleReclaimOn {
		if motivo != "" {
			log.Printf("idle reclaim: not using the host swap: %s", motivo)
		} else {
			log.Printf("idle reclaim: using the host swap")
		}
	}
	r.motivo = motivo
	sueltaCache := vmmDevuelveLibres(r.cfg.Mode)
	if motivo != "" && !sueltaCache {
		return nil
	}
	propia := r.propia
	if propia == nil {
		propia = memoriaPropiaMiB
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
		// Las del fondo están para contestar en el acto: se quedan como están.
		if mc.State == api.StateRunning && mc.PID > 0 && mc.Labels[api.LabelPool] == "" {
			vivas = append(vivas, viva{mc.ID, m.socket[mc.ID], mc.PID})
		}
	}
	m.mu.RUnlock()

	soltarBinario := r.binario
	if soltarBinario == nil {
		soltarBinario = soltarBinarioVMM
	}

	ahora := m.pres.now()
	nuevas := make(map[string]*quietud, len(vivas))
	var tocan []reclamoPendiente
	binarios := 0
	for _, v := range vivas {
		cpu, ok := cpuDe(v.pid, v.sock)
		if !ok {
			continue
		}
		q := r.vistas[v.id]
		switch {
		case q == nil || cpu < q.cpu:
			// Una lectura menor que la anterior es otro VMM con el mismo id
			// (se congeló y despertó entre vueltas): empieza de cero.
			q = &quietud{desde: ahora, base: memoriaPropiaBase}
		default:
			// Segunda vuelta que se ve este VMM, quieto o no: ya arrancó.
			if !q.binario && m.jailerJailed && binarios < binariosPorVuelta {
				binarios++
				q.binario = true
				if err := soltarBinario(v.pid); err != nil {
					log.Printf("idle reclaim: %s: keeping the VMM's executable in memory: %v", shortID(v.id), err)
				}
			}
			if !m.quieta(v.id, q, cpu, ahora) {
				q = &quietud{desde: ahora, base: q.base, binario: q.binario}
			}
		}
		q.cpu, q.leida = cpu, ahora
		nuevas[v.id] = q
		if len(tocan) >= reclamoPorVuelta || ahora.Sub(q.desde) < r.cfg.IdleAfter {
			continue
		}
		if q.paso == pasoNada {
			suya, deFichero := propia(v.pid)
			if sueltaCache && suya-q.base >= reclamoCacheMinMiB && suya > deFichero {
				q.paso, q.soltada = pasoCache, ahora
				tocan = append(tocan, reclamoPendiente{id: v.id, decidida: ahora})
				continue
			}
			q.paso = pasoMedida
		}
		if q.paso == pasoCache {
			if ahora.Sub(q.soltada) < esperaInforme {
				continue
			}
			q.base, _ = propia(v.pid)
			q.paso = pasoMedida
		}
		if q.paso == pasoMedida && motivo == "" {
			q.paso = pasoSwap
			tocan = append(tocan, reclamoPendiente{id: v.id, swap: true, decidida: ahora})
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

// reclamarOciosas da a cada máquina el paso que le toca.
func (m *Manager) reclamarOciosas(ctx context.Context, tocan []reclamoPendiente) {
	defer m.reclamoAcabado()
	for _, t := range tocan {
		if ctx.Err() != nil {
			return
		}
		if !t.swap {
			if mib := m.soltarCacheOciosa(ctx, t); mib > 0 {
				tel.ociosasCaches.Add(1)
				tel.ociosasCacheMiB.Add(int64(mib))
			}
			continue
		}
		mib, err := m.reclamarOciosa(ctx, t)
		if err != nil {
			log.Printf("idle reclaim: %s: %v", t.id, err)
			continue
		}
		if mib > 0 {
			tel.ociosasReclamadas.Add(1)
			tel.ociosasMiB.Add(mib)
		}
	}
}

// sigueOciosa es la máquina de t si nadie la ha usado desde que se decidió. Con
// el cerrojo de la máquina.
func (m *Manager) sigueOciosa(t reclamoPendiente) (*api.Machine, bool) {
	mc, ok := m.Get(t.id)
	enCurso, ultima, sesiones := m.Actividad(t.id)
	return mc, ok && mc.State == api.StateRunning && enCurso == 0 && sesiones == 0 && !ultima.After(t.decidida)
}

// soltarCacheOciosa pide al invitado de t que suelte su caché de página y
// devuelve los MiB que dice haber soltado. Con el cerrojo de la máquina, para
// no pisarse con un freeze o un commit; si otra operación la tiene, nada.
func (m *Manager) soltarCacheOciosa(ctx context.Context, t reclamoPendiente) int {
	soltar, ok := m.tryLock(t.id)
	if !ok {
		return 0
	}
	defer soltar()
	mc, ok := m.sigueOciosa(t)
	if !ok {
		return 0
	}
	return soltarCacheInvitado(ctx, mc)
}

// reclamarOciosa pide al kernel que saque de RAM lo del cgroup de t, a trozos,
// y devuelve cuántos MiB salieron. Se deja a medias, sin error, si la máquina
// deja de estar quieta u otra operación la tiene.
func (m *Manager) reclamarOciosa(ctx context.Context, t reclamoPendiente) (int64, error) {
	dir := m.dirCgroup(t.id)
	antes, _ := memoriaActual(dir) // 0 si ya no está: la borraron o la congelaron
	for falta := antes; falta > 0; falta -= reclamoTrozo {
		sigue, err := m.reclamarTrozo(ctx, t, dir)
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
func (m *Manager) reclamarTrozo(ctx context.Context, t reclamoPendiente, dir string) (bool, error) {
	soltar, ok := m.tryLock(t.id)
	if !ok {
		return false, nil
	}
	defer soltar()
	if _, ok := m.sigueOciosa(t); !ok || ctx.Err() != nil {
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
