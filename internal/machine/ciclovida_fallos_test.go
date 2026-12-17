package machine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/juan52878911/kindling/internal/events"
	"github.com/juan52878911/kindling/pkg/api"
)

// Pruebas del nodo N1 del plan de remediación: fail() sobre la entrada viva
// (M-01), CPUPct y DriveID sin carreras (M-02, M-03) y el cerrojo de ciclo de
// vida durante el arranque (M-06). Las de Freeze usan el arnés de N0
// (fcFalso + vmmFalso): un fc.Client de verdad contra un VMM falso, sin KVM.

// maquinaCorriendo registra una máquina running con un VMM falso completo
// detrás y su PID anotado, como la dejaría un arranque que salió bien. Es
// maquinaConVMM más el PID, que es lo que kill() lee para matar.
func maquinaCorriendo(t *testing.T, m *Manager, id string) (*fcFalso, <-chan struct{}) {
	t.Helper()
	pid, muerto := vmmFalso(t, m, id)
	falso := nuevoFcFalso(t)
	mc := m.addForTest(id)
	m.mu.Lock()
	mc.PID = pid
	m.socket[id] = falso.Sock
	m.mu.Unlock()
	return falso, muerto
}

// vivaDe devuelve una copia de la entrada VIVA de byID, leída bajo el candado.
func vivaDe(t *testing.T, m *Manager, id string) api.Machine {
	t.Helper()
	m.mu.RLock()
	defer m.mu.RUnlock()
	mc := m.byID[id]
	if mc == nil {
		t.Fatalf("la máquina %s no está en byID", id)
	}
	return *mc
}

// M-01: fail() con una COPIA (lo que devuelve Get) escribía en la copia. El
// VMM moría pero la máquina seguía running con un PID muerto hasta que el
// vigilante la relabelaba, perdiendo el error real.
func TestFailSobreUnaCopiaMarcaLaViva(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	id := newID()
	m.addForTest(id)

	copia, ok := m.Get(id)
	if !ok {
		t.Fatal("Get no la encontró")
	}
	m.fail(copia, errors.New("el error de verdad"))

	viva := vivaDe(t, m, id)
	if viva.State != api.StateFailed {
		t.Errorf("estado de la viva = %s, quería failed", viva.State)
	}
	if viva.LastErr != "el error de verdad" {
		t.Errorf("LastErr de la viva = %q: se perdió el error real", viva.LastErr)
	}
	if viva.FailedAt == nil {
		t.Error("la viva no tiene FailedAt: gcFailed no la recogería nunca")
	}
}

// Si la máquina ya no está registrada, fail() no puede escribir en byID: cae
// sobre lo que le pasaron, sin pánico y sin resucitarla en byID.
func TestFailDeUnaMaquinaNoRegistradaNoLaResucita(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	mc := &api.Machine{ID: newID(), Name: "suelta", State: api.StateCreated}

	m.fail(mc, errors.New("boom"))

	if mc.State != api.StateFailed || mc.LastErr != "boom" {
		t.Errorf("la máquina suelta quedó %s / %q, quería failed / boom", mc.State, mc.LastErr)
	}
	m.mu.RLock()
	_, esta := m.byID[mc.ID]
	m.mu.RUnlock()
	if esta {
		t.Error("fail() metió en byID una máquina que no estaba")
	}
}

