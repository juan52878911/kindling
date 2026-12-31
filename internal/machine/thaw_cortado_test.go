package machine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
)

// falloDeMarca hace fallar una de las operaciones de disco de las marcas.
type falloDeMarca struct {
	op     string // "rename", "escribir", "leer" o "sincronizar"; vacío, ninguna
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

// fallosDeMarcas reparte los fallos por directorio de máquina: las operaciones de
// las marcas son variables del paquete, y así los casos pueden ir en paralelo.
type fallosDeMarcas struct {
	mu        sync.Mutex
	en        map[string]*falloPuesto
	asentados map[string]bool // directorios sincronizados sin error
}

type falloPuesto struct {
	falloDeMarca
	veces int
}

func instalarFallos(t *testing.T) *fallosDeMarcas {
	r, e, l, s := renombrarMarca, escribirMarca, leerMarca, sincronizarDir
	t.Cleanup(func() { renombrarMarca, escribirMarca, leerMarca, sincronizarDir = r, e, l, s })
	fs := &fallosDeMarcas{en: map[string]*falloPuesto{}, asentados: map[string]bool{}}
	renombrarMarca = func(de, a string) error {
		return fs.con("rename", filepath.Dir(a), func() error { return r(de, a) })
	}
	escribirMarca = func(p string, b []byte, m os.FileMode) error {
		return fs.con("escribir", filepath.Dir(p), func() error { return e(p, b, m) })
	}
	leerMarca = func(p string) (b []byte, err error) {
		err = fs.con("leer", filepath.Dir(p), func() (err error) { b, err = l(p); return err })
		return b, err
	}
	sincronizarDir = func(d string) error {
		err := fs.con("sincronizar", d, func() error { return s(d) })
		if err == nil {
			fs.mu.Lock()
			fs.asentados[d] = true
			fs.mu.Unlock()
		}
		return err
	}
	return fs
}

func (fs *fallosDeMarcas) con(op, dir string, hacer func() error) error {
	fs.mu.Lock()
	f := fs.en[dir]
	toca := f != nil && f.op == op
	if toca {
		f.veces++
		toca = f.alguna == 0 || f.veces <= f.alguna
	}
	fs.mu.Unlock()
	if !toca {
		return hacer()
	}
	if f.hecho {
		if err := hacer(); err != nil {
			return err
		}
	}
	return f.err
}

// poner hace fallar f en dir y devuelve cómo quitarlo.
func (fs *fallosDeMarcas) poner(dir string, f falloDeMarca) func() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.en[dir] = &falloPuesto{falloDeMarca: f}
	return func() {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		delete(fs.en, dir)
	}
}

func (fs *fallosDeMarcas) asentado(dir string) bool {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.asentados[dir]
}

