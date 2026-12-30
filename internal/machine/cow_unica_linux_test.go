//go:build linux

package machine

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
)

// snapshotConAlmacen es un snapshot por imagen escrito en un Manager con el
// almacén falso montado y el jailer puesto.
func snapshotConAlmacen(t *testing.T) (*Manager, claveImagen, string) {
	t.Helper()
	if !congelarEnDiff() {
		t.Skip("sin congelado diferencial en esta plataforma")
	}
	m := managerConImagen(t, "img")
	m.alm = nuevoAlmacenFalso(t, m.root, &almacenFalso{})
	m.cow.modo = cowModoStore
	montarAlmacen(t, m.alm)
	m.jailerJailed, m.JailerBlocked = true, ""
	m.priv = &Privileges{}
	c, err := m.claveImagenDe(api.RunRequest{Image: "img", VCPUs: 1, MemMiB: 256})
	if err != nil {
		t.Fatal(err)
	}
	escribirSnapshotImagen(t, m, c, 1, time.Now())
	src := filepath.Join(m.snapDir(c.nombre()), "mem.file")
	escribirPaginas(t, src, paginaDe('A'), paginaDe('B'))
	if err := os.WriteFile(filepath.Join(filepath.Dir(src), "overlay.ext4"), []byte("disco"), 0o644); err != nil {
		t.Fatal(err)
	}
	return m, c, src
}

// Queda una sola copia, con el mismo contenido y contada una vez, y el barrido
// del almacén no se la lleva. Donde no se puede montar (sin CAP_SYS_ADMIN), el
// original no se toca y no se vuelve a intentar.
func TestUnicaCopiaDeLaMemoria(t *testing.T) {
	m, c, src := snapshotConAlmacen(t)
	if !m.puedeUnica() {
		t.Error("con el almacén montado y jailer, puedeUnica dice que no")
	}
	err := m.unicaCopia(context.Background(), c.nombre())
	if os.Geteuid() != 0 {
		if m.puedeUnica() {
			t.Error("tras no poder montar, puedeUnica sigue diciendo que sí")
		}
		if fi, lerr := os.Lstat(src); err == nil || lerr != nil || !fi.Mode().IsRegular() || !m.sinUnica.Load() {
			t.Fatalf("sin poder montar: err=%v lstat=%v/%v sinUnica=%v", err, fi, lerr, m.sinUnica.Load())
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	espejo := m.memoriaUnica(c.nombre())
	if espejo == "" {
		t.Fatal("el original sigue siendo un fichero")
	}
	if got := leerPaginas(t, src, 2); !bytes.Equal(got[0], paginaDe('A')) || !bytes.Equal(got[1], paginaDe('B')) {
		t.Error("el contenido cambió")
	}
	if got, want := m.discoSnapshot(c.nombre()), diskUsage(m.snapDir(c.nombre()))+allocatedBytes(espejo); got != want || allocatedBytes(espejo) == 0 {
		t.Errorf("disco %d, quería %d", got, want)
	}
	if err := m.unicaCopia(context.Background(), c.nombre()); err != nil || m.memoriaUnica(c.nombre()) != espejo {
		t.Errorf("repetirla: %v", err)
	}
	m.alm.barrer(func(string) bool { return false },
		func(s string) string { return filepath.Join(m.snapDir(s), "overlay.ext4") },
		func(s string) string { return filepath.Join(m.snapDir(s), "mem.file") })
	if _, err := os.Stat(src); err != nil || !m.snapshotImagenListo(c) {
		t.Errorf("el barrido se llevó la única copia: %v", err)
	}
}

// Con el almacén perdido, el snapshot deja de valer (se arranca en frío y se
// rehace) en vez de fallar cada run.
func TestUnicaCopiaPerdidaNoEstaLista(t *testing.T) {
	m, c, src := snapshotConAlmacen(t)
	espejo := filepath.Join(m.alm.dirBases(c.nombre()), "0-0"+sufijoBaseMemoria)
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(espejo, src); err != nil {
		t.Fatal(err)
	}
	if m.snapshotImagenListo(c) {
		t.Error("listo sin memoria")
	}
	l := m.listarSnapshotsImagen()
	if len(l) != 1 || !strings.Contains(m.motivoObsoletoImagen(l[0]), "memory is gone") {
		t.Errorf("no se daría por obsoleto: %+v", l)
	}
}

// Con la copia única también se sabe desde dónde cuenta el VMM: si no, guardar o
// ramificar una máquina recién salida de la imagen vuelca la RAM entera.
func TestMirarMemoriaConCopiaUnica(t *testing.T) {
	m, c, src := snapshotConAlmacen(t)
	espejo := filepath.Join(m.alm.dirBases(c.nombre()), "0-0"+sufijoBaseMemoria)
	if err := os.MkdirAll(filepath.Dir(espejo), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(src, espejo); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(espejo, src); err != nil {
		t.Fatal(err)
	}
	if got := m.mirarMemoria("0123456789abcdef", src); got.ruta != espejo || got.fi == nil {
		t.Errorf("no se apunta el espejo: %+v", got)
	}
}

// Un enlace a cualquier otro sitio no es la copia del almacén.
func TestEspejoUnicoSoloDentroDeSuDirectorio(t *testing.T) {
	m, c, src := snapshotConAlmacen(t)
	otro := filepath.Join(m.alm.dirBases(c.nombre()), "1-1"+sufijoBaseMemoria)
	if err := os.MkdirAll(filepath.Dir(otro), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otro, nil, 0o400); err != nil {
		t.Fatal(err)
	}
	for _, dst := range []string{"/etc/passwd" + sufijoBaseMemoria, filepath.Join(m.alm.dirBases("otro"), "0-0"+sufijoBaseMemoria),
		filepath.Join(m.alm.dirBases(c.nombre()), "0-0.ext4")} {
		_ = os.Remove(src)
		if err := os.Symlink(dst, src); err != nil {
			t.Fatal(err)
		}
		if got := m.memoriaUnica(c.nombre()); got != "" {
			t.Errorf("%s pasa por copia única: %q", dst, got)
		}
		// Ni hace que el barrido tire el espejo que hay.
		m.alm.barrer(func(string) bool { return false },
			func(s string) string { return filepath.Join(m.snapDir(s), "overlay.ext4") },
			func(s string) string { return filepath.Join(m.snapDir(s), "mem.file") })
		if _, err := os.Lstat(otro); err != nil {
			t.Errorf("con %s, el barrido se llevó un espejo: %v", dst, err)
		}
	}
}

// Un hilo con otro espacio de montajes no puede volver al daemon, y el
// principal no se puede sacrificar.
func TestEnHiloDesechableNuncaEsElPrincipal(t *testing.T) {
	var wg sync.WaitGroup
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = enHiloDesechable(func() error {
				if syscall.Gettid() == syscall.Getpid() {
					t.Error("se usó el hilo principal")
				}
				return nil
			})
		}()
	}
	wg.Wait()
}

// encerrar mete este proceso en jaula, como jailer.
func encerrar(t *testing.T, jaula string) {
	t.Helper()
	pasos := []error{
		syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_SLAVE, ""),
		syscall.Mount(jaula, jaula, "", syscall.MS_BIND|syscall.MS_REC, ""),
		os.Chdir(jaula),
		syscall.PivotRoot(".", "vieja"),
		syscall.Unmount("/vieja", syscall.MNT_DETACH),
	}
	for i, err := range pasos {
		if err != nil {
			t.Fatalf("paso %d: %v", i, err)
		}
	}
}

