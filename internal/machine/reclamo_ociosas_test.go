package machine

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
	"github.com/juan52878911/kindling/pkg/config"
)

const (
	swapsZram  = "Filename Type Size Used Priority\n/dev/zram0 partition 1000000 1000 100\n"
	swapsDisco = "Filename Type Size Used Priority\n/dev/sda2 partition 1000000 1000 -2\n"
	swapsNada  = "Filename Type Size Used Priority\n"
)

func TestLeerSwaps(t *testing.T) {
	for _, c := range []struct {
		nombre, texto string
		zram          bool
		total         int64
	}{
		{"zram", swapsZram, true, 1000000},
		{"disco", swapsDisco, false, 1000000},
		{"sin swap", swapsNada, false, 0},
		{"las dos", swapsZram + "/dev/sda2 partition 500 0 -2\n", false, 1000500},
		{"contenedor", "Filename Type Size Used Priority\nnone virtual 1048576 5528 0\n", false, 1048576},
		{"vacío", "", false, 0},
	} {
		if e := leerSwaps([]byte(c.texto)); e.soloZram != c.zram || e.totalKiB != c.total {
			t.Errorf("%s: %+v", c.nombre, e)
		}
	}
}

// bancoOciosas añade al banco de la presión un cgroup de mentira por máquina y
// un memory.reclaim que resta lo pedido de memory.current.
type bancoOciosas struct {
	*bancoPresion
	mu      sync.Mutex
	swap    string
	trozos  map[string]int
	alTrozo func(dir string) error
}

func nuevoBancoOciosas(t *testing.T, modo string) *bancoOciosas {
	t.Helper()
	m := newTestManager(t)
	b := &bancoOciosas{bancoPresion: nuevoBancoPresion(t, m, MemPressureConfig{}),
		swap: swapsZram, trozos: map[string]int{}}
	m.cgroupRoot, m.cgroupMemoria = t.TempDir(), true
	m.SetIdleReclaim(IdleReclaimConfig{Mode: modo})
	m.ociosas.propia = func(int) (int64, int64) { return 0, 0 } // nada en la caché: solo el segundo paso
	m.ociosas.swaps = func() ([]byte, error) { b.mu.Lock(); defer b.mu.Unlock(); return []byte(b.swap), nil }
	m.ociosas.reclamar = func(dir string, bytes int64) error {
		b.mu.Lock()
		b.trozos[dir]++
		f := b.alTrozo
		b.mu.Unlock()
		if f != nil {
			if err := f(dir); err != nil {
				return err
			}
		}
		n, _ := memoriaActual(dir)
		return os.WriteFile(filepath.Join(dir, "memory.current"),
			[]byte(strconv.FormatInt(max(0, n-bytes), 10)), 0o600)
	}
	return b
}

