package guest

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
)

// agenteTardio es un agente de preparación de snapshot por imagen, como lo
// deja NewDeferred con kling.imgsnap=1, ya registrado en un mux.
func agenteTardio(t *testing.T) (*Agent, *http.ServeMux) {
	t.Helper()
	a := &Agent{Reaper: DefaultReaper, Volumes: &Volumes{}, diferido: true,
		arrancado: make(chan struct{}), tardio: true, preparado: make(chan struct{})}
	a.Env = []string{"PATH=/usr/bin", "DE_LA_IMAGEN=1"}
	mux := http.NewServeMux()
	a.Register(mux)
	return a, mux
}

func pedir(mux *http.ServeMux, metodo, ruta, cuerpo string, ctx context.Context) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	r := httptest.NewRequest(metodo, ruta, strings.NewReader(cuerpo))
	if ctx != nil {
		r = r.WithContext(ctx)
	}
	r.Header.Set("Accept", "application/json")
	mux.ServeHTTP(rr, r)
	return rr
}

// Lo que el host congela es esto: un agente que contesta /healthz y /procs,
// anuncia que espera, y NO tiene aún ni el entorno de ninguna máquina ni el
// servicio lanzado. El entorno llega después, por POST /machine/start, y
// solo entonces se abren las rutas que dependen de él.
func TestArranqueTardioElEntornoLlegaDespues(t *testing.T) {
	a, mux := agenteTardio(t)
	close(a.preparado) // lo que hace FinishBoot en este modo

	rr := pedir(mux, "GET", "/healthz", "", nil)
	if rr.Code != 200 {
		t.Fatalf("/healthz antes del start: %d", rr.Code)
	}
	var h api.GuestHealth
	if err := json.Unmarshal(rr.Body.Bytes(), &h); err != nil || !slices.Contains(h.Caps, api.GuestCapLateStart) {
		t.Fatalf("/healthz no anuncia %s: %s (%v)", api.GuestCapLateStart, rr.Body, err)
	}
	if rr := pedir(mux, "GET", api.GuestProcsPath, "", nil); rr.Code != 200 {
		t.Fatalf("/procs antes del start: %d", rr.Code)
	}
	for _, kv := range a.Entorno() {
		if strings.HasPrefix(kv, "SECRETO=") {
			t.Fatalf("el entorno de la máquina ya estaba antes del start: %v", a.Entorno())
		}
	}
	// /ready depende del entorno: espera.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if rr := pedir(mux, "GET", api.GuestReadyPath, "", ctx); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("/ready antes del start: %d, quería 503", rr.Code)
	}

	cuerpo := `{"env":{"SECRETO":"s3cr3t","DE_LA_IMAGEN":"2"},"cmd":{"cmd":["--flag"]}}`
	if rr := pedir(mux, "POST", api.GuestStartPath, cuerpo, nil); rr.Code != http.StatusNoContent {
		t.Fatalf("start: %d %s", rr.Code, rr.Body)
	}
	select {
	case <-a.arrancado:
	default:
		t.Fatal("tras el start las rutas siguen esperando")
	}
	env := a.Entorno()
	if !slices.Contains(env, "SECRETO=s3cr3t") || !slices.Contains(env, "DE_LA_IMAGEN=2") || slices.Contains(env, "DE_LA_IMAGEN=1") {
		t.Fatalf("entorno tras el start: %v", env)
	}
	if a.machineCmd == nil || !slices.Equal(a.machineCmd.Cmd, []string{"--flag"}) {
		t.Fatalf("comando tras el start: %+v", a.machineCmd)
	}
	// Una sola vez: otra máquina no puede colarle su entorno a esta.
	if rr := pedir(mux, "POST", api.GuestStartPath, `{"env":{"OTRO":"x"}}`, nil); rr.Code != http.StatusConflict {
		t.Fatalf("segundo start: %d, quería 409", rr.Code)
	}
	if slices.Contains(a.Entorno(), "OTRO=x") {
		t.Fatal("el segundo start cambió el entorno")
	}
}