// TestAyudanteJaula no es una prueba: es el «VMM» de TestMontarEnVMM. Se
// encierra en KLING_TEST_JAULA como jailer y, por cada línea que recibe,
// intenta leer y escribir KLING_TEST_FICHERO.
func TestAyudanteJaula(t *testing.T) {
	jaula := os.Getenv("KLING_TEST_JAULA")
	if jaula == "" {
		t.Skip("solo como proceso hijo")
	}
	encerrar(t, jaula)
	os.Stdout.WriteString("dentro\n")
	r := bufio.NewReader(os.Stdin)
	if _, err := r.ReadString('\n'); err != nil {
		return
	}
	b, _ := os.ReadFile(os.Getenv("KLING_TEST_FICHERO"))
	err := os.WriteFile(os.Getenv("KLING_TEST_FICHERO"), []byte("mio"), 0o644)
	if err == nil {
		os.Stdout.WriteString("escribible ")
	}
	os.Stdout.WriteString("leido=" + string(b) + "\n")
}

// El fichero aparece dentro de la jaula del proceso y en el daemon no cambia
// nada: ni su tabla de montajes ni su raíz.
func TestMontarEnVMM(t *testing.T) {
	t.Run("solo lectura", func(t *testing.T) {
		probarMontarEnVMM(t, mountAttrRDONLY, "leido=contenido\n", "contenido")
	})
	// Así entra en la jaula el directorio del overlay (montarAlmacenEnVMM).
	t.Run("escribible", func(t *testing.T) {
		probarMontarEnVMM(t, 0, "escribible leido=contenido\n", "mio")
	})
}

func probarMontarEnVMM(t *testing.T, atributos uint64, dentro, queda string) {
	if os.Geteuid() != 0 {
		t.Skip("necesita root")
	}
	dir := t.TempDir()
	fichero := filepath.Join(dir, "memoria.mem")
	if err := os.WriteFile(fichero, []byte("contenido"), 0o644); err != nil {
		t.Fatal(err)
	}
	fd, err := abrirMontaje(fichero, atributos)
	if err != nil {
		t.Skipf("sin open_tree/mount_setattr aquí: %v", err)
	}
	_ = syscall.Close(fd)
	jaula := filepath.Join(dir, "jaula")
	for _, d := range []string{filepath.Join(jaula, "vieja"), filepath.Join(jaula, dir)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(jaula, fichero), nil, 0o444); err != nil {
		t.Fatal(err)
	}
	montajes := func() string {
		b, err := os.ReadFile("/proc/self/mountinfo")
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	// Sin encerrar: se niega, en vez de montar sobre el anfitrión.
	if err := montarEnVMM(os.Getpid(), jaula, fichero, atributos); err == nil || !strings.Contains(err.Error(), "jail") {
		t.Fatalf("un proceso sin encerrar: %v", err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestAyudanteJaula$")
	cmd.Env = append(os.Environ(), "KLING_TEST_JAULA="+jaula, "KLING_TEST_FICHERO="+fichero)
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNS}
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	r := bufio.NewReader(out)
	if l, err := r.ReadString('\n'); err != nil || l != "dentro\n" {
		t.Fatalf("la jaula no arrancó: %q %v", l, err)
	}
	antes := montajes()
	if err := montarEnVMM(cmd.Process.Pid, jaula, fichero, atributos); err != nil {
		t.Fatal(err)
	}
	if montajes() != antes {
		t.Error("cambió la tabla de montajes del daemon")
	}
	if _, err := in.Write([]byte("ya\n")); err != nil {
		t.Fatal(err)
	}
	if l, err := r.ReadString('\n'); err != nil || l != dentro {
		t.Errorf("dentro de la jaula: %q %v", l, err)
	}
	if b, _ := os.ReadFile(fichero); string(b) != queda {
		t.Errorf("el original quedó en %q, no en %q", b, queda)
	}
}
