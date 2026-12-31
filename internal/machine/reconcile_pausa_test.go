package machine

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/juan52878911/kindling/internal/events"
	"github.com/juan52878911/kindling/pkg/api"
)

// A7: un reinicio del daemon a mitad de un Freeze o de un Commit deja un VMM
// vivo con el invitado en pausa y la máquina running en disco. reconcile le
// pregunta el estado (GET /) antes de readoptarlo.

// vmmEnPausaTrasReinicio deja lo que ve un daemon nuevo: la máquina id en
// estado st en disco, su VMM vivo y un fcFalso que contesta GET / con
// "Paused". reconcile habla con el falso (pruebasSocketVMM).
func vmmEnPausaTrasReinicio(t *testing.T, m *Manager, id string, st api.State) (*fcFalso, <-chan struct{}) {
	t.Helper()
	m.bus = events.New()
	if m.byID[id] == nil {
		m.addForTest(id)
	}
	m.mu.Lock()
	m.byID[id].State = st
	m.mu.Unlock()
	cmd, fin := vmmVivoDe(t, m, id)
	m.mu.Lock()
	m.byID[id].PID = cmd.Process.Pid
	m.mu.Unlock()
	falso := nuevoFcFalso(t)
	falso.ponerEstado("Paused")
	m.pruebasSocketVMM = func(string) string { return falso.Sock }
	return falso, fin
}

func readoptada(m *Manager, id string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.socket[id]
	return ok
}

// Pausada figurando running y sin volcado que valga (un Freeze cortado antes
// del sello, o una pausa a medias): se reanuda y se readopta.
func TestReconcileReanudaUnVMMEnPausaQueFiguraRunning(t *testing.T) {
	m := newTestManager(t)
	id := "a7a7000000000001"
	falso, fin := vmmEnPausaTrasReinicio(t, m, id, api.StateRunning)
	// La marca de un volcado en curso, sin sello: lo que deja Freeze.
	if err := volcadoEnCurso(m.dir(id)); err != nil {
		t.Fatal(err)
	}

	m.reconcile()

	if st := falso.verEstado(); st != "Running" {
		t.Fatalf("el VMM sigue %s: reconcile no lo reanudó", st)
	}
	if viva := vivaDe(t, m, id); viva.State != api.StateRunning || !readoptada(m, id) {
		t.Fatalf("estado %s, readoptada %v; quería running readoptada", viva.State, readoptada(m, id))
	}
	if !sigueVivo(fin) {
		t.Fatal("reconcile mató el VMM de una máquina que podía seguir")
	}
}

// Un freeze o un commit cortados pudieron volcar ya el diferencial, y con él
// dejar a cero el mapa de páginas sucias: antes de que el invitado vuelva a
// correr, su base está olvidada en disco, y el siguiente freeze es completo.
func TestReconcileOlvidaLaBaseAntesDeReanudarUnVolcadoCortado(t *testing.T) {
	for _, caso := range []string{"freeze", "commit", "mudo"} {
		t.Run(caso, func(t *testing.T) {
			m := newTestManager(t)
			id := "a7a7000000000021"
			falso, _ := vmmEnPausaTrasReinicio(t, m, id, api.StateRunning)
			m.mu.Lock()
			m.byID[id].DiffBase = "/snapshots/d/mem.file"
			m.mu.Unlock()
			if err := m.persistirYa(); err != nil {
				t.Fatal(err)
			}
			switch caso {
			case "freeze":
				if err := volcadoEnCurso(m.dir(id)); err != nil {
					t.Fatal(err)
				}
			case "commit":
				if err := marcarCommitEnCurso(m.dir(id), "dorado", 0, false); err != nil {
					t.Fatal(err)
				}
			case "mudo":
				falso.ponerEstado("")
			}
			enDisco := func() string {
				b, err := os.ReadFile(m.statePath())
				if err != nil {
					t.Error(err)
				}
				return string(b)
			}
			if !strings.Contains(enDisco(), "/snapshots/d/mem.file") {
				t.Fatal("el estado de partida no tiene la base")
			}
			falso.enGancho(func(metodo, ruta string) {
				if metodo == http.MethodPatch && ruta == "/vm" && strings.Contains(enDisco(), "/snapshots/d/mem.file") {
					t.Error("se reanuda con la base aún en disco")
				}
			})

			m.reconcile()

			if viva := vivaDe(t, m, id); viva.State != api.StateRunning || viva.DiffBase != "" {
				t.Fatalf("estado %s, base %q; quería running y sin base", viva.State, viva.DiffBase)
			}
			if strings.Contains(enDisco(), "/snapshots/d/mem.file") {
				t.Error("la base sigue en disco")
			}
		})
	}
}