// Un corte en cualquier punto de un thaw, con el VMM vivo o muerto y con cada
// operación de las marcas fallando: tras los reinicios que hagan falta, un
// invitado que corrió no puede quedar con un volcado que valga. Cargarlo le
// pondría memoria vieja a un disco que siguió. Tampoco puede correr con el sello
// retirado solo en memoria: un corte del host lo devolvería.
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
	// El daemon murió entre el rename del sello y su fsync.
	sinAsentar := func(t *testing.T, dir string) {
		if err := os.Rename(filepath.Join(dir, marcaOK), filepath.Join(dir, marcaEnCurso)); err != nil {
			t.Fatal(err)
		}
	}
	intacto := func(*testing.T, string) {}
	marcas := instalarFallos(t)
	fallos := []falloDeMarca{{}}
	for _, err := range []error{syscall.EIO, syscall.ENOSPC, syscall.EMFILE} {
		for _, op := range []string{"rename", "escribir", "leer", "sincronizar"} {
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
		// Lo que dice el VMM tras el primer reinicio, si durante él no contestaba.
		luego      string
		sinAsentar bool // el sello no está retirado en disco
	}{
		{"lanzado, sello puesto", intacto, estadoNoArrancado, api.StateWarm, true, "", false},
		{"lanzado, sello retirado", sinSello, estadoNoArrancado, api.StateWarm, false, "", false},
		{"lanzado, sello puesto y marca vieja", conMarcaVieja, estadoNoArrancado, api.StateWarm, true, "", false},
		{"en pausa, sello puesto", intacto, "Paused", api.StateWarm, true, "", false},
		{"en pausa, sello retirado", sinSello, "Paused", api.StateWarm, false, "", false},
		{"en pausa, sello puesto y marca vieja", conMarcaVieja, "Paused", api.StateWarm, true, "", false},
		{"corre, sin apuntar", sinSello, "Running", api.StateWarm, false, "", false},
		{"corre", sinSello, "Running", api.StateRunning, false, "", false},
		{"en pausa, sello retirado, era failed", sinSello, "Paused", api.StateFailed, false, "", false},
		{"corre, era failed", sinSello, "Running", api.StateFailed, false, "", false},
		{"en pausa, sello retirado sin fsync", sinAsentar, "Paused", api.StateWarm, false, "", true},
		{"mudo, acaba en pausa", sinSello, "", api.StateWarm, false, "Paused", false},
		{"mudo, acaba en pausa, sello puesto", intacto, "", api.StateWarm, true, "Paused", false},
		{"mudo, acaba en pausa, sello puesto y marca vieja", conMarcaVieja, "", api.StateWarm, true, "Paused", false},
		{"mudo, acaba en pausa, sello retirado sin fsync", sinAsentar, "", api.StateWarm, false, "Paused", true},
		{"mudo, acaba en pausa, era failed", sinSello, "", api.StateFailed, false, "Paused", false},
		{"mudo, acaba corriendo", sinSello, "", api.StateWarm, false, "Running", false},
		{"mudo, no llegó a cargar", intacto, "", api.StateWarm, true, estadoNoArrancado, false},
		{"mudo, no llegó a cargar, sello retirado", sinSello, "", api.StateWarm, false, estadoNoArrancado, false},
	} {
		for _, vive := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/vmm vivo=%v", c.nombre, vive), func(t *testing.T) {
				t.Parallel()
				for _, f := range fallos {
					m := newTestManager(t)
					id := "c0c0c0c0c0c0c0c1"
					dir := m.dir(id)
					falso, _ := vmmEnPausaTrasReinicio(t, m, id, c.estado)
					falso.ponerEstado(c.vmm)
					falso.enGancho(func(metodo, ruta string) {
						if metodo == http.MethodPatch && ruta == "/vm" && c.sinAsentar && !marcas.asentado(dir) {
							t.Errorf("%s: se reanuda con el sello retirado solo en memoria", f)
						}
					})
					volcadoSellado(t, dir)
					c.disco(t, dir)
					congelada := time.Now()
					m.mu.Lock()
					m.byID[id].FrozenAt = &congelada
					m.mu.Unlock()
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
							quitar = marcas.poner(dir, f)
						}
						m.reconcile()
						if n == 0 && c.luego != "" {
							falso.ponerEstado(c.luego)
						}
						m.mu.Lock()
						if _, hay := m.socket[id]; hay {
							m.socket[id] = falso.Sock
						}
						m.mu.Unlock()
						m.reanudarPendientes()
						quitar()
						valido := volcadoValido(dir, nil) == nil
						if falso.verEstado() == "Running" && valido {
							t.Fatalf("%s: tras el reinicio %d el invitado corrió y su volcado vale (%s)", f, n+1, vivaDe(t, m, id).State)
						}
						if st := vivaDe(t, m, id).State; n == 1 && vive && falso.verEstado() == "Paused" && (st != api.StateWarm || !valido) {
							t.Fatalf("%s: el invitado sigue en pausa y la máquina figura %s", f, st)
						}
						// Con el VMM ya en pausa vale retirarlo: tiene la memoria cargada y
						// el vigilante lo reanuda, a más tardar en la vuelta siguiente.
						if usado := c.luego == "Paused" && (falso.verEstado() == "Running" || n == 0 && vive); c.sellado && !valido && !usado {
							t.Fatalf("%s: tras el reinicio %d se perdió un volcado sellado que nadie llegó a usar", f, n+1)
						}
					}
					if err := volcadoValido(dir, nil); vivaDe(t, m, id).State == api.StateWarm && err != nil {
						t.Fatalf("%s: quedó congelada sin un volcado que valga: %v", f, err)
					}
				}
			})
		}
	}
}

