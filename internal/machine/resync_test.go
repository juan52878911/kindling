package machine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
)

// managerConInvitado registra una máquina cuyo agente es h, alcanzable por un
// reenvío como en macOS (en Linux sería la IP; Addr resuelve igual).
func managerConInvitado(t *testing.T, h http.Handler) (*Manager, string) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	m := &Manager{byID: map[string]*api.Machine{}}
	id := "abcdef0123456789"
	m.byID[id] = &api.Machine{ID: id, Name: "r", Image: "img",
		Forwards: map[string]string{"8080": strings.TrimPrefix(srv.URL, "http://")}}
	return m, id
}

// capturarLog redirige el log del paquete mientras dura la prueba.
func capturarLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	antes := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(antes) })
	return &buf
}

func TestResyncGuestMandaHoraYEntropiaNuevas(t *testing.T) {
	var mu sync.Mutex
	var vistos []api.GuestResync
	m, id := managerConInvitado(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != api.GuestResyncPath {
			http.NotFound(w, r)
			return
		}
		var req api.GuestResync
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		vistos = append(vistos, req)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"skew_ms":300000}`))
	}))

	antes := time.Now()
	for i := 0; i < 2; i++ {
		if r := m.resyncGuest(context.Background(), id, "", api.ResyncThaw); !r.ok {
			t.Fatal("resync no se aplicó contra un agente que lo sabe hacer")
		}
	}
	if len(vistos) != 2 {
		t.Fatalf("%d peticiones", len(vistos))
	}
	for _, v := range vistos {
		if len(v.Entropy) != api.GuestResyncEntropy {
			t.Fatalf("entropía de %d bytes", len(v.Entropy))
		}
		if d := time.Unix(0, v.UnixNano).Sub(antes); d < 0 || d > 5*time.Second {
			t.Fatalf("hora enviada desfasada %s", d)
		}
	}
	// Lo que importa: cada restauración recibe entropía DISTINTA.
	if bytes.Equal(vistos[0].Entropy, vistos[1].Entropy) {
		t.Fatal("dos resync mandaron la misma entropía")
	}
}

// Un agente anterior a /resync contesta 404 (kling-guest) o 400 (el puente
// MCP viejo, que atiende "/" entero). La restauración sigue y se avisa UNA vez
// por imagen, no en cada thaw.
func TestResyncGuestAgenteViejoNoFalla(t *testing.T) {
	for code, cuerpo := range map[int]string{
		http.StatusNotFound:   "404 page not found",
		http.StatusBadRequest: "missing header Mcp-Session-Id (send initialize first)", // el del puente viejo
	} {
		m, id := managerConInvitado(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, cuerpo, code)
		}))
		buf := capturarLog(t)
		for i := 0; i < 3; i++ {
			r := m.resyncGuest(context.Background(), id, "", api.ResyncThaw)
			took, ok := r.took, r.ok
			if ok {
				t.Fatalf("%d: se dio por aplicado", code)
			}
			if took > time.Second {
				t.Fatalf("%d: un agente que contesta no debería costar %s", code, took)
			}
		}
		if n := strings.Count(buf.String(), "predates"); n != 1 {
			t.Fatalf("%d: %d avisos de agente viejo, quería 1:\n%s", code, n, buf)
		}
	}
}

// Sin nadie escuchando (una máquina sin agente) se insiste un instante y se
// sigue: no puede costar el plazo entero en cada restauración.
func TestResyncGuestSinAgente(t *testing.T) {
	addr := dirSinNadie
	m := &Manager{byID: map[string]*api.Machine{
		"x": {ID: "x", Name: "x", Image: "sin-agente", Forwards: map[string]string{"8080": addr}},
		"y": {ID: "y", Name: "y"}, // sin IP ni reenvíos: ni se intenta
	}}
	buf := capturarLog(t)
	clave := claveSnapshot(&api.Snapshot{Name: "dorado", CreatedAt: time.Now()})
	r := m.resyncGuest(context.Background(), "x", clave, api.ResyncThaw)
	took, ok := r.took, r.ok
	if ok || took > resyncReintento+time.Second {
		t.Fatalf("ok=%v took=%s", ok, took)
	}
	// Otra instancia del MISMO snapshot: ni se intenta —nadie escuchaba, y su
	// memoria no cambia— ni se repite el aviso.
	m.byID["z"] = &api.Machine{ID: "z", Name: "z", Image: "sin-agente", Forwards: map[string]string{"8080": addr}}
	if r := m.resyncGuest(context.Background(), "z", clave, api.ResyncThaw); r.ok || r.took != 0 {
		t.Fatalf("snapshot sin agente recordado: ok=%v took=%s", ok, took)
	}
	// Sin clave (un thaw) no se recuerda nada: se intenta.
	if r := m.resyncGuest(context.Background(), "z", "", api.ResyncThaw); r.took == 0 {
		t.Fatal("sin clave no debería saltarse el intento")
	}
	if n := strings.Count(buf.String(), "no guest agent"); n != 1 {
		t.Fatalf("%d avisos para una imagen, quería 1:\n%s", n, buf)
	}
	if r := m.resyncGuest(context.Background(), "y", "", api.ResyncThaw); r.ok || r.took != 0 {
		t.Fatalf("máquina inalcanzable: ok=%v took=%s", ok, took)
	}
}

// Solo "nadie escucha" se recuerda. Un agente que contesta con error lo sigue
// intentando en cada restauración: saltárselo sería dejar el CSPRNG compartido.
func TestResyncGuestFalloDelAgenteNoSeRecuerda(t *testing.T) {
	var n int
	var mu sync.Mutex
	m, id := managerConInvitado(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		mu.Unlock()
		http.Error(w, "RNDADDENTROPY: operation not permitted", http.StatusInternalServerError)
	}))
	capturarLog(t)
	for i := 0; i < 3; i++ {
		if r := m.resyncGuest(context.Background(), id, "", api.ResyncThaw); r.ok {
			t.Fatal("un 500 no es un resync aplicado")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if n != 3 {
		t.Fatalf("el agente recibió %d intentos, quería 3", n)
	}
}

// Freeze apunta si el agente escuchaba: sondea el puerto con el invitado en
// marcha, donde un "nadie" es un RST inmediato y no un plazo tras restaurar.
func TestAgenteEscucha(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	libre := dirSinNadie
	m := &Manager{byID: map[string]*api.Machine{
		"si": {ID: "si", Forwards: map[string]string{"8080": ln.Addr().String()}},
		"no": {ID: "no", Forwards: map[string]string{"8080": libre}},
		"??": {ID: "??"}, // sin dirección: ante la duda, sí
	}, socket: map[string]string{}}
	ctx := context.Background()
	if !m.agenteEscucha(ctx, "si") || m.agenteEscucha(ctx, "no") || !m.agenteEscucha(ctx, "??") {
		t.Fatalf("si=%v no=%v ??=%v", m.agenteEscucha(ctx, "si"), m.agenteEscucha(ctx, "no"), m.agenteEscucha(ctx, "??"))
	}
}

// Una copia de un dorado (run -from, fork) cuyo agente falla el /resync no se
// entrega: un solo intento y error (errCopiaMuerta; runFrom restaura otra
// copia). Antes se daba por running con el reloj y el CSPRNG del dorado.
func TestResyncCopiaNoEntregaSinResync(t *testing.T) {
	var mu sync.Mutex
	n, fallos := 0, 1
	m, id := managerConInvitado(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		falla := n <= fallos
		mu.Unlock()
		if falla {
			http.Error(w, "busy", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"skew_ms":0}`))
	}))
	capturarLog(t)
	snap := &api.Snapshot{Name: "dorado", CreatedAt: time.Now()}
	if _, err := m.resyncCopia(context.Background(), id, snap, 0, nil); !errors.Is(err, errCopiaMuerta) {
		t.Fatalf("resyncCopia entregó una copia cuyo agente no resincronizó: %v", err)
	}
	mu.Lock()
	if n != 1 {
		t.Fatalf("el agente recibió %d intentos, quería 1 (sin segundo POST a la misma copia)", n)
	}
	n, fallos = 0, 0
	mu.Unlock()
	if r, err := m.resyncCopia(context.Background(), id, snap, 0, nil); err != nil || !r.ok {
		t.Fatalf("con el reintento bien: ok=%v err=%v", r.ok, err)
	}
}

