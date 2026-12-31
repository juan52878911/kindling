//go:build !darwin

package machine

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/juan52878911/kindling/internal/fc"
	knet "github.com/juan52878911/kindling/internal/net"
)

// UN VMM EN ESPERA.
//
// Lanzar Firecracker (jailer, su chroot, el arranque del proceso hasta que
// abre la API) son 7-9 ms de los ~20 de un `run` desde un snapshot, y nada de
// eso depende de la petición. Al acabar una alta se lanza uno para la
// siguiente, dentro de una ranura de red del fondo: la ranura ya lleva el id de
// su futura máquina, y de él salen el netns, el jail, el cgroup y el directorio
// del almacén de discos.
//
// Aislamiento: es el mismo jailer, con los mismos argumentos, que lanzaría la
// alta. Espera sin invitado y con el jail sin ningún fichero de nadie; sirve a
// una sola máquina y muere con ella.
//
// Fiabilidad: tomarVMMEspera solo lo da si sigue vivo, en el netns de la
// máquina, con su directorio del almacén y con el binario de ahora. Si no, se
// mata y la alta lanza el suyo, como siempre. Si el daemon muere, el siguiente
// lo barre (barrerJails).
//
// Coste: un proceso de ~3 MiB por daemon, y solo mientras hay altas: a los
// vmmEsperaOcio sin ninguna se retira.

// vmmEsperaOcio es cuánto vive un VMM en espera que nadie toma.
var vmmEsperaOcio = 2 * time.Minute

// demoraVMMEspera es cuánto se espera, tras la última alta, para lanzar el de
// la siguiente. Lanzarlo a la vez que el primer exec de la recién creada le
// costaba a ese exec de 3 a 6 ms.
const demoraVMMEspera = 100 * time.Millisecond

// dirNetns es donde `ip netns` deja los namespaces con nombre. Sustituible en
// tests.
var dirNetns = "/var/run/netns"

// envVMMEspera=0 lo apaga.
const envVMMEspera = "KLING_SPARE_VMM"

type vmmEspera struct {
	pid     int
	proc    *os.Process // con pidfd: si muere y su PID se recicla, no se mata a otro
	sock    string
	enCg    bool
	binario os.FileInfo
	almacen os.FileInfo // su directorio en el almacén al lanzarlo; nil: no estaba montado
	soltar  func()      // la reserva de su directorio
	deThaw  bool        // el repuesto de una congelada (vmm_repuesto.go)
	desde   time.Time
}

// vmmsEspera es el estado del VMM en espera de un Manager. por lo tiene desde
// que está listo hasta que spawnJailed lo toma.
type vmmsEspera struct {
	mu         sync.Mutex
	por        map[string]*vmmEspera
	preparando bool
	cerrado    bool
	luego      *time.Timer

	// Los de las congeladas (vmm_repuesto.go).
	thaw    map[string]*vmmEspera
	turno   sync.Mutex     // se lanzan de uno en uno
	enVuelo sync.WaitGroup // los que se están lanzando
}

// reponerVMMEsperaLuego es reponerVMMEspera cuando lleve demoraVMMEspera sin
// haber altas. Lo llaman las altas al acabar.
func (m *Manager) reponerVMMEsperaLuego() {
	e := &m.vmmEspera
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.luego == nil {
		e.luego = time.AfterFunc(demoraVMMEspera, m.reponerVMMEspera)
	} else {
		e.luego.Reset(demoraVMMEspera)
	}
}

// reponerVMMEspera lanza, en segundo plano, el VMM de la próxima alta si no
// hay ya uno.
func (m *Manager) reponerVMMEspera() {
	f := m.fondoActivo()
	if f == nil || !m.jailerJailed || m.JailerBlocked != "" || os.Getenv(envVMMEspera) == "0" {
		return
	}
	e := &m.vmmEspera
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cerrado || e.preparando || len(e.por) > 0 {
		return
	}
	r := f.Apartar()
	if r == nil {
		return
	}
	e.preparando = true
	go func() {
		v, err := m.lanzarVMMEspera(r)
		e.mu.Lock()
		e.preparando = false
		if err == nil {
			if e.por == nil {
				e.por = map[string]*vmmEspera{}
			}
			e.por[r.ID] = v
		}
		e.mu.Unlock()
		if err != nil {
			log.Printf("warning: could not launch a spare VMM (machines launch their own): %v", err)
			_ = m.borrarJail(r.ID)
			m.limpiarVMMEspera(r.ID)
			f.Devolver(r, false)
			return
		}
		time.AfterFunc(vmmEsperaOcio, func() { f.Retirar(r.ID) })
		f.Devolver(r, true)
	}()
}

