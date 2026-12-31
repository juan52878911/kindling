package machine

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
)

// usarDirSinCorrer lleva las marcas y el identificador de arranque a un
// temporal, y devuelve el fichero de este último.
func usarDirSinCorrer(t *testing.T) string {
	t.Helper()
	viejoDir, viejaRuta := dirSinCorrer, rutaArranque
	t.Cleanup(func() { dirSinCorrer, rutaArranque = viejoDir, viejaRuta })
	d := t.TempDir()
	dirSinCorrer, rutaArranque = filepath.Join(d, "thaws"), filepath.Join(d, "boot_id")
	if err := os.WriteFile(rutaArranque, []byte("uno\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return rutaArranque
}

// El daemon y el VMM mueren a medio thaw. Si el invitado no llegó a correr, la
// máquina sigue congelada; si pudo correr, o el host se reinició, no.
func TestReconcileDevuelveElSelloDeUnThawSinCorrer(t *testing.T) {
	for _, c := range []struct {
		nombre string
		corte  func(t *testing.T, dir, arranque string) error
		quiero api.State
	}{
		{"antes de correr", func(*testing.T, string, string) error { return nil }, api.StateWarm},
		{"sello sin schema", nil, api.StateWarm},
		{"a punto de correr", func(_ *testing.T, dir, _ string) error { return quitarSinCorrer(dir) }, api.StateStopped},
		{"el host se reinició", func(_ *testing.T, _, arranque string) error {
			return os.WriteFile(arranque, []byte("dos\n"), 0o600)
		}, api.StateStopped},
		{"la marca es de otro volcado", func(_ *testing.T, dir, _ string) error {
			return os.WriteFile(filepath.Join(dir, marcaEnCurso), []byte("2026-12-31T00:00:00Z\n"), 0o600)
		}, api.StateStopped},
		{"el disco no deja devolverlo", func(t *testing.T, _, _ string) error {
			viejo := renombrarMarca
			t.Cleanup(func() { renombrarMarca = viejo })
			renombrarMarca = func(string, string) error { return syscall.EIO }
			return nil
		}, api.StateWarm},
	} {
		t.Run(c.nombre, func(t *testing.T) {
			m := newTestManager(t)
			arranque := usarDirSinCorrer(t)
			id := "c0c0c0c0c0c0c0c1"
			dir := m.dir(id)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			volcadoSellado(t, dir)
			if c.corte == nil {
				quitarSchema(t, dir)
			}
			ahora := time.Now()
			m.byID[id] = &api.Machine{ID: id, Name: "m", State: api.StateWarm, FrozenAt: &ahora}
			if err := retirarSelloSinCorrer(dir); err != nil {
				t.Fatal(err)
			}
			viejo := renombrarMarca
			if c.corte != nil {
				if err := c.corte(t, dir, arranque); err != nil {
					t.Fatal(err)
				}
			}
			m.reconcile()
			if got := m.byID[id].State; got != c.quiero {
				t.Fatalf("quedó %s, quería %s", got, c.quiero)
			}
			if c.quiero != api.StateWarm {
				return
			}
			// Con el disco otra vez bien, el siguiente intento lo deja como estaba.
			renombrarMarca = viejo
			if _, err := devolverSinCorrer(dir); err != nil {
				t.Fatal(err)
			}
			if err := volcadoValido(dir, &ahora); err != nil {
				t.Errorf("el volcado no vale: %v", err)
			}
			if _, err := os.Lstat(rutaSinCorrer(dir)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("queda la marca (%v)", err)
			}
		})
	}
}

// Sin descriptores libres no se puede leer nada, y una máquina en pausa sin
// sello ni registro no cuenta como sellada: se reanuda en vez de perder su RAM.
func TestSelladoOEnDudaSinDescriptores(t *testing.T) {
	dir := t.TempDir()
	volcadoSellado(t, dir)
	if err := os.Remove(filepath.Join(dir, marcaOK)); err != nil {
		t.Fatal(err)
	}
	var antes syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &antes); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &antes) })
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: 0, Max: antes.Max}); err != nil {
		t.Skip(err)
	}
	if _, err := os.Open(dir); !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("no se agotaron los descriptores: %v", err)
	}
	if selladoOEnDuda(dir, nil) {
		t.Error("sin sello ni registro, cuenta como sellada")
	}
	if err := os.WriteFile(filepath.Join(dir, registroVolcado), nil, 0o600); !errors.Is(err, syscall.EMFILE) {
		t.Fatal(err)
	}
	if err := os.Symlink("nada", filepath.Join(dir, registroVolcado)); err != nil {
		t.Fatal(err)
	}
	if !selladoOEnDuda(dir, nil) {
		t.Error("con un registro que no se puede leer, no duda")
	}
}

// Un daemon sin root no usa marcas, y las de otro no le hacen dudar.
func TestSinCorrerSinRoot(t *testing.T) {
	usarDirSinCorrer(t)
	dirSinCorrer = ""
	dir := t.TempDir()
	volcadoSellado(t, dir)
	if err := errors.Join(retirarSelloSinCorrer(dir), quitarSinCorrer(dir)); err != nil {
		t.Fatal(err)
	}
	if hay, err := devolverSinCorrer(dir); hay || err != nil {
		t.Errorf("devolvió %v (%v)", hay, err)
	}
	if err := volcadoValido(dir, nil); !errors.Is(err, errVolcadoIncompleto) {
		t.Errorf("sin marca y sin sello: %v", err)
	}
}