// Si la reanudación falla, queda running con la transición freezing y
// pendiente para el vigilante: el planificador no le enruta nada.
func TestReconcileSinPoderReanudarLaDejaPendiente(t *testing.T) {
	m := newTestManager(t)
	id := "a7a7000000000002"
	falso, _ := vmmEnPausaTrasReinicio(t, m, id, api.StateRunning)
	falso.fallar(http.MethodPatch, "/vm", http.StatusBadRequest, "busy")

	m.reconcile()

	m.mu.RLock()
	_, pendiente := m.reanudaciones[id]
	tr := m.transicion[id]
	m.mu.RUnlock()
	if !pendiente || tr != api.TransitionFreezing {
		t.Fatalf("pendiente %v, transición %q; quería pendiente y freezing", pendiente, tr)
	}
}

// Un volcado sellado que no se puede comprobar (un EIO pasajero, un sello de un
// kling más nuevo) no es uno que no vale: el invitado no se reanuda, y la máquina
// queda congelada con su volcado.
func TestReconcileNoReanudaConUnSelloQueNoPudoComprobar(t *testing.T) {
	for caso, estropear := range map[string]func(ok string) error{
		"error de lectura": func(ok string) error { return errors.Join(os.Remove(ok), os.Mkdir(ok, 0o700)) },
		"kling más nuevo":  func(ok string) error { return os.WriteFile(ok, []byte(`{"schema":999}`), 0o600) },
	} {
		t.Run(caso, func(t *testing.T) {
			m := newTestManager(t)
			id := "a7a7000000000031"
			falso, _ := vmmEnPausaTrasReinicio(t, m, id, api.StateRunning)
			volcadoSellado(t, m.dir(id))
			if err := estropear(filepath.Join(m.dir(id), marcaOK)); err != nil {
				t.Fatal(err)
			}
			if err := volcadoValido(m.dir(id), nil); err == nil || errors.Is(err, errVolcadoIncompleto) {
				t.Fatalf("el caso no es el que dice: %v", err)
			}

			m.reconcile()

			if n := len(falso.llamadasA(http.MethodPatch, "/vm")); n != 0 {
				t.Errorf("reanudó al invitado con su volcado sellado (%d PATCH /vm)", n)
			}
			if viva := vivaDe(t, m, id); viva.State != api.StateWarm {
				t.Errorf("estado %s (%q), quería warm", viva.State, viva.LastErr)
			}
			if _, err := os.Lstat(filepath.Join(m.dir(id), marcaOK)); err != nil {
				t.Error("perdió el sello")
			}
		})
	}
}

// Cuando sí se reanuda, el sello ya no está: si luego muere el VMM, nadie carga
// aquella memoria sobre un disco que siguió. Sin poder retirarlo no se reanuda, y
// el vigilante lo reintenta con el mismo orden.
func TestReanudarTrasReinicioRetiraAntesElSello(t *testing.T) {
	m := newTestManager(t)
	id := "a7a7000000000032"
	falso, _ := vmmEnPausaTrasReinicio(t, m, id, api.StateRunning)
	dir := m.dir(id)
	volcadoSellado(t, dir)
	// Sellado pero con otra memoria: no vale.
	if err := os.WriteFile(filepath.Join(dir, "mem.file"), []byte("xyz"), 0o644); err != nil {
		t.Fatal(err)
	}
	falso.enGancho(func(metodo, ruta string) {
		if metodo == http.MethodPatch && ruta == "/vm" && existe(filepath.Join(dir, marcaOK)) {
			t.Error("se reanuda con el sello aún puesto")
		}
	})
	viejo := renombrarMarca
	t.Cleanup(func() { renombrarMarca = viejo })
	renombrarMarca = func(string, string) error { return syscall.EIO }

	m.reconcile()
	m.mu.Lock()
	m.socket[id] = falso.Sock
	m.mu.Unlock()
	m.reanudarPendientes()

	if n := len(falso.llamadasA(http.MethodPatch, "/vm")); n != 0 {
		t.Fatalf("reanudó sin poder retirar el sello (%d PATCH /vm)", n)
	}
	renombrarMarca = viejo
	m.reanudarPendientes()
	if st := falso.verEstado(); st != "Running" {
		t.Fatalf("el VMM sigue %s", st)
	}
	if m.hasSnapshot(id) {
		t.Error("el volcado viejo sigue valiendo")
	}
}