func (m *Manager) lanzarVMMEspera(r *knet.Ranura) (_ *vmmEspera, err error) {
	_, soltar, err := m.makeMachineDir(r.ID)
	if err != nil {
		return nil, err
	}
	v := &vmmEspera{soltar: soltar}
	defer func() {
		if err != nil {
			soltar()
		}
	}()
	if v.binario, err = m.binarioVMM(); err != nil {
		return nil, err
	}
	// El bind del almacén tiene que estar en el jail antes de lanzar jailer.
	if m.alm != nil && m.alm.estaListo() {
		if v.almacen, err = m.alm.adelantarInstancia(r.ID); err != nil {
			return nil, err
		}
	}
	// El techo de CPU y de memoria de la máquina los pone su alta.
	cg := m.cgroupParaLanzar(r.ID, 100, 0)
	if cg != nil {
		defer cg.Close()
	}
	v.pid, v.sock, v.enCg, err = m.spawnJailed(r.ID, r.Net, cg, func() error { return nil })
	if err != nil {
		return nil, err
	}
	if v.proc, err = os.FindProcess(v.pid); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err = m.waitSocket(ctx, fc.New(v.sock), r.ID, v.pid); err != nil {
		if v.proc.Kill() == nil {
			waitGone(v.pid, 2*time.Second) // su jail y su cgroup se borran a continuación
		}
		return nil, err
	}
	return v, nil
}

func (m *Manager) binarioVMM() (os.FileInfo, error) {
	ruta, err := exec.LookPath(m.fcBin)
	if err != nil {
		return nil, err
	}
	return os.Stat(ruta)
}

// sacarVMMEspera quita el de id del registro. nil si no lo hay.
func (m *Manager) sacarVMMEspera(id string) *vmmEspera {
	e := &m.vmmEspera
	e.mu.Lock()
	defer e.mu.Unlock()
	if v := e.thaw[id]; v != nil {
		delete(e.thaw, id)
		return v
	}
	v := e.por[id]
	delete(e.por, id)
	return v
}

// tomarVMMEspera da el VMM que esperaba con el id de esta máquina, o nil si no
// lo hay o no vale (entonces ya está muerto y su jail, borrado).
func (m *Manager) tomarVMMEspera(id string, n *knet.Net) *vmmEspera {
	v := m.sacarVMMEspera(id)
	if v == nil {
		return nil
	}
	v.soltar()
	motivo := m.vmmEsperaNoVale(id, n, v)
	if motivo == "" && v.deThaw {
		motivo = m.estrenarRepuesto(id)
	}
	if motivo != "" {
		log.Printf("%s: not using its spare VMM: %s", shortID(id), motivo)
		m.matarVMMEspera(id, v)
		return nil
	}
	_ = v.proc.Release()
	return v
}

func (m *Manager) vmmEsperaNoVale(id string, n *knet.Net, v *vmmEspera) string {
	// Su netns es el de la máquina, no uno que Setup rehízo con el mismo
	// nombre. De paso, el PID sigue siendo suyo y no uno reciclado.
	suyo, err := os.Stat(filepath.Join("/proc", strconv.Itoa(v.pid), "ns/net"))
	if err != nil {
		return "it is gone"
	}
	if de, err := os.Stat(filepath.Join(dirNetns, n.NS)); err != nil || !os.SameFile(suyo, de) {
		return "the network namespace changed"
	}
	if b, err := m.binarioVMM(); err != nil || !os.SameFile(b, v.binario) || !b.ModTime().Equal(v.binario.ModTime()) {
		return "the firecracker binary changed"
	}
	if m.alm != nil {
		d, err := os.Stat(m.alm.dirInstancia(id))
		if err == nil && (v.almacen == nil || !os.SameFile(d, v.almacen)) {
			return "its directory in the copy-on-write store changed"
		}
	}
	plazo := time.Second
	if v.deThaw {
		plazo = plazoPing // quien espera es el thaw
	}
	ctx, cancel := context.WithTimeout(context.Background(), plazo)
	defer cancel()
	if err := fc.New(v.sock).Ping(ctx); err != nil {
		return "its API does not answer: " + err.Error()
	}
	return ""
}

