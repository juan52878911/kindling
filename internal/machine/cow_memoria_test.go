package machine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
)

// Un dorado cuya plantilla lleva kling.golden.mirror=off (lo pone el
// fabricante para un backend idle "remove", C9-15) no se espeja tras el
// commit: sus réplicas no se congelan en diferencial, y el espejo era otra
// copia del mem.file entero compitiendo por el disco con las primeras
// restauraciones. Sin la etiqueta, o con otro valor, lo de hoy.
func TestSinEspejoConEtiqueta(t *testing.T) {
	casos := []struct {
		labels map[string]string
		espeja bool
	}{
		{nil, true},
		{map[string]string{"otra": "x"}, true},
		{map[string]string{api.LabelGoldenMirror: "on"}, true},
		{map[string]string{api.LabelGoldenMirror: api.GoldenMirrorOff}, false},
	}
	for _, c := range casos {
		if got := espejarTrasCommit(c.labels); got != c.espeja {
			t.Errorf("espejarTrasCommit(%v) = %v, quería %v", c.labels, got, c.espeja)
		}
	}

	// Y de punta a punta, donde hay almacén (Linux con congelado diferencial).
	m, f := managerConAlmacen(t, "c0aa170000000031", "dorado")
	m.mu.Lock()
	m.byID["c0aa170000000031"].Labels = map[string]string{api.LabelGoldenMirror: api.GoldenMirrorOff}
	m.mu.Unlock()
	if _, err := m.Commit(context.Background(), "c0aa170000000031", "dorado", false); err != nil {
		t.Fatal(err)
	}
	m.sueltas.Wait()
	if n := f.copias.Load(); n != 0 {
		t.Errorf("el commit con %s=off copió %d veces", api.LabelGoldenMirror, n)
	}
	if e := espejosHechos(t, m.root, "dorado"); len(e) != 0 {
		t.Errorf("el commit con %s=off dejó espejos: %v", api.LabelGoldenMirror, e)
	}
}

// escribirMemoriaDorada deja el mem.file del dorado snap con las páginas
// dadas (reemplazándolo como hace commit: otro inodo).
func escribirMemoriaDorada(t *testing.T, root, snap string, paginas ...[]byte) string {
	t.Helper()
	dir := filepath.Join(root, "snapshots", snap)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ruta := filepath.Join(dir, "mem.file")
	tmp := ruta + ".nuevo"
	escribirPaginas(t, tmp, paginas...)
	if err := os.Rename(tmp, ruta); err != nil {
		t.Fatal(err)
	}
	return ruta
}

