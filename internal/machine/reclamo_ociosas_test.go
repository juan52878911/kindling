package machine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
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
			tocadas = append(tocadas, v...)
		}
	}
	return tocadas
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
		{"on sin swap", "on", swapsNada, false, true},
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
	mib, err := b.m.reclamarOciosa(context.Background(), ociosaUna)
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
	mib, err := b.m.reclamarOciosa(context.Background(), ociosaUna)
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
	go func() { defer close(fin); _, _ = b.m.reclamarOciosa(context.Background(), ociosaUna) }()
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
		if _, err := b.m.reclamarOciosa(context.Background(), ociosaUna); err != nil {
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
	if mib, err := b.m.reclamarOciosa(context.Background(), ociosaUna); err != nil || mib != 0 || b.contar(dir) != 0 {
		t.Fatalf("congelada: %d MiB, %d trozos, %v", mib, b.contar(dir), err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := b.m.reclamarOciosa(context.Background(), ociosaUna); err == nil {
		t.Fatal("sin cgroup tiene que decirlo")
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