// Con la marca de commit y su VMM vivo en pausa (A11): reconcile le devuelve
// su overlay propio, lo reanuda y quita la marca. No pierde la RAM de una
// máquina sana.
func TestReconcileRevierteUnCommitCortado(t *testing.T) {
	m := newTestManager(t)
	id := "a7a7000000000003"
	falso, fin := vmmEnPausaTrasReinicio(t, m, id, api.StateRunning)
	if err := marcarCommitEnCurso(m.dir(id), "dorado", 0, false); err != nil {
		t.Fatal(err)
	}

	m.reconcile()

	drives := falso.llamadasA(http.MethodPatch, "/drives/overlay")
	if len(drives) != 1 || !strings.Contains(string(drives[0].Cuerpo), filepath.Join(m.dir(id), "overlay.ext4")) {
		t.Fatalf("PATCH /drives/overlay: %+v; quería uno con el overlay propio", drives)
	}
	if st := falso.verEstado(); st != "Running" {
		t.Fatalf("el VMM sigue %s: no se reanudó", st)
	}
	if viva := vivaDe(t, m, id); viva.State != api.StateRunning || !readoptada(m, id) {
		t.Fatalf("estado %s (%q), readoptada %v; quería running readoptada", viva.State, viva.LastErr, readoptada(m, id))
	}
	if existe(filepath.Join(m.dir(id), marcaCommit)) {
		t.Fatal("la marca de commit sigue tras devolverle el disco")
	}
	if !sigueVivo(fin) {
		t.Fatal("reconcile mató el VMM de una máquina que podía seguir")
	}
}

// Si no se le puede devolver el disco, el VMM no se reanuda: muere y la
// máquina queda failed, como antes.
func TestReconcileNoReadoptaUnCommitCortadoSiFallaElDisco(t *testing.T) {
	m := newTestManager(t)
	id := "a7a7000000000005"
	falso, fin := vmmEnPausaTrasReinicio(t, m, id, api.StateRunning)
	falso.fallar(http.MethodPatch, "/drives/overlay", 400, "no")
	if err := marcarCommitEnCurso(m.dir(id), "dorado", 0, false); err != nil {
		t.Fatal(err)
	}

	m.reconcile()

	if n := len(falso.llamadasA(http.MethodPatch, "/vm")); n != 0 {
		t.Fatalf("reconcile pidió %d PATCH /vm a un VMM que escribe en el dorado", n)
	}
	viva := vivaDe(t, m, id)
	if viva.State != api.StateFailed || !strings.Contains(viva.LastErr, "commit") || readoptada(m, id) {
		t.Fatalf("estado %s (%q), readoptada %v; quería failed sin readoptar", viva.State, viva.LastErr, readoptada(m, id))
	}
	select {
	case <-fin:
	case <-time.After(5 * time.Second):
		t.Fatal("killOrphanVMMs no mató el VMM del commit cortado")
	}
	// Muerto el VMM, el siguiente reinicio retira la marca.
	m.reconcile()
	if existe(filepath.Join(m.dir(id), marcaCommit)) {
		t.Fatal("la marca de commit sigue con el VMM ya muerto")
	}
}