// Una copia cuyo agente no contesta no retiene la creación 12 s: el primer
// intento tiene plazo corto y no hay segundo POST a la misma copia.
func TestResyncCopiaMudaNoEspera12s(t *testing.T) {
	var pedidos atomic.Int32
	liberar := make(chan struct{})
	m, id := managerConInvitado(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pedidos.Add(1)
		select {
		case <-liberar:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(liberar) })
	capturarLog(t)
	snap := &api.Snapshot{Name: "dorado", CreatedAt: time.Now(), ConAgente: true}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ini := time.Now()
	_, err := m.resyncCopia(ctx, id, snap, 0, nil)
	if err == nil {
		t.Fatal("una copia muda se dio por buena")
	}
	if d := time.Since(ini); d > 2500*time.Millisecond {
		t.Errorf("tardó %v, quería < 2,5 s (plazo corto, un solo intento)", d)
	}
	if n := pedidos.Load(); n != 1 {
		t.Errorf("%d POST a la misma copia, quería 1", n)
	}
}

// Una imagen sin agente no es un fallo: la copia se entrega.
func TestResyncCopiaSinAgenteSeEntrega(t *testing.T) {
	m := &Manager{byID: map[string]*api.Machine{
		"x": {ID: "x", Name: "x", Image: "sin-agente", Forwards: map[string]string{"8080": dirSinNadie}},
	}}
	capturarLog(t)
	if _, err := m.resyncCopia(context.Background(), "x", &api.Snapshot{Name: "d", CreatedAt: time.Now()}, 0, nil); err != nil {
		t.Fatalf("sin agente: %v", err)
	}
}