func (b *bancoOciosas) maquina(t *testing.T, id string, pid int, mib int64, labels map[string]string) string {
	t.Helper()
	mc := maquinaPresion(b.bancoPresion, id, pid, mib, labels)
	dir := b.m.dirCgroup(mc.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.current"),
		[]byte(strconv.FormatInt(mib<<20, 10)), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// pasarVueltas hace d de vueltas cada 10 s y devuelve a quién tocó.
func (b *bancoOciosas) pasarVueltas(d time.Duration) (tocadas []string) {
	for range int(d / (10 * time.Second)) {
		b.pasar(10 * time.Second)
		if v := b.m.vueltaReclamo(); len(v) > 0 {
			b.m.reclamarOciosas(context.Background(), v)
			for _, p := range v {
				if p.swap {
					tocadas = append(tocadas, p.id)
				}
			}
		}
	}
	return tocadas
}

// pendiente es id recién decidida.
func (b *bancoOciosas) pendiente(id string) reclamoPendiente {
	return reclamoPendiente{id: id, swap: true, decidida: b.m.pres.now()}
}

func (b *bancoOciosas) contar(dir string) int { b.mu.Lock(); defer b.mu.Unlock(); return b.trozos[dir] }

const (
	ociosaUna  = "aaaaaaaaaaaaaaaa"
	ociosaOtra = "bbbbbbbbbbbbbbbb"
)

// Una máquina quieta se reclama a los IdleAfter, una vez, y otra tras volver a
// trabajar; también si publica puertos.
func TestReclamoOciosasUnaVezPorQuietud(t *testing.T) {
	b := nuevoBancoOciosas(t, config.IdleReclaimAuto)
	dir := b.maquina(t, ociosaUna, 11, 40, map[string]string{api.LabelPorts: "80"})
	if v := b.pasarVueltas(110 * time.Second); len(v) != 0 {
		t.Fatalf("tocó antes de tiempo: %v", v)
	}
	if v := b.pasarVueltas(10 * time.Minute); len(v) != 1 {
		t.Fatalf("una vez por quietud, y fueron %v", v)
	}
	if n, _ := memoriaActual(dir); n != 0 {
		t.Fatalf("quedan %d bytes", n)
	}
	if n := b.contar(dir); n != 3 {
		t.Fatalf("40 MiB son 3 trozos, y fueron %d", n)
	}
	// Trabaja (más del 2 % de un núcleo): la cuenta empieza de cero.
	b.gastar(11, time.Second)
	if v := b.pasarVueltas(2 * time.Minute); len(v) != 0 {
		t.Fatalf("recién trabajada: %v", v)
	}
	if v := b.pasarVueltas(time.Minute); len(v) != 1 {
		t.Fatalf("tras volver a estar quieta: %v", v)
	}
	// Y una petición por el daemon, aunque no gaste CPU.
	b.m.Usar(context.Background(), ociosaUna, false)()
	if v := b.pasarVueltas(2 * time.Minute); len(v) != 0 {
		t.Fatalf("recién usada: %v", v)
	}
}

// Una petición en curso la protege mientras dure, gaste o no CPU.
func TestReclamoOciosasRespetaPeticionEnCurso(t *testing.T) {
	b := nuevoBancoOciosas(t, config.IdleReclaimOn)
	b.maquina(t, ociosaUna, 11, 40, nil)
	soltar := b.m.Usar(context.Background(), ociosaUna, false)
	if v := b.pasarVueltas(10 * time.Minute); len(v) != 0 {
		t.Fatalf("tocó una en uso: %v", v)
	}
	soltar()
	if v := b.pasarVueltas(3 * time.Minute); len(v) != 1 {
		t.Fatalf("al soltarla: %v", v)
	}
}

// Cuándo no se hace nada: apagado, sin cgroup de memoria, swap en disco en
// auto, swap medio llena.
func TestReclamoOciosasSegunElHost(t *testing.T) {
	for _, c := range []struct {
		nombre, modo, swap string
		sinCgroup, toca    bool
	}{
		{"auto con zram", "", swapsZram, false, true},
		{"auto con disco", "", swapsDisco, false, false},
		{"auto sin swap", "auto", swapsNada, false, false},
		{"on con disco", "on", swapsDisco, false, true},
		{"on sin swap", "on", swapsNada, false, false},
		{"off", "off", swapsZram, false, false},
		{"on sin cgroup", "on", swapsZram, true, false},
		{"on con la swap a medias", "on", "F T S U P\n/dev/sda2 partition 1000 500 -2\n", false, false},
	} {
		t.Run(c.nombre, func(t *testing.T) {
			b := nuevoBancoOciosas(t, c.modo)
			b.maquina(t, ociosaUna, 11, 40, nil)
			b.swap = c.swap
			if c.sinCgroup {
				b.m.cgroupMemoria = false
			}
			if v := b.pasarVueltas(5 * time.Minute); (len(v) > 0) != c.toca {
				t.Fatalf("tocó %v", v)
			}
		})
	}
}

// Sin SetIdleReclaim (los Manager de las pruebas y de las herramientas) no se
// toca nada.
func TestReclamoOciosasSinConfigurar(t *testing.T) {
	b := nuevoBancoOciosas(t, config.IdleReclaimOn)
	b.m.ociosas.puesta = false
	b.maquina(t, ociosaUna, 11, 40, nil)
	if v := b.pasarVueltas(5 * time.Minute); len(v) != 0 {
		t.Fatalf("tocó %v", v)
	}
}

// A medio reclamar llega una petición: se para en ese trozo y no es un error.
func TestReclamoOciosasSeParaSiLaPiden(t *testing.T) {
	b := nuevoBancoOciosas(t, config.IdleReclaimOn)
	dir := b.maquina(t, ociosaUna, 11, 400, nil)
	b.alTrozo = func(string) error {
		if b.contar(dir) == 2 {
			b.pasar(time.Second)
			b.m.Usar(context.Background(), ociosaUna, false)()
		}
		return nil
	}
	mib, err := b.m.reclamarOciosa(context.Background(), b.pendiente(ociosaUna))
	if err != nil || mib != 32 || b.contar(dir) != 2 {
		t.Fatalf("%d MiB en %d trozos, %v", mib, b.contar(dir), err)
	}
}

// Con el cerrojo de la máquina en manos de otra operación no se toca, y el
// reclamo no lo retiene entre trozos: un freeze no espera a todos.
func TestReclamoOciosasCerrojo(t *testing.T) {
	b := nuevoBancoOciosas(t, config.IdleReclaimOn)
	dir := b.maquina(t, ociosaUna, 11, 400, nil)
	soltar := b.m.lock(ociosaUna)
	mib, err := b.m.reclamarOciosa(context.Background(), b.pendiente(ociosaUna))
	soltar()
	if err != nil || mib != 0 || b.contar(dir) != 0 {
		t.Fatalf("con el cerrojo tomado: %d MiB, %v", mib, err)
	}

	dentro, sigue := make(chan struct{}), make(chan struct{})
	b.alTrozo = func(string) error {
		if b.contar(dir) == 1 {
			close(dentro)
			<-sigue
		}
		return nil
	}
	fin := make(chan struct{})
	go func() { defer close(fin); _, _ = b.m.reclamarOciosa(context.Background(), b.pendiente(ociosaUna)) }()
	<-dentro
	tomado := make(chan func())
	go func() { tomado <- b.m.lock(ociosaUna) }()
	close(sigue)
	select {
	case s := <-tomado:
		s()
	case <-time.After(10 * time.Second):
		t.Fatal("el cerrojo no se soltó entre trozos")
	}
	<-fin
}

// Cómo acaba un trozo: EAGAIN y un cgroup que ya no está no son errores; otro
// fallo sí, y no impide seguir con las demás ni con la vuelta siguiente.
func TestReclamoOciosasErrores(t *testing.T) {
	b := nuevoBancoOciosas(t, config.IdleReclaimOn)
	dirUna := b.maquina(t, ociosaUna, 11, 400, nil)
	dirOtra := b.maquina(t, ociosaOtra, 12, 40, nil)
	for _, e := range []error{syscall.EAGAIN, &os.PathError{Op: "open", Path: "x", Err: syscall.ENOENT}} {
		b.alTrozo = func(string) error { return e }
		if _, err := b.m.reclamarOciosa(context.Background(), b.pendiente(ociosaUna)); err != nil {
			t.Fatalf("%v no es un fallo: %v", e, err)
		}
	}
	b.alTrozo = func(dir string) error {
		if dir == dirUna {
			return errors.New("roto")
		}
		return nil
	}
	b.pasarVueltas(3 * time.Minute)
	if n, _ := memoriaActual(dirOtra); n != 0 {
		t.Fatalf("el fallo de una paró a la otra: quedan %d", n)
	}
	if b.m.ociosas.actuando {
		t.Fatal("la vuelta siguiente se quedó bloqueada")
	}
}

// Una congelada o borrada entre la decisión y el reclamo no se toca.
func TestReclamoOciosasYaNoCorre(t *testing.T) {
	b := nuevoBancoOciosas(t, config.IdleReclaimOn)
	dir := b.maquina(t, ociosaUna, 11, 40, nil)
	b.m.mu.Lock()
	b.m.byID[ociosaUna].State = api.StateWarm
	b.m.mu.Unlock()
	if mib, err := b.m.reclamarOciosa(context.Background(), b.pendiente(ociosaUna)); err != nil || mib != 0 || b.contar(dir) != 0 {
		t.Fatalf("congelada: %d MiB, %d trozos, %v", mib, b.contar(dir), err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if mib, err := b.m.reclamarOciosa(context.Background(), b.pendiente(ociosaUna)); err != nil || mib != 0 {
		t.Fatalf("borrada: %d MiB, %v", mib, err)
	}
}

// El vigilante no lanza otro reclamo mientras hay uno, y al cerrar el daemon
// el que esté en marcha acaba en su trozo.
func TestReclamoOciosasConCierre(t *testing.T) {
	b := nuevoBancoOciosas(t, config.IdleReclaimOn)
	dir := b.maquina(t, ociosaUna, 11, 400, nil)
	dentro, sigue := make(chan struct{}), make(chan struct{})
	b.alTrozo = func(string) error {
		if b.contar(dir) == 1 {
			close(dentro)
			<-sigue
		}
		return nil
	}
	for range 14 {
		b.pasar(10 * time.Second)
		b.m.vigilarOciosas(context.Background())
	}
	<-dentro
	b.m.pararVigilantes(time.Millisecond)
	close(sigue)
	b.m.vigWG.Wait()
	if n := b.contar(dir); n != 1 {
		t.Fatalf("siguió tras el cierre: %d trozos", n)
	}
}

// conAgente da a la máquina id un agente que cuenta los /drop-caches.
func (b *bancoOciosas) conAgente(t *testing.T, id string) *atomic.Int32 {
	t.Helper()
	agente, n := agenteSoltarFalso(t, responderSoltado(63, 8))
	b.m.mu.Lock()
	b.m.byID[id].Forwards = agente.Forwards
	b.m.mu.Unlock()
	return n
}

// La caché se suelta una vez por quietud, también sin swap que sirva, y la
// máquina no se manda a la swap hasta la vuelta siguiente.
func TestReclamoOciosasSueltaLaCache(t *testing.T) {
	if !vmmDevuelveLibres(config.IdleReclaimAuto) {
		t.Skip("en esta plataforma auto no suelta la caché")
	}
	b := nuevoBancoOciosas(t, config.IdleReclaimAuto)
	dir := b.maquina(t, ociosaUna, 11, 64, nil)
	n := b.conAgente(t, ociosaUna)
	propia, deFichero := int64(73), int64(16)
	b.m.ociosas.propia = func(int) (int64, int64) { return propia, deFichero }
	b.swap = swapsDisco

	b.pasarVueltas(reclamoOciosaDef)
	if n.Load() != 0 {
		t.Fatal("soltó la caché antes de tiempo")
	}
	b.pasarVueltas(10 * time.Second)
	if n.Load() != 1 {
		t.Fatalf("%d peticiones al cumplir la quietud, quería 1", n.Load())
	}
	propia = 7
	b.pasarVueltas(time.Hour)
	if n.Load() != 1 || b.contar(dir) != 0 {
		t.Fatalf("%d peticiones y %d trozos a la swap de disco", n.Load(), b.contar(dir))
	}

	// Trabaja sin leer apenas nada: no compensa otra vez.
	propia = 7 + reclamoCacheMinMiB - 1
	b.m.Usar(context.Background(), ociosaUna, false)()
	b.pasarVueltas(time.Hour)
	if n.Load() != 1 {
		t.Fatal("soltó la caché de una máquina que casi no creció")
	}
	propia = 7 + reclamoCacheMinMiB
	b.m.Usar(context.Background(), ociosaUna, false)()
	b.pasarVueltas(time.Hour)
	if n.Load() != 2 {
		t.Fatalf("%d peticiones tras crecer, quería 2", n.Load())
	}

	// Lo que tiene es sobre todo de su dorado: soltarlo saldría más caro.
	propia, deFichero = 40, 60
	b.m.Usar(context.Background(), ociosaUna, false)()
	b.pasarVueltas(time.Hour)
	if n.Load() != 2 {
		t.Fatal("soltó la caché que comparte con las demás copias")
	}
}

func TestReclamoOciosasCacheYDespuesSwap(t *testing.T) {
	if !vmmDevuelveLibres(config.IdleReclaimAuto) {
		t.Skip("en esta plataforma auto no suelta la caché")
	}
	b := nuevoBancoOciosas(t, config.IdleReclaimAuto)
	dir := b.maquina(t, ociosaUna, 11, 64, nil)
	n := b.conAgente(t, ociosaUna)
	b.m.ociosas.propia = func(int) (int64, int64) { return 73, 16 }
	b.pasarVueltas(reclamoOciosaDef + 10*time.Second)
	if n.Load() != 1 || b.contar(dir) != 0 {
		t.Fatalf("primera vuelta: %d peticiones y %d trozos", n.Load(), b.contar(dir))
	}
	if v := b.pasarVueltas(esperaInforme - 10*time.Second); len(v) != 0 {
		t.Fatalf("sin dar tiempo a informar: %v", v)
	}
	if v := b.pasarVueltas(10 * time.Second); len(v) != 1 || b.contar(dir) == 0 {
		t.Fatalf("tras el informe: %v", v)
	}
	if v := b.pasarVueltas(time.Hour); len(v) != 0 || n.Load() != 1 {
		t.Fatalf("siguió actuando: %v, %d peticiones", v, n.Load())
	}
}

// Un agente que no contesta retiene el cerrojo de la máquina lo que dura el
// plazo y nada más, y una máquina que otra operación tiene no se toca.
func TestReclamoOciosasAgenteColgado(t *testing.T) {
	antes := plazoSoltarCache
	plazoSoltarCache = 50 * time.Millisecond
	t.Cleanup(func() { plazoSoltarCache = antes })
	b := nuevoBancoOciosas(t, config.IdleReclaimAuto)
	b.maquina(t, ociosaUna, 11, 64, nil)
	agente, n := agenteSoltarFalso(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	b.m.mu.Lock()
	b.m.byID[ociosaUna].Forwards = agente.Forwards
	b.m.mu.Unlock()

	pendiente := b.pendiente(ociosaUna)
	soltar, ok := b.m.tryLock(ociosaUna)
	if !ok {
		t.Fatal("la máquina ya estaba tomada")
	}
	if b.m.soltarCacheOciosa(context.Background(), pendiente) != 0 || n.Load() != 0 {
		t.Fatal("tocó una máquina que otra operación tiene")
	}
	soltar()
	if b.m.soltarCacheOciosa(context.Background(), pendiente) != 0 || n.Load() != 1 {
		t.Fatal("un agente colgado no suelta nada")
	}
	if soltar, ok := b.m.tryLock(ociosaUna); !ok {
		t.Fatal("se quedó con el cerrojo")
	} else {
		soltar()
	}
}

// Ni con la RAM del invitado libre a huecos alternos pasa el VMM de la mitad de
// los mapas que Linux le da a un proceso.
func TestOrdenInforme(t *testing.T) {
	for mib, quiero := range map[int]int{128: 1, 256: 1, 512: 2, 2048: 4, 8192: 6, 1 << 20: 10} {
		o := ordenInforme(mib)
		if o != quiero {
			t.Errorf("%d MiB: orden %d, quería %d", mib, o, quiero)
		}
		if mapas := 2 * (mib << 8 >> (o + 1)); o < ordenInformeMax && mapas > 1<<15 {
			t.Errorf("%d MiB: hasta %d mapas", mib, mapas)
		}
	}
}

// Ni las del fondo precalentado, ni una que alguien usó entre la decisión y el
// reclamo.
func TestReclamoOciosasNoTocaLasQueSeUsan(t *testing.T) {
	b := nuevoBancoOciosas(t, config.IdleReclaimAuto)
	fondo := b.maquina(t, ociosaUna, 11, 40, map[string]string{api.LabelPool: "x"})
	dir := b.maquina(t, ociosaOtra, 12, 40, nil)
	n := b.conAgente(t, ociosaOtra)
	var v []reclamoPendiente
	for range 20 {
		b.pasar(10 * time.Second)
		if v = b.m.vueltaReclamo(); len(v) > 0 {
			break
		}
	}
	if len(v) != 1 || v[0].id != ociosaOtra {
		t.Fatalf("toca %+v", v)
	}
	b.pasar(time.Second)
	b.m.Usar(context.Background(), ociosaOtra, false)()
	b.m.reclamarOciosas(context.Background(), append(v, reclamoPendiente{id: ociosaOtra, decidida: v[0].decidida}))
	if b.contar(dir) != 0 || b.contar(fondo) != 0 || n.Load() != 0 {
		t.Fatalf("%d trozos y %d peticiones a una recién usada", b.contar(dir), n.Load())
	}
}

// El ejecutable del VMM se suelta una vez por VMM, trabaje o no, y solo si es
// una copia suya (jailer). Que falle no para el resto del reclamo.
func TestReclamoOciosasSueltaElEjecutableUnaVez(t *testing.T) {
	b := nuevoBancoOciosas(t, config.IdleReclaimAuto)
	b.maquina(t, ociosaUna, 100, 64, nil)
	b.maquina(t, ociosaOtra, 200, 64, nil)
	soltados := map[int]int{}
	b.m.ociosas.binario = func(pid int) error {
		soltados[pid]++
		if pid == 200 {
			return errors.New("no se deja")
		}
		return nil
	}
	b.pasarVueltas(30 * time.Second)
	if len(soltados) != 0 {
		t.Fatalf("sin jailer el ejecutable es de todos, y lo soltó: %v", soltados)
	}
	b.m.jailerJailed = true
	for range 20 {
		b.mu.Lock()
		b.cpu[100] += 8 * time.Second // ocupada
		b.mu.Unlock()
		b.pasarVueltas(10 * time.Second)
	}
	if soltados[100] != 1 || soltados[200] != 1 {
		t.Errorf("veces que se soltó el de cada VMM: %v", soltados)
	}
	if b.contar(b.m.dirCgroup(ociosaOtra)) == 0 {
		t.Error("la que no se dejó ya no se reclama")
	}
	// Otro VMM con el mismo id, tras congelar y despertar.
	b.mu.Lock()
	b.cpu[100] = 0
	b.mu.Unlock()
	b.pasarVueltas(20 * time.Second)
	if soltados[100] != 2 {
		t.Errorf("con el VMM nuevo: %v", soltados)
	}
}