// Con la máquina en pausa en disco (commitPausada): vuelve a su disco y sigue
// en pausa, sin Resume.
func TestReconcileRevierteUnCommitCortadoDeUnaPausada(t *testing.T) {
	m := newTestManager(t)
	id := "a7a7000000000004"
	falso, fin := vmmEnPausaTrasReinicio(t, m, id, api.StatePaused)
	if err := marcarCommitEnCurso(m.dir(id), "dorado", 0, false); err != nil {
		t.Fatal(err)
	}
	m.reconcile()
	if viva := vivaDe(t, m, id); viva.State != api.StatePaused || !readoptada(m, id) {
		t.Fatalf("estado %s; quería paused readoptada", viva.State)
	}
	if n := len(falso.llamadasA(http.MethodPatch, "/drives/overlay")); n != 1 {
		t.Fatalf("PATCH /drives/overlay: %d, quería 1", n)
	}
	if st := falso.verEstado(); st != "Paused" {
		t.Fatalf("el VMM está %s; una pausada sigue en pausa", st)
	}
	if !sigueVivo(fin) {
		t.Fatal("el VMM murió")
	}
}

// A3: la marca de un commit cortado es del VMM que lo hacía. reconcile la
// atiende con ese VMM vivo; con otro, arrancado después (kling start, como
// pide el error), la retira y readopta la máquina. Antes la marca sobrevivía
// y el siguiente reinicio del daemon mataba a una máquina sana.
func TestMarcaDeCommitNoMataAlVMMDeUnArranquePosterior(t *testing.T) {
	m := newTestManager(t)
	id := "a7a7000000000008"
	_, fin := vmmEnPausaTrasReinicio(t, m, id, api.StateRunning)
	m.mu.RLock()
	pidCommit := m.byID[id].PID
	m.mu.RUnlock()
	if err := marcarCommitEnCurso(m.dir(id), "dorado", pidCommit, false); err != nil {
		t.Fatal(err)
	}
	falso0 := nuevoFcFalso(t)
	falso0.ponerEstado("Paused")
	falso0.fallar(http.MethodPatch, "/drives/overlay", 400, "no")
	m.pruebasSocketVMM = func(string) string { return falso0.Sock }
	m.reconcile()
	if viva := vivaDe(t, m, id); viva.State != api.StateFailed {
		t.Fatalf("con el VMM del commit vivo: estado %s; quería failed", viva.State)
	}
	select {
	case <-fin:
	case <-time.After(5 * time.Second):
		t.Fatal("killOrphanVMMs no mató el VMM del commit cortado")
	}

	// Otro VMM, de un arranque posterior, con la marca aún en disco.
	falso, _ := vmmEnPausaTrasReinicio(t, m, id, api.StateRunning)
	falso.ponerEstado("Running")
	m.reconcile()
	if viva := vivaDe(t, m, id); viva.State != api.StateRunning || !readoptada(m, id) {
		t.Fatalf("con un VMM nuevo: estado %s (%q), readoptada %v; quería running readoptada",
			viva.State, viva.LastErr, readoptada(m, id))
	}
	if existe(filepath.Join(m.dir(id), marcaCommit)) {
		t.Fatal("la marca de otro VMM sigue en disco")
	}
}

// Las marcas sin PID (las de antes, aún en disco) siguen valiendo para
// cualquier VMM: es lo seguro con un disco que pudo quedar en el dorado.
func TestMarcaDeCommitSinPIDSigueValiendo(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, marcaCommit), []byte("dorado\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if hay, pid := marcaCommitDe(dir); !hay || pid != 0 {
		t.Fatalf("marca vieja: hay %v, pid %d; quería hay sin PID", hay, pid)
	}
	if err := marcarCommitEnCurso(dir, "dorado", 4321, false); err != nil {
		t.Fatal(err)
	}
	if hay, pid := marcaCommitDe(dir); !hay || pid != 4321 {
		t.Fatalf("marca nueva: hay %v, pid %d; quería 4321", hay, pid)
	}
}

