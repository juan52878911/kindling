package machine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juan52878911/kindling/internal/events"
	"github.com/juan52878911/kindling/internal/fc"
	"github.com/juan52878911/kindling/pkg/api"
)

// agenteFalso es el /drop-caches de un agente: responde con h y cuenta las
// llamadas.
func agenteSoltarFalso(t *testing.T, h http.HandlerFunc) (*api.Machine, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.GuestDropCachesPath || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		n.Add(1)
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	mc := &api.Machine{ID: "0123456789abcdef", MemMiB: 256,
		Forwards: map[string]string{strconv.Itoa(api.GuestPort): srv.Listener.Addr().String()}}
	return mc, &n
}

func responderSoltado(antes, despues int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(api.GuestDropCaches{CachedBeforeMiB: antes, CachedAfterMiB: despues})
	}
}

// Freeze suelta la caché del invitado una vez y antes de pausar: un invitado
// pausado no atiende HTTP.
func TestFreezeSueltaLaCacheAntesDePausar(t *testing.T) {
	if globoSinEstadisticas {
		t.Skip("en esta plataforma no se aprieta antes de volcar")
	}
	t.Setenv("KLING_SQUEEZE_BEFORE_DUMP", "")
	llamadas, trasPausa := congelarConAgente(t)
	if llamadas != 1 {
		t.Fatalf("POST /drop-caches: %d llamadas, esperaba 1", llamadas)
	}
	if trasPausa {
		t.Fatal("la caché se pidió con la máquina ya pausada")
	}
}

// KLING_SQUEEZE_BEFORE_DUMP=0 apaga también esto.
func TestFreezeApagadoNoSueltaLaCache(t *testing.T) {
	t.Setenv("KLING_SQUEEZE_BEFORE_DUMP", "0")
	if llamadas, _ := congelarConAgente(t); llamadas != 0 {
		t.Fatalf("apagado y llamó %d veces al agente", llamadas)
	}
}

// congelarConAgente congela una máquina con un VMM falso y un agente falso, y
// dice cuántas veces se pidió /drop-caches y si alguna fue ya en pausa.
func congelarConAgente(t *testing.T) (int, bool) {
	t.Helper()
	m := newTestManager(t)
	m.bus = events.New()
	id := newID()
	mc := m.addForTest(id)
	if err := os.MkdirAll(m.dir(id), 0o755); err != nil {
		t.Fatal(err)
	}
	falso := nuevoFcFalso(t)
	m.mu.Lock()
	m.socket[id] = falso.Sock
	m.mu.Unlock()
	var pausada atomic.Bool
	falso.enGancho(func(metodo, ruta string) {
		if ruta == "/snapshot/create" {
			_ = os.WriteFile(filepath.Join(m.dir(id), "snap.file"), []byte("snap"), 0o644)
			_ = os.WriteFile(filepath.Join(m.dir(id), "mem.file"), []byte("mem"), 0o644)
		}
		if metodo == http.MethodPatch && ruta == "/vm" {
			pausada.Store(true)
		}
	})
	var trasPausa atomic.Bool
	agente, n := agenteSoltarFalso(t, func(w http.ResponseWriter, r *http.Request) {
		trasPausa.Store(pausada.Load())
		responderSoltado(63, 1)(w, r)
	})
	m.mu.Lock()
	mc.Forwards = agente.Forwards
	m.mu.Unlock()

	if _, err := m.Freeze(context.Background(), id); err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	return int(n.Load()), trasPausa.Load()
}

// El apretón de un dorado (snapshot.go) NO suelta la caché: la comparten las
// copias a través del mem.file.
func TestApretonNoSueltaLaCache(t *testing.T) {
	t.Setenv("KLING_SQUEEZE_BEFORE_DUMP", "")
	mc, n := agenteSoltarFalso(t, responderSoltado(63, 1))
	_, c := nuevoGloboFalso(t, &fc.BalloonStats{FreeMemory: 400 << 20, AvailableMemory: 400 << 20})
	apretarAntesDeVolcar(context.Background(), c, mc)
	if n.Load() != 0 {
		t.Fatalf("el apretón llamó %d veces al agente", n.Load())
	}
}

func TestSoltarCacheInvitado(t *testing.T) {
	mc, _ := agenteSoltarFalso(t, responderSoltado(63, 1))
	if got := soltarCacheInvitado(context.Background(), mc); got != 62 {
		t.Fatalf("soltados %d MiB, esperaba 62", got)
	}
	// Un agente que dice haber crecido no da negativos.
	mc, _ = agenteSoltarFalso(t, responderSoltado(1, 5))
	if got := soltarCacheInvitado(context.Background(), mc); got != 0 {
		t.Fatalf("soltados %d MiB, esperaba 0", got)
	}
}

// Agente anterior a la ruta (404), respuesta que no es JSON, error del
// invitado o máquina sin dirección: 0 y el volcado sigue.
func TestSoltarCacheInvitadoFallaSinRomper(t *testing.T) {
	casos := map[string]http.HandlerFunc{
		"404":    func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) },
		"basura": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) },
		"500":    func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "drop caches: EPERM", 500) },
		"enorme": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"cached_before_mib":` + string(make([]byte, 64<<10))))
		},
	}
	for nombre, h := range casos {
		mc, n := agenteSoltarFalso(t, h)
		if got := soltarCacheInvitado(context.Background(), mc); got != 0 {
			t.Fatalf("%s: soltados %d MiB", nombre, got)
		}
		if nombre != "404" && n.Load() != 1 {
			t.Fatalf("%s: %d llamadas", nombre, n.Load())
		}
	}
	if got := soltarCacheInvitado(context.Background(), &api.Machine{ID: "0123456789abcdef"}); got != 0 {
		t.Fatalf("sin dirección: soltados %d MiB", got)
	}
}

// Un invitado que no contesta no alarga el freeze más que el plazo.
func TestSoltarCacheConAgenteMudo(t *testing.T) {
	viejo := plazoSoltarCache
	plazoSoltarCache = 100 * time.Millisecond
	t.Cleanup(func() { plazoSoltarCache = viejo })
	suelta := make(chan struct{})
	mc, _ := agenteSoltarFalso(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-suelta:
		case <-r.Context().Done():
		}
	})
	defer close(suelta)
	t0 := time.Now()
	if got := soltarCacheInvitado(context.Background(), mc); got != 0 {
		t.Fatalf("soltados %d MiB", got)
	}
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("tardó %v con un agente mudo", d)
	}
}
