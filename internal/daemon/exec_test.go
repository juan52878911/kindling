package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/juan52878911/kindling/internal/events"
	"github.com/juan52878911/kindling/internal/machine"
	"github.com/juan52878911/kindling/pkg/api"
	"github.com/juan52878911/kindling/pkg/guest"
)

func eventsFrom(lines ...string) io.Reader {
	return strings.NewReader(strings.Join(lines, "\n") + "\n")
}

func collect(evs iter.Seq[api.ExecEvent]) []api.ExecEvent {
	var out []api.ExecEvent
	for ev := range evs {
		ev.Data = bytes.Clone(ev.Data)
		out = append(out, ev)
	}
	return out
}

func TestReadExecEventsNoSeFiaDelInvitado(t *testing.T) {
	// El invitado manda más de lo pedido, un flujo con nombre raro, y sigue
	// escribiendo después del final: nada de eso llega a quien llama.
	evs := collect(readExecEvents(eventsFrom(
		`{"stream":"stdout","data":"`+b64("abcdef")+`"}`,
		`{"stream":"evil","data":"`+b64("zzz")+`"}`,
		`{"stream":"stdout","data":"`+b64("ghi")+`"}`,
		`{"exit":0,"duration_ms":5}`,
		`{"stream":"stdout","data":"`+b64("despues")+`"}`,
	), 4))
	if len(evs) != 2 {
		t.Fatalf("events %+v", evs)
	}
	if string(evs[0].Data) != "abcd" {
		t.Fatalf("first chunk %q", evs[0].Data)
	}
	if evs[1].Exit == nil || !evs[1].Truncated {
		t.Fatalf("final %+v: the daemon cut the output, it must say so", evs[1])
	}
}

func TestReadExecEventsSinFinalEsError(t *testing.T) {
	evs := collect(readExecEvents(eventsFrom(`{"stream":"stderr","data":"`+b64("x")+`"}`), 1<<20))
	last := evs[len(evs)-1]
	if last.Error == "" {
		t.Fatalf("a stream cut without exit must end in an error, got %+v", last)
	}
	evs = collect(readExecEvents(eventsFrom(`no es json`), 1<<20))
	if len(evs) != 1 || evs[0].Error == "" {
		t.Fatalf("garbage from the guest: %+v", evs)
	}
}

func TestAggregateExec(t *testing.T) {
	res, err := aggregateExec(readExecEvents(eventsFrom(
		`{"stream":"stdout","data":"`+b64("o")+`"}`,
		`{"stream":"stderr","data":"`+b64("e")+`"}`,
		`{"exit":2,"timed_out":true}`,
	), 1<<20))
	if err != nil || res.ExitCode != 2 || string(res.Stdout) != "o" || string(res.Stderr) != "e" || !res.TimedOut {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := aggregateExec(readExecEvents(eventsFrom(`{"error":"boom"}`), 1)); err == nil || err.Error() != "boom" {
		t.Fatalf("error event: %v", err)
	}
}

func TestExecStatus(t *testing.T) {
	for err, want := range map[error]int{
		machine.ErrNoMachine:                              404,
		fmt.Errorf("x: %w", machine.ErrExecNotAllowed):    403,
		fmt.Errorf("x: %w", machine.ErrNotRunning):        409,
		fmt.Errorf("x: %w", machine.ErrExecNotInSnapshot): 409,
		errors.New("otra cosa"):                           502,
	} {
		if got := execStatus(err); got != want {
			t.Errorf("%v: %d, want %d", err, got, want)
		}
	}
}

func TestRutasDeExecYSandboxSinMaquina(t *testing.T) {
	_, h := testServer(t)
	do := func(method, path, body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rr
	}
	cases := []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/machines/nada/exec", `{"cmd":["true"]}`, 404},
		{"POST", "/machines/nada/exec", `{}`, 400},
		{"POST", "/machines/nada/exec", `{"cmd":["true"],"timeout_seconds":99999}`, 400},
		{"GET", "/machines/nada/files?path=/etc/hosts", "", 404},
		{"GET", "/machines/nada/files", "", 400},
		{"POST", "/sandboxes", `{}`, 400},
		{"POST", "/sandboxes", `{"image":"a","from":"b"}`, 400},
		{"POST", "/sandboxes", `{"image":"a","ttl_seconds":999999}`, 400},
		{"POST", "/sandboxes", `{"image":"no-existe"}`, 400},
		{"POST", "/sandboxes", `{"image":"a","on_ttl":"apagar"}`, 400},
		{"GET", "/sandboxes/nada", "", 404},
		{"POST", "/sandboxes/nada/renew", `{}`, 404},
		{"DELETE", "/sandboxes/nada", "", 404},
	}
	for _, c := range cases {
		if rr := do(c.method, c.path, c.body); rr.Code != c.want {
			t.Errorf("%s %s %s: %d (%s), want %d", c.method, c.path, c.body, rr.Code, strings.TrimSpace(rr.Body.String()), c.want)
		}
	}
	rr := do("GET", "/sandboxes", "")
	var list []api.Machine
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &list) != nil || len(list) != 0 {
		t.Fatalf("list: %d %s", rr.Code, rr.Body.String())
	}
}

