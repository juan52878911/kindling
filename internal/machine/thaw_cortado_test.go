package machine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
)

// falloDeMarca hace fallar una de las operaciones de disco de las marcas.
type falloDeMarca struct {
	op     string // "rename", "escribir" o "leer"; vacío, ninguna
	err    error
	hecho  bool // la operación se hace y falla después (su fsync)
	alguna int  // solo la primera vez; 0, siempre
}

func (f falloDeMarca) String() string {
	if f.op == "" {
		return "sin fallos"
	}
	return fmt.Sprintf("%s %v hecho=%v veces=%d", f.op, f.err, f.hecho, f.alguna)
}

// poner instala el fallo y devuelve cómo quitarlo.
func (f falloDeMarca) poner() func() {
	r, e, l := renombrarMarca, escribirMarca, leerMarca
	veces := 0
	toca := func() bool { veces++; return f.alguna == 0 || veces <= f.alguna }
	con := func(hacer func() error) error {
		if !toca() {
			return hacer()
		}
		if f.hecho {
			if err := hacer(); err != nil {
				return err
			}
		}
		return f.err
	}
	switch f.op {
	case "rename":
		renombrarMarca = func(de, a string) error { return con(func() error { return r(de, a) }) }
	case "escribir":
		escribirMarca = func(p string, b []byte, m os.FileMode) error { return con(func() error { return e(p, b, m) }) }
	case "leer":
		leerMarca = func(p string) (b []byte, err error) {
			err = con(func() (err error) { b, err = l(p); return err })
			return b, err
		}
	}
	return func() { renombrarMarca, escribirMarca, leerMarca = r, e, l }
}

// Un corte en cualquier punto de un thaw, con el VMM vivo o muerto y con cada
// operación de las marcas fallando: tras los reinicios que hagan falta, un
// invitado que corrió no puede quedar con un volcado que valga. Cargarlo le
// pondría memoria vieja a un disco que siguió.
func TestReconcileThawCortadoEnCualquierPunto(t *testing.T) {
	sinSello := func(t *testing.T, dir string) {
		if err := retirarSello(dir); err != nil {
			t.Fatal(err)
		}
	}
	// Un corte entre publicar un sello y borrar la marca, que es el sello del
	// volcado anterior.
	conMarcaVieja := func(t *testing.T, dir string) {
		viejo, err := os.ReadFile(filepath.Join(dir, marcaOK))
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(os.WriteFile(filepath.Join(dir, "snap.file"), []byte("otro estado"), 0o600),
			volcadoEnCurso(dir), sellarVolcado(dir, "", "", "", false),
			os.WriteFile(filepath.Join(dir, marcaEnCurso), viejo, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	intacto := func(*testing.T, string) {}
	fallos := []falloDeMarca{{}}
	for _, err := range []error{syscall.EIO, syscall.ENOSPC, syscall.EMFILE} {
		for _, op := range []string{"rename", "escribir", "leer"} {
			for _, veces := range []int{0, 1} {
				if err != syscall.EIO && veces != 0 {
					continue // el resto de combinaciones, con uno basta
				}
				fallos = append(fallos, falloDeMarca{op: op, err: err, alguna: veces})
				if op != "leer" && err == syscall.EIO {
					fallos = append(fallos, falloDeMarca{op: op, err: err, alguna: veces, hecho: true})
				}
			}
		}
	}
	for _, c := range []struct {
		nombre  string
		disco   func(*testing.T, string)
		vmm     string
		estado  api.State
		sellado bool // el volcado valía en el corte
	}{
		{"lanzado, sello puesto", intacto, estadoNoArrancado, api.StateWarm, true},
		{"lanzado, sello retirado", sinSello, estadoNoArrancado, api.StateWarm, false},
		{"lanzado, sello puesto y marca vieja", conMarcaVieja, estadoNoArrancado, api.StateWarm, true},
		{"en pausa, sello puesto", intacto, "Paused", api.StateWarm, true},
		{"en pausa, sello retirado", sinSello, "Paused", api.StateWarm, false},
		{"en pausa, sello puesto y marca vieja", conMarcaVieja, "Paused", api.StateWarm, true},
		{"corre, sin apuntar", sinSello, "Running", api.StateWarm, false},
		{"corre", sinSello, "Running", api.StateRunning, false},
		{"en pausa, sello retirado, era failed", sinSello, "Paused", api.StateFailed, false},
		{"corre, era failed", sinSello, "Running", api.StateFailed, false},
	} {
		for _, vive := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/vmm vivo=%v", c.nombre, vive), func(t *testing.T) {
				for _, f := range fallos {
					m := newTestManager(t)
					id := "c0c0c0c0c0c0c0c1"
					dir := m.dir(id)
					falso, _ := vmmEnPausaTrasReinicio(t, m, id, c.estado)
					falso.ponerEstado(c.vmm)
					volcadoSellado(t, dir)
					c.disco(t, dir)
					congelada := time.Now()
					m.byID[id].FrozenAt = &congelada
					matar := func() {
						for _, pid := range m.liveVMs() {
							_ = syscall.Kill(pid, syscall.SIGKILL)
							waitGone(pid, 5*time.Second)
						}
					}
					if !vive {
						matar()
					}
					// El primer reinicio con el fallo, otro con el disco bien, y el
					// último con el VMM ya muerto.
					for n, antes := range []func(){func() {}, func() {}, matar} {
						antes()
						quitar := func() {}
						if n == 0 {
							quitar = f.poner()
						}
						m.reconcile()
						quitar()
						valido := volcadoValido(dir, nil) == nil
						if falso.verEstado() == "Running" && valido {
							t.Fatalf("%s: tras el reinicio %d el invitado corrió y su volcado vale (%s)", f, n+1, m.byID[id].State)
						}
						if c.sellado && !valido {
							t.Fatalf("%s: tras el reinicio %d se perdió un volcado sellado que nadie llegó a usar", f, n+1)
						}
					}
					if err := volcadoValido(dir, nil); m.byID[id].State == api.StateWarm && err != nil {
						t.Fatalf("%s: quedó congelada sin un volcado que valga: %v", f, err)
					}
				}
			})
		}
	}
}

// Con el sello en su sitio, restaurarSello no lo pisa con la marca de un volcado
// anterior.
func TestRestaurarSelloNoPisaElBueno(t *testing.T) {
	dir := t.TempDir()
	volcadoSellado(t, dir)
	viejo, err := os.ReadFile(filepath.Join(dir, marcaOK))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(filepath.Join(dir, "snap.file"), []byte("otro estado"), 0o600),
		volcadoEnCurso(dir), sellarVolcado(dir, "", "", "", false),
		os.WriteFile(filepath.Join(dir, marcaEnCurso), viejo, 0o600),
		restaurarSello(dir), volcadoValido(dir, nil)); err != nil {
		t.Fatal(err)
	}
}

// Sin poder mirar si hay una marca, un volcado sin sello no se da por anterior a
// los sellos.
func TestVolcadoValidoConLaMarcaIlegible(t *testing.T) {
	dir := t.TempDir()
	volcadoSellado(t, dir)
	enCurso := filepath.Join(dir, marcaEnCurso)
	if err := errors.Join(os.Remove(filepath.Join(dir, marcaOK)), os.Symlink(enCurso, enCurso)); err != nil {
		t.Fatal(err)
	}
	if err := volcadoValido(dir, nil); err == nil || errors.Is(err, errVolcadoIncompleto) {
		t.Fatalf("volcadoValido = %v, quería el error de lectura", err)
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