// M-01, el caso real: el volcado falla y la reanudación también. Desde A5 no
// se mata en el acto: queda running en transición freezing y el vigilante
// reintenta. Si pasado plazoReanudacion sigue sin contestar, la entrada VIVA
// queda failed con el error, no running con un PID muerto.
func TestFreezeQueNoPuedeReanudarMarcaFallidaLaViva(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	id := "f1ee2e0000000001"
	falso, muerto := maquinaCorriendo(t, m, id)

	falso.fallar(http.MethodPut, "/snapshot/create", http.StatusBadRequest, "disk full")
	// El Pause y el Resume van los dos a PATCH /vm: el fallo del Resume se
	// inyecta cuando llega el volcado, que es justo entre uno y otro.
	falso.enGancho(func(metodo, ruta string) {
		if ruta == "/snapshot/create" {
			falso.fallar(http.MethodPatch, "/vm", http.StatusBadRequest, "vcpu stuck")
		}
	})

	if _, err := m.Freeze(context.Background(), id); err == nil {
		t.Fatal("Freeze con el volcado roto no devolvió error")
	}
	if viva := vivaDe(t, m, id); viva.State != api.StateRunning {
		t.Fatalf("estado = %s, quería running a la espera del vigilante", viva.State)
	}
	if got, _ := m.Get(id); got == nil || got.Transition != api.TransitionFreezing {
		t.Fatalf("Transition = %+v, quería freezing: el planificador le enrutaría", got)
	}
	if !sigueVivo(muerto) {
		t.Fatal("mató el VMM sin dar al vigilante la ocasión de reanudarla")
	}

	// Una vuelta del vigilante dentro del plazo: sigue sin contestar, sigue igual.
	m.reanudarPendientes()
	if viva := vivaDe(t, m, id); viva.State != api.StateRunning {
		t.Fatalf("estado tras reintentar = %s", viva.State)
	}

	// Pasado el plazo: perdida.
	viejo := plazoReanudacion
	plazoReanudacion = 0
	t.Cleanup(func() { plazoReanudacion = viejo })
	m.reanudarPendientes()

	viva := vivaDe(t, m, id)
	if viva.State != api.StateFailed {
		t.Fatalf("estado de la viva = %s, quería failed: el gateway le seguiría enrutando", viva.State)
	}
	if !strings.Contains(viva.LastErr, "could not resume") || !strings.Contains(viva.LastErr, "vcpu stuck") {
		t.Errorf("LastErr = %q: no cuenta que no se pudo reanudar ni por qué", viva.LastErr)
	}
	select {
	case <-muerto:
	case <-time.After(5 * time.Second):
		t.Error("el VMM sigue vivo: fail() no lo mató")
	}
	if got, _ := m.Get(id); got != nil && got.Transition != "" {
		t.Errorf("Transition = %q en una fallida", got.Transition)
	}
}