func b64(s string) string {
	b, _ := json.Marshal([]byte(s))
	return strings.Trim(string(b), `"`)
}

// Daemon e invitado de verdad, sin microVM: el agente en httptest y el mismo
// camino que usa handleExec.
func TestExecContraElAgenteDelInvitado(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/exec/stream", guest.StreamExecHandler(nil))
	g := httptest.NewServer(mux)
	defer g.Close()

	body, code, err := openGuestExec(context.Background(), g.URL, api.ExecRequest{
		Cmd: []string{"sh", "-c", "printf hola; printf adios >&2; exit 4"},
	})
	if err != nil {
		t.Fatalf("%d %v", code, err)
	}
	defer body.Close()
	res, err := aggregateExec(readExecEvents(body, 1<<20))
	if err != nil || res.ExitCode != 4 || string(res.Stdout) != "hola" || string(res.Stderr) != "adios" {
		t.Fatalf("%+v %v", res, err)
	}

	// Un agente sin la ruta (imagen anterior a v0.7) da 501, no un 404 críptico.
	viejo := httptest.NewServer(http.NewServeMux())
	defer viejo.Close()
	if _, code, err := openGuestExec(context.Background(), viejo.URL, api.ExecRequest{Cmd: []string{"true"}}); code != http.StatusNotImplemented || err == nil {
		t.Fatalf("old agent: %d %v", code, err)
	}
}

// El proxy solo llega al puerto del agente, salvo que la máquina declare otros.
func TestProxySoloAPuertosDeclarados(t *testing.T) {
	mc := &api.Machine{Name: "m", Labels: map[string]string{api.LabelPorts: "9000, 9001"}}
	for port, want := range map[int]bool{api.GuestPort: true, 9000: true, 9001: true, 22: false, 9002: false} {
		if got := puertoPermitido(mc, port); got != want {
			t.Errorf("puerto %d: %v, quería %v", port, got, want)
		}
	}
	if puertoPermitido(&api.Machine{Name: "sin"}, 22) {
		t.Error("sin etiqueta solo vale el puerto del agente")
	}
}