// El arranque que viene dentro del resync: el agente contesta started y lanza
// el servicio después, con las rutas esperando hasta entonces. Lo que no vale
// se contesta sin started y no gasta el único arranque.
func TestArranqueTardioEnElResync(t *testing.T) {
	falsos(t, nil, nil)
	a, mux := agenteTardio(t)
	resync := func(restore string, start *api.GuestStart) api.GuestResyncResult {
		t.Helper()
		b, err := json.Marshal(api.GuestResync{UnixNano: time.Now().UnixNano(), Entropy: make([]byte, api.GuestResyncEntropy),
			Restore: restore, Start: start})
		if err != nil {
			t.Fatal(err)
		}
		rr := pedir(mux, "POST", api.GuestResyncPath, string(b), nil)
		var res api.GuestResyncResult
		if err := json.Unmarshal(rr.Body.Bytes(), &res); rr.Code != 200 || err != nil {
			t.Fatalf("resync: %d %s (%v)", rr.Code, rr.Body, err)
		}
		return res
	}
	bueno := &api.GuestStart{Env: map[string]string{"SECRETO": "s3cr3t"}}
	if resync(api.ResyncInstance, bueno).Started {
		t.Fatal("aceptó el arranque sin haber acabado FinishBoot")
	}
	close(a.preparado)
	if resync(api.ResyncInstance, nil).Started || resync(api.ResyncThaw, bueno).Started ||
		resync(api.ResyncInstance, &api.GuestStart{Env: map[string]string{"1MAL": "x"}}).Started {
		t.Fatal("started en un resync que no arranca nada")
	}
	if !resync(api.ResyncInstance, bueno).Started {
		t.Fatal("no aceptó el arranque")
	}
	select {
	case <-a.arrancado:
	case <-time.After(5 * time.Second):
		t.Fatal("aceptó el arranque y no lo hizo")
	}
	if !slices.Contains(a.Entorno(), "SECRETO=s3cr3t") {
		t.Fatalf("entorno tras el resync: %v", a.Entorno())
	}
	// Una máquina ya arrancada en el volcado no vale: el host lo sabe por el 409.
	if resync(api.ResyncInstance, bueno).Started {
		t.Fatal("arrancó dos veces")
	}
	if rr := pedir(mux, "POST", api.GuestStartPath, "{}", nil); rr.Code != http.StatusConflict {
		t.Fatalf("start de una ya arrancada: %d, quería 409", rr.Code)
	}
}

// Close espera al arranque que el resync ya aceptó: si no, el servicio
// nacería después de pararlo, sin volúmenes.
func TestCloseEsperaAlArranqueAceptado(t *testing.T) {
	a, _ := agenteTardio(t)
	close(a.preparado)
	arrancar, _ := a.tomarArranque(&api.GuestStart{})
	if arrancar == nil {
		t.Fatal("no aceptó el arranque")
	}
	cerrado := make(chan struct{})
	go func() { defer close(cerrado); a.Close() }()
	select {
	case <-cerrado:
		t.Fatal("Close no esperó")
	case <-time.After(50 * time.Millisecond):
	}
	arrancar()
	select {
	case <-cerrado:
	case <-time.After(5 * time.Second):
		t.Fatal("Close no acabó tras el arranque")
	}
}

// Un cuerpo que no vale no gasta el único start.
func TestArranqueTardioRechazaYSigueEsperando(t *testing.T) {
	a, mux := agenteTardio(t)
	close(a.preparado)
	for _, c := range []string{`{"env":{"1MAL":"x"}}`, `{"env":{"A":"x\u0000y"}}`, `{`, `{"cmd":{"cmd":["a\u0000"]}}`} {
		if rr := pedir(mux, "POST", api.GuestStartPath, c, nil); rr.Code != http.StatusBadRequest {
			t.Errorf("start con %s: %d, quería 400", c, rr.Code)
		}
	}
	if rr := pedir(mux, "GET", api.GuestStartPath, "", nil); rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET start: %d", rr.Code)
	}
	select {
	case <-a.arrancado:
		t.Fatal("un start inválido arrancó la máquina")
	default:
	}
	if rr := pedir(mux, "POST", api.GuestStartPath, "", nil); rr.Code != http.StatusNoContent {
		t.Fatalf("start vacío: %d %s", rr.Code, rr.Body)
	}
}

// Sin kling.imgsnap no hay /machine/start ni se anuncia la capacidad: el host
// no puede tomar por preparada una máquina que ya lanzó su servicio.
func TestSinTardioNoHayStart(t *testing.T) {
	a := &Agent{Reaper: DefaultReaper, Volumes: &Volumes{}}
	mux := http.NewServeMux()
	a.Register(mux)
	if rr := pedir(mux, "POST", api.GuestStartPath, "{}", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("start sin el modo: %d, quería 404", rr.Code)
	}
	if slices.Contains(a.Caps(), api.GuestCapLateStart) {
		t.Fatal("anuncia late-start sin el modo")
	}
	if !IsControlPath(api.GuestStartPath) {
		t.Fatal("/machine/start no es ruta de control: el gateway lo reenviaría")
	}
}