// El daemon murió con el VMM cargando en pausa, y el siguiente no consigue que
// conteste: espera a que lo haga y entonces lo reanuda. Antes la daba por despierta
// y el invitado se quedaba en pausa para siempre. Mientras tanto no se puede pausar
// ni guardar, que acabarían en un Resume con el sello puesto.
func TestReconcileThawCortadoConElVMMMudo(t *testing.T) {
	for _, sellado := range []bool{false, true} {
		t.Run(fmt.Sprintf("sellado=%v", sellado), func(t *testing.T) {
			m := newTestManager(t)
			id := "c0c0c0c0c0c0c0c2"
			falso, _ := vmmEnPausaTrasReinicio(t, m, id, api.StateWarm)
			falso.ponerEstado("")
			dir := m.dir(id)
			volcadoSellado(t, dir)
			if !sellado {
				if err := retirarSello(dir); err != nil {
					t.Fatal(err)
				}
			}
			m.reconcile()
			m.mu.Lock()
			m.socket[id] = falso.Sock
			m.mu.Unlock()
			m.reanudarPendientes() // sigue sin contestar
			if got, _ := m.Get(id); got == nil || got.Transition != api.TransitionFreezing {
				t.Fatalf("%+v: el planificador le enrutaría", got)
			}
			_, errPausa := m.Pause(context.Background(), id)
			_, errGuardar := m.Commit(context.Background(), id, "dorado", false)
			for _, err := range []error{errPausa, errGuardar} {
				if !errors.Is(err, ErrWrongState) {
					t.Fatalf("pausa: %v; commit: %v; quería que esperasen", errPausa, errGuardar)
				}
			}
			if n := len(falso.llamadasA(http.MethodPatch, "/vm")); n != 0 {
				t.Fatalf("%d PATCH /vm sin saber si había invitado", n)
			}
			if got := volcadoValido(dir, nil) == nil; got != sellado {
				t.Fatalf("volcado válido = %v antes de reanudar, quería %v", got, sellado)
			}

			falso.ponerEstado("Paused")
			m.reanudarPendientes()
			got, _ := m.Get(id)
			if falso.verEstado() != "Running" || got.State != api.StateRunning || got.Transition != "" {
				t.Fatalf("vmm %s, máquina %s, transición %q", falso.verEstado(), got.State, got.Transition)
			}
			if volcadoValido(dir, nil) == nil {
				t.Fatal("el invitado corre y su volcado vale")
			}
			if _, err := m.Pause(context.Background(), id); err != nil {
				t.Fatalf("despierta, no se deja pausar: %v", err)
			}
		})
	}
}

// Un VMM que contesta sin invitado rechaza el Resume con un 400. No está
// despierto: queda fallida, con su volcado intacto si nadie le quitó el sello.
func TestReconcileThawCortadoConElVMMMudoSinCargar(t *testing.T) {
	m := newTestManager(t)
	id := "c0c0c0c0c0c0c0c3"
	falso, muerto := vmmEnPausaTrasReinicio(t, m, id, api.StateWarm)
	falso.ponerEstado("")
	falso.fallar(http.MethodPatch, "/vm", http.StatusBadRequest, "not supported before starting the microVM")
	volcadoSellado(t, m.dir(id))
	m.reconcile()
	m.mu.Lock()
	m.socket[id] = falso.Sock
	m.mu.Unlock()
	falso.ponerEstado(estadoNoArrancado)
	m.reanudarPendientes()
	if st := vivaDe(t, m, id).State; st != api.StateFailed || sigueVivo(muerto) {
		t.Fatalf("estado %s, VMM vivo %v; quería failed sin VMM", st, sigueVivo(muerto))
	}
	if err := volcadoValido(m.dir(id), nil); err != nil {
		t.Fatalf("perdió un volcado que nadie cargó: %v", err)
	}
}

// El daemon murió entre el rename del sello y su fsync: el siguiente lo asienta
// antes de reanudar, y si no puede no reanuda.
func TestReconcileAsientaElSelloRetirado(t *testing.T) {
	m := newTestManager(t)
	id := "c0c0c0c0c0c0c0c4"
	falso, _ := vmmEnPausaTrasReinicio(t, m, id, api.StateWarm)
	dir := m.dir(id)
	volcadoSellado(t, dir)
	if err := os.Rename(filepath.Join(dir, marcaOK), filepath.Join(dir, marcaEnCurso)); err != nil {
		t.Fatal(err)
	}
	quitar := instalarFallos(t).poner(dir, falloDeMarca{op: "sincronizar", err: syscall.EIO})
	m.reconcile()
	m.mu.Lock()
	m.socket[id] = falso.Sock
	m.mu.Unlock()
	m.reanudarPendientes()
	quitar()
	if st := falso.verEstado(); st != "Paused" {
		t.Fatalf("el VMM está %s con el fsync fallando", st)
	}
	m.reanudarPendientes()
	if st := falso.verEstado(); st != "Running" {
		t.Fatalf("el VMM sigue %s", st)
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