// Con un sello que falla el volcado no vale, y el VMM, que no se mata hasta
// tenerlo, reanuda el invitado: la máquina sigue corriendo con su RAM, sin
// restos, y se puede volver a congelar.
func TestFreezeConSelloFallidoSigueCorriendo(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	id := "f1ee2e0000000006"
	// Sin proceso detrás (PID 0), como TestFreezeSeVeEnTransicion: así corre
	// también fuera de Linux, y matar el VMM no es lo que se prueba aquí.
	m.addForTest(id)
	dir := m.dir(id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	falso := nuevoFcFalso(t)
	m.mu.Lock()
	m.socket[id] = falso.Sock
	m.mu.Unlock()
	// El volcado "escribe" la memoria pero no el estado: digest.File del
	// snap.file falla al sellar.
	conEstado := false
	falso.enGancho(func(metodo, ruta string) {
		if ruta == "/snapshot/create" {
			if conEstado {
				if err := os.WriteFile(filepath.Join(dir, "snap.file"), []byte("snap"), 0o600); err != nil {
					t.Error(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "mem.file"), make([]byte, 4096), 0o600); err != nil {
				t.Error(err)
			}
		}
	})

	if _, err := m.Freeze(context.Background(), id); err == nil {
		t.Fatal("Freeze con el sello roto no devolvió error")
	} else if !strings.Contains(err.Error(), "sealing") {
		t.Errorf("error = %v: no dice que falló el sello", err)
	}
	if viva := vivaDe(t, m, id); viva.State != api.StateRunning || viva.Transition != "" {
		t.Fatalf("estado = %s (%s), quería running", viva.State, viva.Transition)
	}
	if p := falso.llamadasA(http.MethodPatch, "/vm"); len(p) == 0 || !strings.Contains(string(p[len(p)-1].Cuerpo), "Resumed") {
		t.Errorf("el invitado no se reanudó: %v", p)
	}
	for _, f := range []string{marcaEnCurso, marcaOK, "mem.file", "snap.file"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Errorf("queda %s de un volcado que no vale", f)
		}
	}
	conEstado = true
	if _, err := m.Freeze(context.Background(), id); err != nil {
		t.Fatalf("el freeze siguiente: %v", err)
	}
	if viva := vivaDe(t, m, id); viva.State != api.StateWarm {
		t.Errorf("estado = %s, quería warm", viva.State)
	}
}

// A5: si la reanudación falla y luego el VMM contesta (acabó lo que estaba
// escribiendo), el vigilante la reanuda y le quita la transición.
func TestFreezeReanudacionPendienteLaRecuperaElVigilante(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	id := "f1ee2e0000000005"
	falso, muerto := maquinaCorriendo(t, m, id)
	falso.fallar(http.MethodPut, "/snapshot/create", http.StatusBadRequest, "disk full")
	falso.enGancho(func(metodo, ruta string) {
		if ruta == "/snapshot/create" {
			falso.fallar(http.MethodPatch, "/vm", http.StatusBadRequest, "busy")
		}
	})
	if _, err := m.Freeze(context.Background(), id); err == nil {
		t.Fatal("Freeze con el volcado roto no devolvió error")
	}
	falso.dejarDeFallar(http.MethodPatch, "/vm")
	m.reanudarPendientes()
	if viva := vivaDe(t, m, id); viva.State != api.StateRunning {
		t.Fatalf("estado = %s, quería running", viva.State)
	}
	if got, _ := m.Get(id); got == nil || got.Transition != "" {
		t.Fatalf("Transition = %+v, quería vacía tras reanudar", got)
	}
	if len(m.Atascadas()) != 0 {
		t.Fatal("sigue pendiente tras reanudar")
	}
	if !sigueVivo(muerto) {
		t.Fatal("mató el VMM de una máquina que se reanudó")
	}
	pausas := falso.llamadasA(http.MethodPatch, "/vm")
	if n := len(pausas); n != 3 || !strings.Contains(string(pausas[n-1].Cuerpo), "Resumed") {
		t.Fatalf("PATCH /vm = %d, quería pausa, reanudación fallida y la del vigilante", n)
	}
}

// A5: un Ctrl-C en `kling freeze` a mitad del volcado ya no lo corta. Antes
// el ctx cancelado abortaba la petición con el VMM aún escribiendo, se borraba
// lo escrito y la reanudación de 30 s no contestaba: SIGKILL.
func TestFreezeCanceladoAMitadTerminaElVolcado(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	t.Setenv("KLING_MIN_FREE_DISK_MIB", "0")
	id := "f1ee2e0000000006"
	falso, muerto := maquinaCorriendo(t, m, id)
	dir := m.dir(id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.byID[id].MemMiB = 1
	m.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	falso.enGancho(func(metodo, ruta string) {
		if metodo == http.MethodPut && ruta == "/snapshot/create" {
			// El cliente se va mientras el VMM escribe.
			cancel()
			time.Sleep(50 * time.Millisecond)
			_ = os.WriteFile(filepath.Join(dir, "snap.file"), []byte("snap"), 0o644)
			escribirPaginas(t, filepath.Join(dir, "mem.file"), paginaDe('A'))
		}
	})
	if _, err := m.Freeze(ctx, id); err != nil {
		t.Fatalf("Freeze cancelado a mitad: %v", err)
	}
	if viva := vivaDe(t, m, id); viva.State != api.StateWarm {
		t.Fatalf("estado = %s, quería frozen", viva.State)
	}
	select {
	case <-muerto:
	case <-time.After(5 * time.Second):
		t.Error("el VMM sigue vivo tras congelar")
	}
	if !existe(filepath.Join(dir, marcaOK)) {
		t.Error("el volcado no quedó sellado")
	}
}

// El otro lado: si el volcado falla pero la reanudación sale bien, la máquina
// sigue sana. Marcarla fallida mataría trabajo del usuario por un disco lleno.
func TestFreezeFallidaPeroReanudadaSigueRunning(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	id := "f1ee2e0000000002"
	falso, muerto := maquinaCorriendo(t, m, id)
	falso.fallar(http.MethodPut, "/snapshot/create", http.StatusBadRequest, "disk full")

	if _, err := m.Freeze(context.Background(), id); err == nil {
		t.Fatal("Freeze con el volcado roto no devolvió error")
	}

	viva := vivaDe(t, m, id)
	if viva.State != api.StateRunning {
		t.Errorf("estado = %s, quería running: se reanudó bien", viva.State)
	}
	if viva.LastErr != "" {
		t.Errorf("LastErr = %q en una máquina sana", viva.LastErr)
	}
	if !sigueVivo(muerto) {
		t.Error("mató el VMM de una máquina que se reanudó bien")
	}
	llamadas := falso.todas()
	var orden []string
	for _, l := range llamadas {
		// Las lecturas repetidas de las estadísticas (esperando el informe
		// fresco, globo_ritmo.go) cuentan como una.
		if l.Metodo+" "+l.Ruta == "GET /balloon/statistics" && len(orden) > 0 && orden[len(orden)-1] == "GET /balloon/statistics" {
			continue
		}
		orden = append(orden, l.Metodo+" "+l.Ruta)
	}
	// La consulta al globo de antes del volcado (apreton_volcado.go) solo se
	// hace donde el apretón está encendido: se pide un informe fresco bajando
	// el intervalo y se vuelve al de reposo; el falso contesta todo a cero y
	// no se infla nada.
	want := []string{"PATCH /vm", "PUT /snapshot/create", "PATCH /vm"}
	if !globoSinEstadisticas {
		want = append([]string{"GET /balloon/statistics", "PATCH /balloon/statistics",
			"GET /balloon/statistics", "PATCH /balloon/statistics"}, want...)
	}
	if strings.Join(orden, ",") != strings.Join(want, ",") {
		t.Errorf("llamadas = %v, quería %v", orden, want)
	}
	if n := len(llamadas); n == len(want) && !strings.Contains(string(llamadas[n-1].Cuerpo), "Resumed") {
		t.Errorf("la última llamada no reanuda: %s", llamadas[n-1].Cuerpo)
	}
}

// Una pausa que falla también reanuda (pudo llegar al VMM sin que llegara la
// respuesta) y retira la marca de volcado en curso; la máquina sigue running.
func TestFreezeConPausaFallidaReanudaYLimpia(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	id := "f1ee2e0000000004"
	falso, muerto := maquinaCorriendo(t, m, id)
	falso.fallar(http.MethodPatch, "/vm", http.StatusBadRequest, "pause timed out")

	if _, err := m.Freeze(context.Background(), id); err == nil {
		t.Fatal("Freeze con la pausa rota no devolvió error")
	}
	pausas := falso.llamadasA(http.MethodPatch, "/vm")
	if len(pausas) != 2 || !strings.Contains(string(pausas[1].Cuerpo), "Resumed") {
		t.Fatalf("PATCH /vm = %d llamadas, quería la pausa y el intento de reanudar", len(pausas))
	}
	if viva := vivaDe(t, m, id); viva.State != api.StateRunning {
		t.Errorf("estado = %s, quería running", viva.State)
	}
	if !sigueVivo(muerto) {
		t.Error("mató el VMM de una máquina que no llegó a volcarse")
	}
	if _, err := os.Stat(filepath.Join(m.dir(id), marcaEnCurso)); err == nil {
		t.Error("quedó la marca de volcado en curso")
	}
}

// Con el volcado del último thaw aún en disco, una pausa fallida deja la
// marca: sin ella ni sello, ese volcado viejo pasaba por anterior a los sellos
// y reconcile la daba por warm sobre un disco que ya se había escrito.
func TestFreezeConPausaFallidaNoValidaUnVolcadoViejo(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	id := "f1ee2e0000000005"
	falso, _ := maquinaCorriendo(t, m, id)
	dir := m.dir(id)
	volcadoSellado(t, dir)
	if err := retirarSello(dir); err != nil { // lo que deja el thaw
		t.Fatal(err)
	}
	falso.fallar(http.MethodPatch, "/vm", http.StatusBadRequest, "pause timed out")
	if _, err := m.Freeze(context.Background(), id); err == nil {
		t.Fatal("Freeze con la pausa rota no devolvió error")
	}
	if volcadoValido(dir, nil) == nil {
		t.Fatal("tras la pausa fallida, el volcado del thaw anterior vuelve a valer")
	}
}

// Freeze no suelta los volúmenes (solo los vacía): si el volcado falla y la
// máquina se reanuda, los sigue teniendo montados y no hay nada que pedirle a
// su agente. Pedírselo era un viaje de hasta 50 s con el cerrojo tomado, y
// con un puente sin /volume/acquire el error se tiraba sin más.
func TestFreezeFallidaNoPideLosVolumenes(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	id := "f1ee2e0000000003"
	falso, muerto := maquinaCorriendo(t, m, id)
	falso.fallar(http.MethodPut, "/snapshot/create", http.StatusBadRequest, "disk full")

	var mu sync.Mutex
	var rutas []string
	agente := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		rutas = append(rutas, r.URL.Path)
		mu.Unlock()
		if r.URL.Path == "/volume/acquire" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(agente.Close)
	m.mu.Lock()
	mc := m.byID[id]
	mc.Volumes = []api.VolumeAttachment{{Name: "datos", Mount: "/datos", DriveID: "volume0"}}
	mc.Forwards = map[string]string{"8080": strings.TrimPrefix(agente.URL, "http://")}
	m.mu.Unlock()

	if _, err := m.Freeze(context.Background(), id); err == nil {
		t.Fatal("Freeze con el volcado roto no devolvió error")
	}

	viva := vivaDe(t, m, id)
	if viva.State != api.StateRunning || viva.LastErr != "" {
		t.Errorf("estado = %s / %q, quería running sin error: se reanudó bien", viva.State, viva.LastErr)
	}
	if !sigueVivo(muerto) {
		t.Error("mató el VMM de una máquina que se reanudó bien")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, r := range rutas {
		if r == "/volume/acquire" {
			t.Errorf("pidió /volume/acquire tras un freeze fallido (rutas: %v): los volúmenes nunca se soltaron", rutas)
		}
	}
	if !slices.Contains(rutas, "/volume/sync") {
		t.Errorf("rutas = %v: el agente falso no recibió el vaciado, la prueba no mira lo que debe", rutas)
	}
}

// M-03: la foto de state.json no puede compartir arrays ni mapas con la
// máquina viva. Con la copia por valor, escribir en su sitio sobre Volumes o
// Labels de la viva cambiaba también la foto, que se serializa fuera del
// candado. La foto la saca el escritor (fotoEstadoLocked, ver persist): se
// toma aquí igual, con m.mu, y se escribe encima de la viva después.
func TestPersistNoComparteMemoriaConLaViva(t *testing.T) {
	m := newTestManager(t)
	id := newID()
	mc := m.addForTest(id)
	m.mu.Lock()
	mc.Volumes = []api.VolumeAttachment{{Name: "datos", DriveID: "volume0"}}
	mc.Shares = []api.ShareAttachment{{Mode: "copy", Mount: "/m", Source: "/a"}}
	mc.AllowDomains = []string{"example.com"}
	mc.Labels = map[string]string{"k": "v"}
	mc.Forwards = map[string]string{"8080": "127.0.0.1:1"}
	lista := m.fotoEstadoLocked()
	// Lo que hacía withDriveIDs antes: escribir en su sitio.
	mc.Volumes[0].DriveID = "otro"
	mc.Shares[0].Source = "/b"
	mc.AllowDomains[0] = "evil.com"
	mc.Labels["k"] = "cambiada"
	mc.Forwards["8080"] = "127.0.0.1:2"
	m.mu.Unlock()

	var foto *api.Machine
	for i := range lista {
		if lista[i].ID == id {
			foto = &lista[i]
		}
	}
	if foto == nil {
		t.Fatal("la máquina no está en la foto")
	}
	if foto.Volumes[0].DriveID != "volume0" {
		t.Errorf("Volumes de la foto = %q: comparte el array con la viva", foto.Volumes[0].DriveID)
	}
	if foto.Shares[0].Source != "/a" {
		t.Errorf("Shares de la foto = %q: comparte el array con la viva", foto.Shares[0].Source)
	}
	if foto.AllowDomains[0] != "example.com" {
		t.Errorf("AllowDomains de la foto = %q: comparte el array con la viva", foto.AllowDomains[0])
	}
	if foto.Labels["k"] != "v" {
		t.Errorf("Labels de la foto = %q: comparte el mapa con la viva", foto.Labels["k"])
	}
	if foto.Forwards["8080"] != "127.0.0.1:1" {
		t.Errorf("Forwards de la foto = %q: comparte el mapa con la viva", foto.Forwards["8080"])
	}
}

// M-03 bajo -race: runFrom anota los DriveID mientras persistLoop serializa
// la foto anterior fuera del candado. Con arrays compartidos, el detector de
// carreras lo ve aquí.
func TestPersistYDriveIDsSinCarrera(t *testing.T) {
	m := newTestManager(t)
	id := newID()
	mc := m.addForTest(id)
	m.mu.Lock()
	mc.Volumes = []api.VolumeAttachment{{Name: "a"}, {Name: "b"}}
	m.persist()
	m.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := range 200 {
			m.mu.Lock()
			ids := []string{"volume0", "volume1"}
			if i%2 == 1 {
				ids = []string{"volume", ""}
			}
			mc.Volumes = withDriveIDs(mc.Volumes, ids)
			m.persist()
			m.mu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		for range 200 {
			m.writePending()
		}
	}()
	wg.Wait()
}

// withDriveIDs devuelve un slice nuevo: el que recibe puede estar compartido
// con cualquier copia tomada antes (List, Get, una foto de persist).
func TestWithDriveIDsNoTocaElOriginal(t *testing.T) {
	orig := []api.VolumeAttachment{{Name: "a", DriveID: "viejo"}, {Name: "b"}}
	got := withDriveIDs(orig, []string{"volume0", ""})

	if orig[0].DriveID != "viejo" {
		t.Errorf("withDriveIDs escribió en el slice que recibió: %q", orig[0].DriveID)
	}
	if got[0].DriveID != "volume0" || got[1].DriveID != "" {
		t.Errorf("resultado = %+v", got)
	}
	if &got[0] == &orig[0] {
		t.Error("withDriveIDs devolvió el mismo array")
	}
}

// arranqueParado lanza un Run de verdad y lo para justo después de publicar la
// máquina, con su cerrojo tomado, hasta que el test mande por continuar lo que
// debe devolver el gancho. Sin KVM, red ni firecracker: Run llega hasta ahí
// con una imagen y un kernel de pega y mkfs.ext4. Si el entorno no da para
// eso (sin mkfs.ext4, sin memoria), la prueba se salta.
func arranqueParado(t *testing.T, m *Manager) (id string, continuar chan<- error, resultado <-chan error) {
	t.Helper()
	img := "prueba-n1"
	for _, f := range []string{m.imagePath(img), m.KernelPath()} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("no es un disco"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dentro := make(chan string, 1)
	cont := make(chan error)
	m.pruebaTrasPublicar = func(id string) error {
		dentro <- id
		return <-cont
	}
	res := make(chan error, 1)
	go func() {
		_, err := m.Run(context.Background(), api.RunRequest{Image: img, VCPUs: 1, MemMiB: 64})
		res <- err
	}()
	select {
	case id = <-dentro:
	case err := <-res:
		t.Skipf("Run no llegó a publicar la máquina en este entorno: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("Run no llegó a publicar la máquina en 30 s")
	}
	return id, cont, res
}

// M-06: un Remove sobre una máquina que está arrancando esperaba... a nada.
// Veía created con PID 0, no mataba nada, borraba el directorio y la entrada,
// y el arranque seguía y lanzaba un VMM huérfano. Ahora Run tiene el cerrojo
// desde que la publica, y Remove espera a que el arranque acabe.
func TestRemoveEsperaAlArranque(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	id, continuar, resultado := arranqueParado(t, m)

	borrada := make(chan error, 1)
	go func() { borrada <- m.Remove(id) }()

	select {
	case err := <-borrada:
		t.Fatalf("Remove no esperó al arranque (err=%v): borraría la máquina bajo boot()", err)
	case <-time.After(200 * time.Millisecond):
	}
	// Sigue ahí, a medio construir, y su directorio también.
	if st := vivaDe(t, m, id).State; st != api.StateCreated {
		t.Errorf("estado durante el arranque = %s, quería created", st)
	}
	if _, err := os.Stat(m.dir(id)); err != nil {
		t.Errorf("el directorio desapareció durante el arranque: %v", err)
	}

	continuar <- errors.New("arranque interrumpido por la prueba")
	select {
	case err := <-resultado:
		if err == nil {
			t.Error("Run devolvió éxito tras un fallo inyectado")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run no terminó")
	}
	select {
	case err := <-borrada:
		if err != nil {
			t.Errorf("Remove tras el arranque: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Remove no terminó tras el arranque")
	}

	m.EsperarBorrados(5 * time.Second)
	m.mu.RLock()
	_, sigue := m.byID[id]
	m.mu.RUnlock()
	if sigue {
		t.Error("la máquina sigue en byID")
	}
	if _, err := os.Stat(m.dir(id)); !os.IsNotExist(err) {
		t.Errorf("el directorio sigue ahí: %v", err)
	}
	if n := m.lifecycle.vivos(); n != 0 {
		t.Errorf("quedaron %d cerrojos: Run no soltó el suyo", n)
	}
}

// Stop, igual: espera al arranque en vez de actuar sobre una máquina a medias.
func TestStopEsperaAlArranque(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	id, continuar, resultado := arranqueParado(t, m)

	parada := make(chan struct{})
	go func() {
		_, _ = m.Stop(id)
		close(parada)
	}()
	select {
	case <-parada:
		t.Fatal("Stop no esperó al arranque")
	case <-time.After(200 * time.Millisecond):
	}

	continuar <- errors.New("arranque interrumpido por la prueba")
	<-resultado
	select {
	case <-parada:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop no terminó tras el arranque")
	}
}

// Stop que espera el cerrojo mientras la borran: al conseguirlo ya no existe,
// y lo dice. Antes seguía con la copia de antes de esperar: desmontaba su red,
// borraba su volcado y contestaba "stopped" de una máquina que no estaba.
func TestStopDeUnaBorradaMientrasEsperaNoExiste(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	id := "f1ee2e0000000007"
	m.addForTest(id)
	dir := m.dir(id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Un testigo: Stop borra el volcado de la máquina que para.
	testigo := filepath.Join(dir, "snap.file")
	if err := os.WriteFile(testigo, []byte("snap"), 0o644); err != nil {
		t.Fatal(err)
	}

	soltar := m.lock(id) // el Remove que la está borrando
	parada := make(chan error, 1)
	go func() {
		_, err := m.Stop(id)
		parada <- err
	}()
	select {
	case err := <-parada:
		t.Fatalf("Stop no esperó al cerrojo: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	m.mu.Lock()
	delete(m.byID, id)
	m.mu.Unlock()
	soltar()

	select {
	case err := <-parada:
		if !errors.Is(err, ErrNoMachine) {
			t.Fatalf("Stop de una borrada = %v, quería ErrNoMachine", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stop no terminó")
	}
	if _, err := os.Stat(testigo); err != nil {
		t.Errorf("Stop siguió con la copia de antes y tocó su directorio: %v", err)
	}
}

// Freeze sobre una máquina que estaba arrancando: espera el cerrojo y, al
// conseguirlo, vuelve a leerla. Antes seguía con la copia de ANTES de esperar
// y rechazaba una máquina recién arrancada "por estar created".
func TestFreezeEsperaAlArranqueYReleeLaMaquina(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	id := "f1ee2e0000000003"
	pid, muerto := vmmFalso(t, m, id)
	falso := nuevoFcFalso(t)
	mc := m.addForTest(id)
	m.mu.Lock()
	mc.State = api.StateCreated // como la deja Run al publicarla
	m.mu.Unlock()
	// Como un VMM de verdad: el volcado deja los dos ficheros, o no hay sello.
	falso.enGancho(func(metodo, ruta string) {
		if ruta == "/snapshot/create" {
			_ = os.WriteFile(filepath.Join(m.dir(id), "snap.file"), []byte("snap"), 0o644)
			_ = os.WriteFile(filepath.Join(m.dir(id), "mem.file"), []byte("mem"), 0o644)
		}
	})

	soltar := m.lock(id) // Run arrancándola
	congelada := make(chan error, 1)
	go func() {
		_, err := m.Freeze(context.Background(), id)
		congelada <- err
	}()
	select {
	case err := <-congelada:
		t.Fatalf("Freeze no esperó al arranque: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	// El arranque termina bien: PID, socket y running, como al final de Run.
	m.mu.Lock()
	mc.PID, mc.State = pid, api.StateRunning
	m.socket[id] = falso.Sock
	m.mu.Unlock()
	soltar()

	select {
	case err := <-congelada:
		if err != nil {
			t.Fatalf("Freeze tras el arranque: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Freeze no terminó")
	}
	if st := vivaDe(t, m, id).State; st != api.StateWarm {
		t.Errorf("estado = %s, quería warm", st)
	}
	select {
	case <-muerto:
	case <-time.After(5 * time.Second):
		t.Error("el VMM sigue vivo tras congelar")
	}
}