// POST /machines/{ref}/renew renueva el TTL de cualquier máquina menos de un
// sandbox, que tiene su ruta con su tope. Las máquinas se siembran en el
// state.json antes de arrancar el Manager: congeladas, que es donde un thaw no
// renueva y quien las gestiona tiene que hacerlo a mano.
func TestRenewDeMaquina(t *testing.T) {
	root := t.TempDir()
	hace1h := time.Now().Add(-time.Hour)
	sembradas := []*api.Machine{
		{ID: "a1a1a1a1a1a1a1a1", Name: "svc", State: api.StateWarm,
			Labels: map[string]string{api.LabelService: "svc"}, TTLSeconds: 120, TTLAt: &hace1h},
		{ID: "b2b2b2b2b2b2b2b2", Name: "caja", State: api.StateWarm, OnTTL: api.OnTTLRemove,
			Labels: map[string]string{api.LabelKind: api.KindSandbox}, TTLSeconds: 120, TTLAt: &hace1h},
	}
	b, _ := json.Marshal(sembradas)
	if err := os.WriteFile(filepath.Join(root, "state.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	bus := events.New()
	mgr, err := machine.NewManager(root, "", "", bus)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	h := (&Server{mgr: mgr, root: root, bus: bus}).routes()

	rr := call(t, h, "POST", "/machines/svc/renew", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("renew sin cuerpo: %d %s", rr.Code, rr.Body.String())
	}
	var out api.Machine
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.TTLSeconds != 120 || out.TTLAt == nil || time.Since(*out.TTLAt) > time.Minute {
		t.Fatalf("renew = ttl %d desde %v; quería el mismo plazo con el reloj a cero", out.TTLSeconds, out.TTLAt)
	}
	if rr := call(t, h, "POST", "/machines/svc/renew", `{"ttl_seconds":300}`); rr.Code != http.StatusOK ||
		!strings.Contains(rr.Body.String(), `"ttl_seconds":300`) {
		t.Fatalf("renew con plazo: %d %s", rr.Code, rr.Body.String())
	}

	cases := []struct {
		path, body string
		want       int
	}{
		{"/machines/nada/renew", "", 404},
		{"/machines/svc/renew", `{"ttl_seconds":-1}`, 400},
		// Un sandbox no se renueva por aquí: se saltaría SandboxMaxTTL.
		{"/machines/caja/renew", `{"ttl_seconds":999999}`, 409},
	}
	for _, c := range cases {
		if rr := call(t, h, "POST", c.path, c.body); rr.Code != c.want {
			t.Errorf("POST %s %s: %d (%s), want %d", c.path, c.body, rr.Code, strings.TrimSpace(rr.Body.String()), c.want)
		}
	}
	if mc, _ := mgr.Get("caja"); mc.TTLSeconds != 120 || !mc.TTLAt.Equal(hace1h) {
		t.Errorf("el sandbox cambió: ttl %d desde %v", mc.TTLSeconds, mc.TTLAt)
	}
}

// Un comando que no escribe nada durante más de guestProgressTimeout (p. ej.
// `sleep 120` con el tope real de 60 s) sigue llegando a su exit: el plazo del
// flujo de /exec/stream sale del timeout del comando, no de
// guestProgressTimeout.
func TestExecSilencioLargoNoSeCorta(t *testing.T) {
	viejo := guestProgressTimeout
	guestProgressTimeout = 100 * time.Millisecond
	t.Cleanup(func() { guestProgressTimeout = viejo })

	g := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(4 * 100 * time.Millisecond) // el comando corre en silencio
		fmt.Fprintln(w, `{"exit":0,"duration_ms":400}`)
	}))
	defer g.Close()

	body, code, err := openGuestExec(context.Background(), g.URL, api.ExecRequest{Cmd: []string{"sleep", "1"}})
	if err != nil {
		t.Fatalf("%d %v", code, err)
	}
	defer body.Close()
	var last api.ExecEvent
	for ev := range readExecEvents(body, 1<<20) {
		last = ev
	}
	if last.Error != "" {
		t.Fatalf("comando silencioso pero vivo fue cortado: %q", last.Error)
	}
	if last.Exit == nil || *last.Exit != 0 {
		t.Fatalf("esperaba exit 0, got %+v", last)
	}
}

// Pero un invitado que calla más allá del timeout del comando más
// execBodyGrace sí se corta (D-01 sigue en pie para /exec/stream).
func TestExecSilencioTrasElTimeoutSeCorta(t *testing.T) {
	viejo := execBodyGrace
	execBodyGrace = 50 * time.Millisecond
	t.Cleanup(func() { execBodyGrace = viejo })

	listo := make(chan struct{})
	g := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select { // un agente colgado: nunca manda el evento final
		case <-r.Context().Done():
		case <-listo:
		}
	}))
	defer g.Close()
	defer close(listo)

	req := api.ExecRequest{Cmd: []string{"sleep", "60"}, TimeoutSeconds: 1}
	if got, want := execBodyTimeout(req), time.Second+execBodyGrace; got != want {
		t.Fatalf("execBodyTimeout = %s, quería %s", got, want)
	}
	body, code, err := openGuestExec(context.Background(), g.URL, req)
	if err != nil {
		t.Fatalf("%d %v", code, err)
	}
	defer body.Close()
	inicio := time.Now()
	var last api.ExecEvent
	for ev := range readExecEvents(body, 1<<20) {
		last = ev
	}
	if d := time.Since(inicio); d > 10*time.Second {
		t.Fatalf("el flujo tardó %s en cortarse; quería ~%s", d, execBodyTimeout(req))
	}
	if !strings.Contains(last.Error, "stopped answering") {
		t.Fatalf("esperaba un corte por inactividad, got %+v", last)
	}
}

// Sin timeout explícito, el plazo es ExecDefaultTimeout más el margen, nunca
// guestProgressTimeout; una petición inválida (que handleExec ya rechaza)
// cae en el tope.
func TestExecBodyTimeout(t *testing.T) {
	if got, want := execBodyTimeout(api.ExecRequest{Cmd: []string{"true"}}), api.ExecDefaultTimeout+execBodyGrace; got != want {
		t.Fatalf("por defecto: %s, quería %s", got, want)
	}
	if got, want := execBodyTimeout(api.ExecRequest{}), api.ExecMaxTimeout+execBodyGrace; got != want {
		t.Fatalf("inválida: %s, quería %s", got, want)
	}
	if got := execBodyTimeout(api.ExecRequest{Cmd: []string{"true"}}); got <= guestProgressTimeout {
		t.Fatalf("el plazo de exec (%s) no debe ser menor que guestProgressTimeout (%s)", got, guestProgressTimeout)
	}
}

