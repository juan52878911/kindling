package gateway

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
)

// Un fallo suelto del daemon al releer los enlaces no hace desaparecer un
// servicio enlazado, que no depende de él.
func TestEnlacesSobrevivenAUnFalloDelDaemon(t *testing.T) {
	var fallar atomic.Bool
	gw := New(api.NewClient(daemonConEnlace(t, "http://127.0.0.1:1/mcp", &fallar)), 5*time.Minute, false, 0, "")
	if gw.linkFor(context.Background(), "ext") == nil {
		t.Fatal("el enlace no está")
	}
	fallar.Store(true)
	gw.linkMu.Lock()
	gw.linkAt = time.Now().Add(-time.Minute)
	gw.linkMu.Unlock()
	if gw.linkFor(context.Background(), "ext") == nil {
		t.Fatal("con el daemon caído, el servicio enlazado desapareció")
	}
	gw.linkMu.Lock()
	gw.linkAt = time.Now().Add(-maxEnlacesViejos - time.Second)
	gw.linkMu.Unlock()
	if gw.linkFor(context.Background(), "ext") != nil {
		t.Fatal("la lista vieja se sigue usando pasado el tope")
	}
}

// Las conexiones al servidor enlazado se reutilizan con varios clientes a la
// vez: la segunda ronda no abre ninguna.
func TestEnlaceReutilizaConexiones(t *testing.T) {
	const clientes = 8
	var nuevas atomic.Int64
	var juntos sync.WaitGroup
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Las ocho coinciden dentro, así que cada una necesita su conexión.
		juntos.Done()
		juntos.Wait()
		w.WriteHeader(http.StatusOK)
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			nuevas.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	h := New(api.NewClient(daemonConEnlace(t, srv.URL+"/mcp", nil)), 5*time.Minute, false, 0, "").Handler("")
	ronda := func() {
		juntos.Add(clientes)
		var wg sync.WaitGroup
		for range clientes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if rec := pedir(t, h, "POST", "/mcp/ext", "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); rec.Code != http.StatusOK {
					t.Errorf("%d %s", rec.Code, rec.Body)
				}
			}()
		}
		wg.Wait()
	}
	ronda()
	antes := nuevas.Load()
	time.Sleep(50 * time.Millisecond) // que el transporte guarde las conexiones
	ronda()
	if n := nuevas.Load() - antes; n != 0 {
		t.Fatalf("la segunda ronda abrió %d conexiones", n)
	}
}