// Close antes del start: ya no se lanza nada.
func TestArranqueTardioCloseImpideElStart(t *testing.T) {
	a, mux := agenteTardio(t)
	close(a.preparado)
	a.inicioUna.Do(func() {}) // lo que hace Close, sin desmontar nada
	if rr := pedir(mux, "POST", api.GuestStartPath, "{}", nil); rr.Code != http.StatusConflict {
		t.Fatalf("start tras Close: %d, quería 409", rr.Code)
	}
}

func TestMotivoSinTardio(t *testing.T) {
	plano := []byte("#!/bin/sh\n# kling base\nexport PATH=" + initPATH + "\nexport HOME=" + initHOME + "\nexec " + guestAgentPath + " -listen :8080\n")
	if _, ok := PlainEntrypoint(plano); !ok {
		t.Fatal("el /entrypoint de prueba no es el generado")
	}
	viejos := []any{esPID1, leerEntrypoint, servicioDeclarado}
	t.Cleanup(func() {
		esPID1 = viejos[0].(func() bool)
		leerEntrypoint = viejos[1].(func() ([]byte, error))
		servicioDeclarado = viejos[2].(func() (*Service, error))
	})
	casos := []struct {
		nombre string
		pid1   bool
		entry  []byte
		eerr   error
		svc    *Service
		vale   bool
	}{
		{"docker sin /entrypoint", true, nil, fs.ErrNotExist, newService(api.ServiceSpec{Argv: []string{"/app"}}), true},
		{"base generada", true, plano, nil, nil, true},
		{"entrypoint propio", true, []byte("#!/bin/sh\nmidaemon &\nexec /usr/local/bin/kling-guest\n"), nil, nil, false},
		{"no es PID 1", false, nil, fs.ErrNotExist, nil, false},
		{"init de la imagen", true, nil, fs.ErrNotExist, newService(api.ServiceSpec{Argv: []string{"/init"}, Init: true}), false},
	}
	for _, c := range casos {
		esPID1 = func() bool { return c.pid1 }
		leerEntrypoint = func() ([]byte, error) { return c.entry, c.eerr }
		servicioDeclarado = func() (*Service, error) { return c.svc, nil }
		if m := motivoSinTardio(); (m == "") != c.vale {
			t.Errorf("%s: motivo %q, quería apta=%v", c.nombre, m, c.vale)
		}
	}
}

// Si la respuesta se pierde, el host repite el resync: el agente contesta que
// sí al arranque que ya aceptó, no lo lanza otra vez y no limpia como si lo
// que corre viniera del dorado.
func TestArranqueRepetidoEnElResync(t *testing.T) {
	var segundos []string
	antes := hacerSegundoTiempo
	hacerSegundoTiempo = func(restore string, _ uint64) { segundos = append(segundos, restore) }
	t.Cleanup(func() { segundosVivos.Wait(); hacerSegundoTiempo = antes })
	falsos(t, nil, nil)
	a, _ := agenteTardio(t)
	close(a.preparado)
	resync := func(ctx context.Context, token string) (res api.GuestResyncResult) {
		t.Helper()
		b, _ := json.Marshal(api.GuestResync{UnixNano: time.Now().UnixNano(), Entropy: make([]byte, api.GuestResyncEntropy),
			Restore: api.ResyncInstance, Start: &api.GuestStart{Token: token}})
		rr := httptest.NewRecorder()
		resyncHandler(a.tomarArranque)(rr, httptest.NewRequest("POST", api.GuestResyncPath, bytes.NewReader(b)).WithContext(ctx))
		if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
			t.Fatalf("resync: %d %s", rr.Code, rr.Body)
		}
		return res
	}
	ido, irse := context.WithCancel(context.Background())
	irse()
	if resync(ido, "m1").Started {
		t.Fatal("aceptó el arranque de un host que ya no espera")
	}
	if !resync(context.Background(), "m1").Started || !resync(context.Background(), "m1").Started {
		t.Fatal("no aceptó el arranque, o no reconoció el repetido")
	}
	if resync(context.Background(), "m2").Started {
		t.Fatal("aceptó el arranque de otra máquina")
	}
	resyncMu.Lock() // el último segundo tiempo ya acabó
	defer resyncMu.Unlock()
	if quiere := []string{api.ResyncInstance, api.ResyncInstance, api.ResyncThaw, api.ResyncInstance}; !slices.Equal(segundos, quiere) {
		t.Fatalf("segundos tiempos %v, quería %v", segundos, quiere)
	}
}