// descartarVMMEspera mata el de id, si lo hay, y quita lo que dejó. Para una
// ranura que se destruye y para una alta que falla antes de usarlo.
func (m *Manager) descartarVMMEspera(id string) {
	e := &m.vmmEspera
	// Hasta que su jail no está borrado, con el cerrojo: una alta lenta con
	// este id, al no encontrarlo, hace el suyo en el mismo sitio.
	e.mu.Lock()
	v := e.por[id]
	delete(e.por, id)
	if v != nil {
		m.matarVMMEspera(id, v)
	}
	e.mu.Unlock()
	if v != nil {
		v.soltar()
		m.limpiarVMMEspera(id)
	}
}

// limpiarVMMEspera quita el cgroup y los directorios de un id que no llegó a
// máquina.
func (m *Manager) limpiarVMMEspera(id string) {
	m.mu.RLock()
	_, esMaquina := m.byID[id]
	// Reservado: una alta está llenando ese directorio (la comprobación de un
	// volumen grande puede durar más que la ranura).
	enObras := m.reserved[id] > 0
	m.mu.RUnlock()
	if esMaquina || enObras {
		return // si la alta falla, lo demás lo borra ella
	}
	m.releaseCPU(id)
	_ = os.RemoveAll(m.dir(id))
	m.borrarOverlayAlmacen(id)
}

func (m *Manager) matarVMMEspera(id string, v *vmmEspera) {
	murio := true
	if v.proc.Kill() == nil {
		murio = waitGone(v.pid, 2*time.Second)
	}
	_ = v.proc.Release()
	if v.deThaw {
		m.olvidarRepuesto(id, murio)
	}
	if err := m.borrarJail(id); err != nil {
		log.Printf("warning: %v", err)
	}
}

// cerrarVMMEspera impide que se lance ninguno más. Los que haya mueren con su
// ranura (Fondo.Cerrar, que espera a la que se esté preparando).
func (m *Manager) cerrarVMMEspera() {
	e := &m.vmmEspera
	e.mu.Lock()
	e.cerrado = true
	e.mu.Unlock()
}

// barrerJails quita, al arrancar, los jails que no son de ninguna máquina: los
// del VMM en espera de un daemon que murió, o los de una alta o un borrado a
// medias; con ellos, su red. Va tras reconcile, que mata los VMMs sin dueño.
// Su directorio en machines/ se quita solo si no guarda más que la consola; con
// algo dentro, lo decide sweepMachineDirs.
func (m *Manager) barrerJails() {
	if m.barridoBloqueado() {
		return
	}
	entradas, err := os.ReadDir(filepath.Join(m.jailBase(), "firecracker"))
	if err != nil || len(entradas) == 0 {
		return
	}
	vivos := m.liveVMs()
	for _, e := range entradas {
		id := e.Name()
		if nombreSeguro(id) != nil || m.byID[id] != nil {
			continue
		}
		// reconcile lo acaba de matar; sin su jail ya no se le reconocería.
		if pid := vivos[id]; pid > 0 && !waitGone(pid, plazoMuerte) {
			log.Printf("warning: the orphan VMM of %s (pid %d) is still alive: keeping its jail", shortID(id), pid)
			continue
		}
		if err := m.borrarJail(id); err != nil {
			log.Printf("warning: %v", err)
			continue
		}
		// El barrido de redes corrió con el VMM aún vivo y se la dejó.
		if ns := nsName(id); m.redEsPropia(ns) && !m.ranuraPropia(ns) {
			borrarNamespace(ns)
			m.olvidarRedPropia(ns)
		}
		_ = os.Remove(filepath.Join(m.dir(id), "firecracker.log"))
		_ = os.Remove(m.dir(id))
	}
}
