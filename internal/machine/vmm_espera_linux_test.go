package machine

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/juan52878911/kindling/internal/events"
	knet "github.com/juan52878911/kindling/internal/net"
)

// jailerConAPI es un jailer falso: lanza un sleep como VMM, apunta su PID y
// cuenta el lanzamiento. Un servidor del test contesta en su socket.
const jailerConAPI = `#!/bin/sh
while [ $# -gt 0 ]; do
  case "$1" in
    --id) id=$2; shift;;
    --chroot-base-dir) base=$2; shift;;
    --exec-file) exe=$2; shift;;
    --) break;;
  esac
  shift
done
root="$base/firecracker/$id/root"
mkdir -p "$root/run"
echo "$id" >> "$LANZADOS"
sleep 60 </dev/null >/dev/null 2>&1 &
echo $! > "$root/$(basename "$exe").pid"
`

type bancoEspera struct {
	m        *Manager
	f        *knet.Fondo
	lanzados string
	vmm      string
	api      http.HandlerFunc // si no es nil, contesta por el VMM
}

func nuevoBancoEspera(t *testing.T) *bancoEspera {
	t.Helper()
	m := newTestManager(t)
	// Una raíz corta: la ruta del socket del jail tiene que caber en un
	// sockaddr_un (108 bytes).
	raiz, err := os.MkdirTemp("", "ke")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(raiz) })
	m.root = raiz
	m.jailerJailed = true
	m.priv = &Privileges{}
	dir := t.TempDir()
	b := &bancoEspera{m: m, lanzados: filepath.Join(dir, "lanzados"), vmm: filepath.Join(dir, "firecracker")}
	falso := filepath.Join(dir, "jailer")
	for ruta, contenido := range map[string]string{falso: jailerConAPI, b.vmm: "vmm"} {
		if err := os.WriteFile(ruta, []byte(contenido), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m.fcBin = b.vmm
	t.Setenv("KLING_JAILER_BIN", falso)
	t.Setenv("LANZADOS", b.lanzados)

	// Quien contesta en el socket es el propio test, no un proceso enjaulado.
	sinComprobarJaula(t)
	antes := dirNetns
	dirNetns = filepath.Join(dir, "netns")
	t.Cleanup(func() { dirNetns = antes })
	if err := os.Mkdir(dirNetns, 0o755); err != nil {
		t.Fatal(err)
	}
	var i atomic.Int64
	b.f = knet.NuevoFondo(2, func() (*knet.Ranura, error) {
		k := int(i.Add(1))
		id := fmt.Sprintf("%08x00000000", 0xb0000000+k)
		n := knet.Plan(k, id)
		if err := os.Symlink("/proc/self/ns/net", filepath.Join(dirNetns, n.NS)); err != nil {
			return nil, err
		}
		b.servirAPI(t, id)
		return &knet.Ranura{ID: id, Net: n}, nil
	}, func(r *knet.Ranura) { m.descartarVMMEspera(r.ID) })
	m.fondoRed.once.Do(func() {})
	m.fondoRed.f.Store(b.f)
	t.Cleanup(m.cerrarFondoRed)
	b.f.Reponer()
	b.hasta(t, "el fondo no se llenó", func() bool { return b.f.Len() >= 2 })
	return b
}

// servirAPI contesta en el socket del jail de id en cuanto jailer hace su
// directorio.
func (b *bancoEspera) servirAPI(t *testing.T, id string) {
	sock := b.m.jailSock(id)
	fin := make(chan struct{})
	t.Cleanup(func() { close(fin) })
	go func() {
		for {
			if l, err := net.Listen("unix", sock); err == nil {
				srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if b.api != nil {
						b.api(w, r)
						return
					}
					fmt.Fprint(w, "{}")
				})}
				go func() { <-fin; srv.Close() }()
				_ = srv.Serve(l)
				return
			}
			select {
			case <-fin:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
}

func (b *bancoEspera) hasta(t *testing.T, queja string, ok func() bool) {
	t.Helper()
	for i := 0; i < 5000; i++ {
		if ok() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal(queja)
}

// preparar lanza el VMM en espera y lo da en cuanto está listo.
func (b *bancoEspera) preparar(t *testing.T) (string, int) {
	t.Helper()
	b.m.reponerVMMEspera()
	e := &b.m.vmmEspera
	id, pid := "", 0
	b.hasta(t, "no hay VMM en espera", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		for k, v := range e.por {
			id, pid = k, v.pid
		}
		return pid != 0 && !e.preparando
	})
	return id, pid
}

func (b *bancoEspera) cuantosLanzados(t *testing.T) int {
	t.Helper()
	d, err := os.ReadFile(b.lanzados)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	n := 0
	for _, c := range d {
		if c == '\n' {
			n++
		}
	}
	return n
}

func (b *bancoEspera) sinRastro(t *testing.T, id string, pid int) {
	t.Helper()
	if !waitGone(pid, 5*time.Second) {
		t.Errorf("el VMM en espera %d sigue vivo", pid)
	}
	for _, r := range []string{filepath.Join(b.m.jailBase(), "firecracker", id), b.m.dir(id)} {
		if _, err := os.Lstat(r); !os.IsNotExist(err) {
			t.Errorf("queda %s (%v)", r, err)
		}
	}
	b.m.mu.RLock()
	defer b.m.mu.RUnlock()
	if b.m.reserved[id] != 0 {
		t.Errorf("%s sigue reservado", id)
	}
}

func TestVMMEsperaSirveALaSiguienteAlta(t *testing.T) {
	b := nuevoBancoEspera(t)
	id, pid := b.preparar(t)
	b.m.reponerVMMEspera() // con uno listo no se lanza otro

	tomado := b.m.nuevoIDMaquina()
	if tomado != id {
		t.Fatalf("la alta tomó la ranura %s y no la del VMM en espera, %s", tomado, id)
	}
	n, err := b.m.asignarRed(id)
	if err != nil {
		t.Fatal(err)
	}
	poblado := false
	got, sock, _, err := b.m.spawnJailed(id, n, nil, func() error { poblado = true; return nil })
	if err != nil || got != pid || sock != b.m.jailSock(id) || !poblado {
		t.Fatalf("spawnJailed = %d %s %v (poblado %v), quería el que esperaba, %d", got, sock, err, poblado, pid)
	}
	b.m.ranuraDescartar(id) // la defer de run: ya es de la máquina
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("el VMM de la máquina murió: %v", err)
	}
	if c := b.cuantosLanzados(t); c != 1 {
		t.Errorf("%d lanzamientos, quería 1", c)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

func TestVMMEsperaQueNoValeSeSustituye(t *testing.T) {
	for nombre, romper := range map[string]func(t *testing.T, b *bancoEspera, pid int, n *knet.Net){
		"muerto": func(t *testing.T, _ *bancoEspera, pid int, _ *knet.Net) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			waitGone(pid, 5*time.Second)
		},
		"binario nuevo": func(t *testing.T, b *bancoEspera, _ int, _ *knet.Net) {
			nuevo := b.vmm + ".nuevo"
			if err := errors.Join(os.WriteFile(nuevo, []byte("otro"), 0o755), os.Rename(nuevo, b.vmm)); err != nil {
				t.Fatal(err)
			}
		},
		"otro netns": func(t *testing.T, _ *bancoEspera, _ int, n *knet.Net) {
			ruta := filepath.Join(dirNetns, n.NS)
			if err := errors.Join(os.Remove(ruta), os.Symlink("/proc/self/ns/mnt", ruta)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(nombre, func(t *testing.T) {
			b := nuevoBancoEspera(t)
			id, pid := b.preparar(t)
			b.m.nuevoIDMaquina()
			n, err := b.m.asignarRed(id)
			if err != nil {
				t.Fatal(err)
			}
			_, soltar, err := b.m.makeMachineDir(id)
			if err != nil {
				t.Fatal(err)
			}
			defer soltar()
			romper(t, b, pid, n)
			got, _, _, err := b.m.spawnJailed(id, n, nil, func() error { return nil })
			if err != nil || got == pid || got == 0 {
				t.Fatalf("spawnJailed = %d, %v; quería uno recién lanzado y no el %d", got, err, pid)
			}
			defer syscall.Kill(got, syscall.SIGKILL)
			if !waitGone(pid, 5*time.Second) {
				t.Error("el VMM descartado sigue vivo")
			}
			if c := b.cuantosLanzados(t); c != 2 {
				t.Errorf("%d lanzamientos, quería 2", c)
			}
		})
	}
}

func TestVMMEsperaNoDejaRastro(t *testing.T) {
	t.Run("alta abandonada", func(t *testing.T) {
		b := nuevoBancoEspera(t)
		id, pid := b.preparar(t)
		b.m.ranuraDescartar(b.m.nuevoIDMaquina())
		b.sinRastro(t, id, pid)
	})
	t.Run("en reposo", func(t *testing.T) {
		antes := vmmEsperaOcio
		vmmEsperaOcio = 50 * time.Millisecond
		defer func() { vmmEsperaOcio = antes }()
		b := nuevoBancoEspera(t)
		id, pid := b.preparar(t)
		b.hasta(t, "no se retiró", func() bool { _, err := os.Lstat(b.m.dir(id)); return os.IsNotExist(err) })
		b.sinRastro(t, id, pid)
	})
	t.Run("al cerrar", func(t *testing.T) {
		b := nuevoBancoEspera(t)
		id, pid := b.preparar(t)
		b.m.cerrarFondoRed()
		b.sinRastro(t, id, pid)
		b.m.reponerVMMEspera()
		if c := b.cuantosLanzados(t); c != 1 {
			t.Errorf("se lanzó otro tras cerrar (%d)", c)
		}
	})
	t.Run("jailer falla", func(t *testing.T) {
		b := nuevoBancoEspera(t)
		t.Setenv("KLING_JAILER_BIN", "/bin/false")
		b.m.reponerVMMEspera()
		e := &b.m.vmmEspera
		b.hasta(t, "sigue preparando", func() bool { e.mu.Lock(); defer e.mu.Unlock(); return !e.preparando })
		b.m.cerrarFondoRed() // espera a que la ranura se devuelva
		quedan, _ := os.ReadDir(filepath.Join(b.m.root, "machines"))
		if len(e.por) != 0 || len(quedan) != 0 {
			t.Errorf("quedan %d VMM y %d directorios", len(e.por), len(quedan))
		}
	})
}

func TestBarrerJailsSoloLosSinMaquina(t *testing.T) {
	b := nuevoBancoEspera(t)
	viva := "00000000000000aa"
	b.m.addForTest(viva)
	huerfana, conDatos := "00000000000000bb", "00000000000000cc"
	for _, id := range []string{viva, huerfana, conDatos} {
		if err := errors.Join(os.MkdirAll(b.m.jailRoot(id), 0o755), os.MkdirAll(b.m.dir(id), 0o755),
			os.WriteFile(filepath.Join(b.m.dir(id), "firecracker.log"), nil, 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(b.m.dir(conDatos), "overlay.ext4"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	b.m.barrerJails()
	for _, c := range []struct {
		ruta string
		hay  bool
	}{
		{b.m.jailRoot(viva), true}, {b.m.dir(viva), true},
		{b.m.jailRoot(huerfana), false}, {b.m.dir(huerfana), false},
		{b.m.jailRoot(conDatos), false}, {filepath.Join(b.m.dir(conDatos), "overlay.ext4"), true},
	} {
		if _, err := os.Lstat(c.ruta); (err == nil) != c.hay {
			t.Errorf("%s: %v, quería que existiera = %v", c.ruta, err, c.hay)
		}
	}
}

// Arrancar sobre un estado con máquinas no toca sus jails: sin el socket del
// suyo, el daemon no reconoce un VMM vivo, da la máquina por parada y lo deja
// suelto.
func TestArrancarNoBorraLosJailsDeLasMaquinas(t *testing.T) {
	root := t.TempDir()
	mia, huerfano := "aa11bb22cc33dd44", "bb11bb22cc33dd44"
	if err := os.WriteFile(filepath.Join(root, "state.json"), []byte(`[{"id":"`+mia+`","name":"m","state":"frozen"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	var rutas [2]string
	for i, id := range []string{mia, huerfano} {
		rutas[i] = (&Manager{root: root}).jailSock(id)
		if err := errors.Join(os.MkdirAll(filepath.Dir(rutas[i]), 0o755), os.WriteFile(rutas[i], nil, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	m, err := NewManager(root, "firecracker", "", events.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	if _, err := os.Lstat(rutas[0]); err != nil {
		t.Errorf("borró el jail de una máquina del estado: %v", err)
	}
	if _, err := os.Lstat(rutas[1]); err == nil {
		t.Error("dejó el jail que no es de nadie")
	}
}

// La ranura caduca mientras una alta lenta aún llena el directorio de su
// máquina (reservada, sin publicar): solo se va el VMM.
func TestDescartarVMMEsperaRespetaLaAltaEnObras(t *testing.T) {
	b := nuevoBancoEspera(t)
	id, pid := b.preparar(t)
	dir, soltar, err := b.m.makeMachineDir(id)
	if err != nil {
		t.Fatal(err)
	}
	defer soltar()
	disco := filepath.Join(dir, "overlay.ext4")
	if err := os.WriteFile(disco, []byte("de la alta"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.m.descartarVMMEspera(id)
	if !waitGone(pid, 5*time.Second) {
		t.Error("el VMM en espera sigue vivo")
	}
	if _, err := os.Stat(disco); err != nil {
		t.Errorf("se llevó el disco de una alta en curso: %v", err)
	}
}