// agenteQueContesta es un agente que contesta a ruta con ese estado y ese
// texto plano, como pkg/guest cuando tiene todas sus plazas ocupadas.
func agenteQueContesta(t *testing.T, ruta string, status int, msg string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(ruta, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, msg, status)
	})
	g := httptest.NewServer(mux)
	t.Cleanup(g.Close)
	return g
}

// El agente lleno (64 exec a la vez) no es un agente muerto: 429 guest_busy
// con Retry-After, no 502 bad_gateway. Antes cualquier estado distinto de 400
// salía como 502 y quien llamaba no podía saber que bastaba con reintentar.
func TestExecConElInvitadoLlenoEs429(t *testing.T) {
	g := agenteQueContesta(t, "/exec/stream", http.StatusTooManyRequests, "too many commands running in this microVM (limit 64)")
	_, code, err := openGuestExec(context.Background(), g.URL, api.ExecRequest{Cmd: []string{"true"}})
	if code != http.StatusTooManyRequests || !errors.Is(err, errInvitadoOcupado) {
		t.Fatalf("full agent: %d %v", code, err)
	}
	rr := httptest.NewRecorder()
	fail(rr, code, err)
	comprobarOcupado(t, rr, "too many commands running in this microVM (limit 64)")

	// Un 500 del agente sigue siendo 502: no todo lo que no es 400 es 429.
	roto := agenteQueContesta(t, "/exec/stream", http.StatusInternalServerError, "boom")
	if _, code, err := openGuestExec(context.Background(), roto.URL, api.ExecRequest{Cmd: []string{"true"}}); code != http.StatusBadGateway || errors.Is(err, errInvitadoOcupado) {
		t.Fatalf("broken agent: %d %v", code, err)
	}
}

func TestShellConElInvitadoLlenoEs429(t *testing.T) {
	g := agenteQueContesta(t, "/exec/pty", http.StatusTooManyRequests, "too many shells open in this microVM (limit 8)")
	_, err := openGuestShell(context.Background(), g.URL, api.ShellRequest{})
	if !errors.Is(err, errInvitadoOcupado) || errors.Is(err, api.ErrShellUnsupported) {
		t.Fatalf("full agent: %v", err)
	}
	rr := httptest.NewRecorder()
	fail(rr, http.StatusTooManyRequests, err)
	comprobarOcupado(t, rr, "too many shells open in this microVM (limit 8)")
}

func comprobarOcupado(t *testing.T, rr *httptest.ResponseRecorder, texto string) {
	t.Helper()
	var e api.Error
	if rr.Code != http.StatusTooManyRequests || json.Unmarshal(rr.Body.Bytes(), &e) != nil || e.Code != api.CodeGuestBusy {
		t.Fatalf("%d %s, want 429 guest_busy", rr.Code, rr.Body.String())
	}
	if !strings.Contains(e.Message, texto) {
		t.Errorf("message %q lost the agent's text %q", e.Message, texto)
	}
	if rr.Header().Get("Retry-After") != guestBusyRetryAfter {
		t.Errorf("Retry-After %q", rr.Header().Get("Retry-After"))
	}
	// Del lado del cliente, IsGuestBusy lo reconoce y no lo confunde con la cuota.
	se := &api.StatusError{Code: rr.Code, Message: e.Message, ErrorCode: e.Code}
	if !api.IsGuestBusy(se) || api.IsTenantQuota(se) {
		t.Errorf("IsGuestBusy %v IsTenantQuota %v", api.IsGuestBusy(se), api.IsTenantQuota(se))
	}
}

// Un 429 que no viene del agente (la cuota del inquilino) no lleva
// Retry-After ni guest_busy.
func TestFailCuotaNoEsInvitadoLleno(t *testing.T) {
	rr := httptest.NewRecorder()
	fail(rr, http.StatusTooManyRequests, &api.StatusError{Code: api.StatusTenantQuota, Message: "tenant a: " + api.TenantQuotaMark})
	var e api.Error
	_ = json.Unmarshal(rr.Body.Bytes(), &e)
	if e.Code != api.CodeTenantQuota || rr.Header().Get("Retry-After") != "" {
		t.Fatalf("%s %q", rr.Body.String(), rr.Header().Get("Retry-After"))
	}
}