// El espejo de la memoria del dorado se copia UNA vez; cada copia recibe un
// clon con su diff encima, legible y no escribible por el VMM, y la base y
// las demás copias no ven ese diff.
func TestAlmacenEspejaLaMemoriaDelDorado(t *testing.T) {
	root := t.TempDir()
	if !sabeDeHuecos(t, root) {
		t.Skip("este sistema de ficheros no distingue huecos")
	}
	f := &almacenFalso{}
	a := nuevoAlmacenFalso(t, root, f)
	src := escribirMemoriaDorada(t, root, "dorado", paginaDe('A'), paginaDe('B'))

	// copia2 tiene su overlay en el almacén, como una copia normal (runFrom
	// lo clona antes de que nadie piense en su memoria); copia1 no.
	ov := escribirDorado(t, root, "dorado", "disco")
	if _, err := a.clonarInstancia(context.Background(), "dorado", ov, "copia2", 0); err != nil {
		t.Fatal(err)
	}
	diffs := map[string]string{}
	for i, letra := range []byte{'1', '2'} {
		id := "copia" + string(letra)
		mdir := filepath.Join(root, "machines", id)
		if err := os.MkdirAll(mdir, 0o755); err != nil {
			t.Fatal(err)
		}
		diff := filepath.Join(mdir, "mem.file")
		escribirPaginas(t, diff, nil, paginaDe(letra))
		diffs[id] = diff
		ruta, err := a.memoriaInstancia(context.Background(), "dorado", src, diff, id, 0, nil)
		if err != nil {
			t.Fatalf("copia %d: %v", i, err)
		}
		if ruta != filepath.Join(root, "cow", "m", id, memFull) {
			t.Errorf("ruta %q", ruta)
		}
		got := leerPaginas(t, ruta, 2)
		if !bytes.Equal(got[0], paginaDe('A')) || !bytes.Equal(got[1], paginaDe(letra)) {
			t.Errorf("copia %s: no es base + su diff", id)
		}
		if fi, _ := os.Stat(ruta); fi.Mode().Perm() != 0o640 {
			t.Errorf("modo %v: el VMM solo debe poder leerlo", fi.Mode().Perm())
		}
	}
	// Dos copias completas en total: la base del overlay y el espejo.
	if f.copias.Load() != 2 {
		t.Errorf("copias=%d: el espejo se copia una vez por dorado", f.copias.Load())
	}
	if got := leerPaginas(t, src, 2); !bytes.Equal(got[1], paginaDe('B')) {
		t.Error("el diff de una copia llegó al mem.file del dorado")
	}
	bases, _ := os.ReadDir(filepath.Join(root, "cow", "bases", "dorado"))
	if len(bases) != 2 {
		t.Errorf("bases: %v, quería el overlay y el espejo", bases)
	}

	// Sin overlay en el almacén, borrar la memoria se lleva el directorio.
	a.borrarMemoriaInstancia("copia1")
	if _, err := os.Lstat(a.dirInstancia("copia1")); !os.IsNotExist(err) {
		t.Error("el directorio de copia1 estaba solo para la memoria y sigue ahí")
	}
	// Con overlay, se queda el directorio y el overlay.
	a.borrarMemoriaInstancia("copia2")
	if _, err := os.Lstat(filepath.Join(a.dirInstancia("copia2"), "overlay.ext4")); err != nil {
		t.Error("borrar la memoria se llevó el overlay de copia2")
	}
	if _, err := os.Lstat(filepath.Join(a.dirInstancia("copia2"), memFull)); !os.IsNotExist(err) {
		t.Error("mem.full de copia2 sigue ahí")
	}

	// Dorado reemplazado: espejo nuevo, el viejo se va; el .ext4 de la base
	// del overlay no se toca.
	time.Sleep(10 * time.Millisecond)
	src = escribirMemoriaDorada(t, root, "dorado", paginaDe('X'), paginaDe('Y'))
	ruta, err := a.memoriaInstancia(context.Background(), "dorado", src, diffs["copia2"], "copia2", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := leerPaginas(t, ruta, 2); !bytes.Equal(got[0], paginaDe('X')) {
		t.Error("tras reemplazar el dorado la copia no sale del espejo nuevo")
	}
	bases, _ = os.ReadDir(filepath.Join(root, "cow", "bases", "dorado"))
	var mems, ext4s int
	for _, b := range bases {
		switch filepath.Ext(b.Name()) {
		case sufijoBaseMemoria:
			mems++
		case ".ext4":
			ext4s++
		}
	}
	if mems != 1 || ext4s != 1 {
		t.Errorf("bases tras reemplazar: %d espejos y %d overlays, quería 1 y 1", mems, ext4s)
	}
}

// barrer conserva el espejo vigente del dorado y quita el de una versión
// anterior, sin tocar la base del overlay.
func TestAlmacenBarrerConservaElEspejoVigente(t *testing.T) {
	root := t.TempDir()
	f := &almacenFalso{}
	a := nuevoAlmacenFalso(t, root, f)
	ov := escribirDorado(t, root, "dorado", "disco")
	if _, err := a.clonarInstancia(context.Background(), "dorado", ov, "viva", 0); err != nil {
		t.Fatal(err)
	}
	src := escribirMemoriaDorada(t, root, "dorado", paginaDe('A'))
	a.mu.Lock()
	espejo, err := a.baseMemoria(context.Background(), "dorado", src, nil)
	a.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	viejo := filepath.Join(filepath.Dir(espejo), "0-0-0-0"+sufijoBaseMemoria)
	if err := os.WriteFile(viejo, []byte("viejo"), 0o400); err != nil {
		t.Fatal(err)
	}
	a.barrer(func(id string) bool { return id == "viva" }, func(s string) string {
		return filepath.Join(root, "snapshots", s, "overlay.ext4")
	}, func(s string) string {
		return filepath.Join(root, "snapshots", s, "mem.file")
	})
	existe := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	if !existe(espejo) {
		t.Error("barrer quitó el espejo vigente")
	}
	if existe(viejo) {
		t.Error("barrer dejó el espejo de una versión anterior")
	}
	bases, _ := os.ReadDir(filepath.Dir(espejo))
	if len(bases) != 2 {
		t.Errorf("bases: %v, quería el overlay y el espejo", bases)
	}
}

// Sin sitio en el almacén para el espejo o para el diff, se dice con
// errAlmacenLleno y quien llama sigue por la raíz.
func TestAlmacenSinSitioNoEspeja(t *testing.T) {
	root := t.TempDir()
	f := &almacenFalso{}
	a := nuevoAlmacenFalso(t, root, f)
	src := escribirMemoriaDorada(t, root, "dorado", paginaDe('A'))
	diff := filepath.Join(root, "diff")
	escribirPaginas(t, diff, paginaDe('D'))
	// Con el almacén ya montado (si no, el fallo sería "no disponible").
	if _, err := a.memoriaInstancia(context.Background(), "dorado", src, diff, "primera", 0, nil); err != nil {
		t.Fatal(err)
	}
	f.libre = 64 << 20
	_, err := a.memoriaInstancia(context.Background(), "dorado", src, diff, "copia", 0, nil)
	var lleno *errAlmacenLleno
	if !errors.As(err, &lleno) {
		t.Fatalf("con 64 MiB libres tenía que decir almacén lleno: %v", err)
	}
	if _, err := os.Lstat(a.dirInstancia("copia")); !os.IsNotExist(err) {
		t.Error("dejó el directorio de la copia")
	}
}

// ctxQueMira apunta si, mientras se escribe, el candado del almacén está libre.
type ctxQueMira struct {
	context.Context
	a     *almacenCoW
	libre bool
}

func (c *ctxQueMira) Err() error {
	if c.a.mu.TryLock() {
		c.libre = true
		c.a.mu.Unlock()
	}
	return c.Context.Err()
}

// Escribir la memoria de una copia no para a las demás operaciones del almacén.
func TestEscribirMemoriaSinElCandadoDelAlmacen(t *testing.T) {
	root := t.TempDir()
	if !sabeDeHuecos(t, root) {
		t.Skip("este sistema de ficheros no distingue huecos")
	}
	a := nuevoAlmacenFalso(t, root, &almacenFalso{})
	src := escribirMemoriaDorada(t, root, "dorado", paginaDe('A'), paginaDe('B'))
	diff := filepath.Join(root, "diff")
	escribirPaginas(t, diff, nil, paginaDe('1'))

	c := &ctxQueMira{Context: context.Background(), a: a}
	ruta, err := a.memoriaInstancia(c, "dorado", src, diff, "copia", 0, nil)
	if err != nil || !c.libre {
		t.Errorf("memoriaInstancia: candado libre %v, %v", c.libre, err)
	}
	c.libre = false
	if err := os.Chmod(ruta, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(diff)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	pag := int64(len(paginaDe('1')))
	if err := a.actualizarMemoria(c, "copia", f, []tramo{{pag, 2 * pag}}); err != nil || !c.libre {
		t.Errorf("actualizarMemoria: candado libre %v, %v", c.libre, err)
	}
	if a.escribiendo != 0 {
		t.Errorf("quedan %d bytes apartados", a.escribiendo)
	}
}

// Varias escrituras a la vez no cuentan con el mismo sitio libre, y una que
// falla devuelve el suyo.
func TestSinCandadoApartaElSitio(t *testing.T) {
	const mib = 1 << 20
	a := nuevoAlmacenFalso(t, t.TempDir(), &almacenFalso{})
	a.libreAlmacen = func(string) (int64, int64, error) { return 1 << 40, libreMinimaAlmacen + 100*mib, nil }
	a.mu.Lock()
	defer a.mu.Unlock()
	dentro := make(chan struct{})
	seguir, hecho := make(chan struct{}), make(chan error)
	go func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		hecho <- a.sinCandado(60*mib, func() error { close(dentro); <-seguir; return syscall.EIO })
	}()
	if err := a.caben(60 * mib); err != nil {
		t.Fatal(err)
	}
	a.mu.Unlock()
	<-dentro
	a.mu.Lock()
	var lleno *errAlmacenLleno
	if err := a.caben(60 * mib); !errors.As(err, &lleno) {
		t.Errorf("dos de 60 MiB en 100: %v", err)
	}
	if err := a.caben(40 * mib); err != nil {
		t.Error(err)
	}
	a.mu.Unlock()
	close(seguir)
	if err := <-hecho; !errors.Is(err, syscall.EIO) {
		t.Errorf("error perdido: %v", err)
	}
	a.mu.Lock()
	if err := a.caben(100 * mib); err != nil {
		t.Errorf("el fallo no devolvió su sitio: %v", err)
	}
}

// Lo que se clona dentro del almacén no ocupa: ni aparta sitio para las demás, ni
// da por lleno un almacén en el que cabe.
func TestClonarElDiffNoApartaSitio(t *testing.T) {
	root := t.TempDir()
	if !sabeDeHuecos(t, root) {
		t.Skip("este sistema de ficheros no distingue huecos")
	}
	a := nuevoAlmacenFalso(t, root, &almacenFalso{})
	libre := int64(1 << 40)
	a.libreAlmacen = func(string) (int64, int64, error) { return 1 << 41, libre, nil }
	src := escribirMemoriaDorada(t, root, "dorado", paginaDe('A'), paginaDe('B'))
	fuera := filepath.Join(root, "diff")
	escribirPaginas(t, fuera, nil, paginaDe('1'))
	if _, err := a.memoriaInstancia(context.Background(), "dorado", src, fuera, "una", 0, nil); err != nil {
		t.Fatal(err)
	}
	dentro := filepath.Join(a.dir, "diff")
	escribirPaginas(t, dentro, nil, paginaDe('1'))

	libre = libreMinimaAlmacen
	var lleno *errAlmacenLleno
	if _, err := a.memoriaInstancia(context.Background(), "dorado", src, fuera, "dos", 0, nil); !errors.As(err, &lleno) {
		t.Errorf("copiando sin sitio: %v", err)
	}
	ruta, err := a.memoriaInstancia(context.Background(), "dorado", src, dentro, "dos", 0, nil)
	if err != nil {
		t.Fatalf("clonando sin sitio: %v", err)
	}
	if err := os.Chmod(ruta, 0o600); err != nil {
		t.Fatal(err)
	}
	for diff, quiere := range map[string]bool{fuera: false, dentro: true} {
		f, err := os.Open(diff)
		if err != nil {
			t.Fatal(err)
		}
		err = a.actualizarMemoria(context.Background(), "dos", f, []tramo{{pagina, 2 * pagina}})
		f.Close()
		if (err == nil) != quiere {
			t.Errorf("actualizarMemoria desde %s: %v", diff, err)
		}
	}
}