// Start y el thaw de una failed retiran la marca una vez muerto el VMM viejo.
func TestStartYThawRetiranLaMarcaDeCommit(t *testing.T) {
	m := newTestManager(t)
	m.fcBin = filepath.Join(t.TempDir(), "no-hay-vmm")
	mc, _ := paradaParaStart(t, m, "a7a7000000000009")
	fallidaConVolcado(t, m, mc)
	marca := filepath.Join(m.dir(mc.ID), marcaCommit)

	if err := marcarCommitEnCurso(m.dir(mc.ID), "dorado", 0, false); err != nil {
		t.Fatal(err)
	}
	viva := vivaDe(t, m, mc.ID)
	if err := m.thawFallida(&viva); err != nil {
		t.Fatalf("thawFallida: %v", err)
	}
	if existe(marca) {
		t.Fatal("el thaw de una failed dejó la marca de commit")
	}

	if err := marcarCommitEnCurso(m.dir(mc.ID), "dorado", 0, false); err != nil {
		t.Fatal(err)
	}
	// Sin VMM que lanzar: el arranque falla, pero después de matar al viejo.
	if _, err := m.Start(t.Context(), mc.ID, nil); err == nil {
		t.Fatal("Start sin VMM no devolvió error")
	}
	if existe(marca) {
		t.Fatal("Start dejó la marca de commit")
	}
}

// reconcile reanuda el VMM en pausa sin tener m.mu: el Resume (hasta
// plazoEstadoVMM por VMM) y el digest del sello son E/S, y con m.mu tomado
// hacían esperar a todo lo que ya corre al arrancar el daemon.
func TestReconcileReanudaSinTenerElCandado(t *testing.T) {
	m := newTestManager(t)
	id := "a7a7000000000011"
	falso, _ := vmmEnPausaTrasReinicio(t, m, id, api.StateRunning)
	if err := volcadoEnCurso(m.dir(id)); err != nil {
		t.Fatal(err)
	}
	var libre, visto atomic.Bool
	falso.enGancho(func(metodo, ruta string) {
		if metodo != http.MethodPatch || ruta != "/vm" {
			return
		}
		visto.Store(true)
		if m.mu.TryLock() {
			m.mu.Unlock()
			libre.Store(true)
		}
	})

	m.reconcile()

	if !visto.Load() {
		t.Fatal("reconcile no reanudó el VMM")
	}
	if !libre.Load() {
		t.Fatal("reconcile tenía m.mu tomado mientras esperaba el Resume del VMM")
	}
	if viva := vivaDe(t, m, id); viva.State != api.StateRunning || !readoptada(m, id) {
		t.Fatalf("estado %s, readoptada %v; quería running readoptada", viva.State, readoptada(m, id))
	}
}

// Un thaw cortado después de retirar el sello y cargar el volcado: la
// máquina sigue warm en disco y su VMM vive, con el invitado despierto o en
// pausa. reconcile la readopta y le manda el resync del thaw, que no llegó a
// hacerse: si no, seguía con el reloj y la entropía del volcado.
func TestReconcileThawCortadoPasaPorElResync(t *testing.T) {
	for i, invitado := range []string{"Running", "Paused", "mudo"} {
		t.Run(invitado, func(t *testing.T) {
			m := newTestManager(t)
			id := "a7a700000000001" + string(rune('2'+i))
			congeladaParaThaw(t, m, id, 64)
			falso, _ := vmmEnPausaTrasReinicio(t, m, id, api.StateWarm)
			falso.ponerEstado(strings.TrimPrefix(invitado, "mudo"))
			if err := retirarSello(m.dir(id)); err != nil {
				t.Fatal(err)
			}
			agente, pedidos := agenteReloj(t, nil)
			m.mu.Lock()
			mc := m.byID[id]
			mc.Forwards = map[string]string{"8080": strings.TrimPrefix(agente.URL, "http://")}
			mc.Agent = &api.GuestAgent{Caps: []string{api.GuestCapResync}}
			m.mu.Unlock()

			m.reconcile()
			if invitado == "mudo" { // acaba de cargar después
				falso.ponerEstado("Paused")
				m.mu.Lock()
				m.socket[id] = falso.Sock
				m.mu.Unlock()
				m.reanudarPendientes()
			}

			if viva := vivaDe(t, m, id); viva.State != api.StateRunning || !readoptada(m, id) {
				t.Fatalf("estado %s, readoptada %v; quería running readoptada", viva.State, readoptada(m, id))
			}
			select {
			case req := <-pedidos:
				if req.Restore != api.ResyncThaw {
					t.Fatalf("Restore = %q; quería %q", req.Restore, api.ResyncThaw)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("la máquina readoptada a medio thaw no pasó por el resync")
			}
		})
	}
}