// Un exec que se corta porque la máquina dejó de correr a medias (un freeze de
// daemon.idle_freeze, un stop, un rm) no debe llegar como un EOF pelado ni como
// el corte genérico: se dice qué le pasó a la máquina. Con la máquina viva, o
// con otro error, el mensaje original se queda.
func TestExecInterrumpidoDiceQuePaso(t *testing.T) {
	root := t.TempDir()
	sembradas := []*api.Machine{
		{ID: "a1a1a1a1a1a1a1a1", Name: "helada", State: api.StateWarm},
		{ID: "b2b2b2b2b2b2b2b2", Name: "parada", State: api.StateStopped},
		{ID: "c3c3c3c3c3c3c3c3", Name: "rota", State: api.StateFailed},
	}
	b, _ := json.Marshal(sembradas)
	if err := os.WriteFile(filepath.Join(root, "state.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	bus := events.New()
	mgr, err := machine.NewManager(root, "", "", bus)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	s := &Server{mgr: mgr, root: root, bus: bus}

	corte := api.ExecEvent{Error: msgCorte + ": EOF"}
	for id, want := range map[string]string{
		"a1a1a1a1a1a1a1a1": "frozen while the command ran",
		"b2b2b2b2b2b2b2b2": "stopped while the command ran",
		"c3c3c3c3c3c3c3c3": "failed (its VMM died) while the command ran",
		"d4d4d4d4d4d4d4d4": "removed while the command ran",
	} {
		if got := s.explicarCorte(id, corte).Error; !strings.Contains(got, want) {
			t.Errorf("%s: corte = %q; quería que dijera %q", id, got, want)
		}
		if err := s.execInterrumpido(id); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: execInterrumpido = %v; quería %q", id, err, want)
		}
	}
	// Un error del propio comando (no el corte) no se toca aunque la máquina
	// ya no corra.
	otro := api.ExecEvent{Error: "exec: \"nada\": executable file not found in $PATH"}
	if got := s.explicarCorte("a1a1a1a1a1a1a1a1", otro); got.Error != otro.Error {
		t.Errorf("error del comando cambiado: %q", got.Error)
	}
}

// El agente real no manda las cabeceras de /exec/stream hasta la primera
// salida del comando: uno callado más largo que plazoCabeceras (5 min de
// verdad) acababa en "timeout awaiting response headers". openGuestExec espera
// las cabeceras lo que el timeout del comando más execBodyGrace; el resto de
// peticiones al invitado siguen con plazoCabeceras.
func TestExecCalladoNoVenceLasCabeceras(t *testing.T) {
	viejo := plazoCabeceras
	plazoCabeceras = 200 * time.Millisecond
	t.Cleanup(func() { plazoCabeceras = viejo })

	mux := http.NewServeMux()
	mux.HandleFunc("/exec/stream", guest.StreamExecHandler(nil))
	g := httptest.NewServer(mux)
	defer g.Close()
	req := api.ExecRequest{Cmd: []string{"sleep", "0.8"}, TimeoutSeconds: 5}

	// Con el plazo de siempre, el agente real lo agota: así era el fallo.
	b, _ := json.Marshal(req)
	resp, err := guestClient.Post(g.URL+"/exec/stream", "application/json", strings.NewReader(string(b)))
	if err == nil {
		resp.Body.Close()
		t.Fatal("el agente mandó las cabeceras antes de la salida: la prueba ya no reproduce el fallo")
	}
	if !errors.Is(err, errPlazoCabeceras) {
		t.Fatalf("POST sin plazo propio = %v; quería errPlazoCabeceras", err)
	}

	body, code, err := openGuestExec(context.Background(), g.URL, req)
	if err != nil {
		t.Fatalf("exec callado: %d %v", code, err)
	}
	defer body.Close()
	res, err := aggregateExec(readExecEvents(body, 1<<20))
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("exec callado = %+v, %v; quería exit 0", res, err)
	}
}

// Si el sandbox no llega a tener agente y además no se puede borrar, el fallo
// queda en el log y el cliente recibe el ID para borrarlo él: antes se
// ignoraba y quedaba una máquina huérfana que nadie sabía que existía.
func TestAbandonarSandboxQueNoSeBorra(t *testing.T) {
	s, _ := servidorBlobs(t)
	logd := conLog(t)
	// No está en el manager: Remove falla.
	mc := &api.Machine{ID: "dddd00000000dead", Name: "sb"}
	err := s.abandonarSandbox(mc, errors.New("dial timeout"))
	if err == nil || !strings.Contains(err.Error(), mc.ID) || !strings.Contains(err.Error(), "dial timeout") {
		t.Fatalf("el cliente no recibe el ID ni la causa: %v", err)
	}
	if !strings.Contains(logd.String(), mc.ID) {
		t.Fatalf("el fallo al borrar no quedó en el log: %q", logd)
	}
}