// Las claves de snapshot de resyncSinAgente caducadas se retiran al apuntar
// otra: antes el mapa crecía con cada dorado (y cada fork) sin agente. Las de
// thaw no se tocan.
func TestRecordarSinAgenteRetiraLasCaducadas(t *testing.T) {
	m := &Manager{}
	vieja := claveSnapshot(&api.Snapshot{Name: "viejo", CreatedAt: time.Now()})
	m.recordarSinAgente(vieja, time.Now().Add(-2*resyncSinAgenteTTL))
	m.resyncSinAgente.Store(claveThaw("abc"), time.Time{})
	m.recordarSinAgente(claveSnapshot(&api.Snapshot{Name: "nuevo", CreatedAt: time.Now()}), time.Now())
	if _, ok := m.resyncSinAgente.Load(vieja); ok {
		t.Fatal("la clave caducada sigue en resyncSinAgente")
	}
	if _, ok := m.resyncSinAgente.Load(claveThaw("abc")); !ok {
		t.Fatal("se retiró la marca de un thaw")
	}
	n := 0
	m.resyncSinAgente.Range(func(any, any) bool { n++; return true })
	if n != 2 {
		t.Fatalf("%d claves; quería 2 (la nueva y la del thaw)", n)
	}
}

// Un dorado guardado con el agente: si la red del invitado tarda en volver
// (ARP bajo carga, "no route to host"), se insiste hasta resyncPlazoConAgente
// en vez de descartar la copia a los 250 ms. Sin la marca, se sigue rápido.
func TestResyncConAgenteEsperaALaRed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	m := &Manager{byID: map[string]*api.Machine{
		"x": {ID: "x", Name: "x", Image: "img", Forwards: map[string]string{"8080": addr}},
	}}
	capturarLog(t)
	if r := m.resyncGuestCon(context.Background(), "x", "", api.ResyncInstance, false); r.ok || r.took > time.Second {
		t.Fatalf("sin ConAgente: ok=%v took=%s, quería un fallo rápido", r.ok, r.took)
	}
	go func() {
		time.Sleep(800 * time.Millisecond)
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"skew_ms":0}`))
		})}
		t.Cleanup(func() { _ = srv.Close() })
		_ = srv.Serve(l)
	}()
	if r := m.resyncGuestCon(context.Background(), "x", "", api.ResyncInstance, true); !r.ok {
		t.Fatalf("con ConAgente y el agente a los 800 ms: ok=%v took=%s fallo=%v", r.ok, r.took, r.fallo)
	}
}

// La traza no altera el resultado: mismo cuerpo, mismo éxito, y no hace nada
// sin la variable.
func TestResyncOnceConTraza(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	for _, v := range []string{"", "1"} {
		t.Setenv("KLING_RESYNC_TRACE", v)
		if _, err := resyncOnce(context.Background(), srv.URL, "restore", nil); err != nil {
			t.Fatalf("traza=%q: %v", v, err)
		}
	}
	if trazaResyncNueva("x") == nil {
		t.Fatal("con KLING_RESYNC_TRACE=1 debe haber traza")
	}
	t.Setenv("KLING_RESYNC_TRACE", "")
	if trazaResyncNueva("x") != nil {
		t.Fatal("sin la variable no debe haber traza")
	}
}

// El agente manda en su respuesta cuánto tardó su camino crítico y la
// comprobación del origen: el daemon los resta del total (despertar del
// invitado) y los anota; con la traza, una línea "resync split".
func TestResyncOnceReparteElTiempo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(5 * time.Millisecond)
		_, _ = w.Write([]byte(`{"critical_us":1200,"origin_us":300}`))
	}))
	defer srv.Close()
	t.Setenv("KLING_RESYNC_TRACE", "1")
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	n0, g0, w0 := tel.resyncN.Load(), tel.resyncGuestUS.Load(), tel.resyncWakeUS.Load()
	res, err := resyncOnce(context.Background(), srv.URL, "restore", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.CriticalUS != 1200 || res.OriginUS != 300 {
		t.Fatalf("campos = %d/%d", res.CriticalUS, res.OriginUS)
	}
	if tel.resyncN.Load()-n0 != 1 || tel.resyncGuestUS.Load()-g0 != 1200 {
		t.Fatalf("guest: n=%d us=%d", tel.resyncN.Load()-n0, tel.resyncGuestUS.Load()-g0)
	}
	if w := tel.resyncWakeUS.Load() - w0; w < 3000 {
		t.Fatalf("wake = %d µs, quería ≥ 3000 (5 ms de servidor − 1,2 ms)", w)
	}
	linea := buf.String()
	for _, quiero := range []string{"resync split: connect=", "first_byte=", "guest_critical=1.2ms", "guest_origin=300µs"} {
		if !strings.Contains(linea, quiero) {
			t.Fatalf("falta %q en el log:\n%s", quiero, linea)
		}
	}
}

// Un agente anterior (sin los campos) no rompe nada ni ensucia las métricas.
func TestResyncOnceAgenteAnteriorSinCampos(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"skew_ms":3}`))
	}))
	defer srv.Close()
	n0 := tel.resyncN.Load()
	res, err := resyncOnce(context.Background(), srv.URL, "restore", nil)
	if err != nil || res.SkewMS != 3 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if tel.resyncN.Load() != n0 {
		t.Fatal("sin critical_us no debe contarse")
	}
}
