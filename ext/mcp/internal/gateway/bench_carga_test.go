package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juan52878911/kindling/ext/mcp/internal/mcp"
	"github.com/juan52878911/kindling/pkg/api"
	"github.com/juan52878911/kindling/pkg/scheduler"
)

// CARGA POR HTTP DE VERDAD, con 1 y con 32 clientes. El daemon y el invitado
// son de mentira y viven en este proceso: los números sirven para comparar dos
// versiones del gateway, no como latencia absoluta.

// conClientes reparte b.N llamadas a f entre c goroutines y da p50 y p95.
func conClientes(b *testing.B, c int, f func(cliente int) error) {
	b.Helper()
	b.ReportAllocs()
	ds := make([][]time.Duration, c)
	var quedan atomic.Int64
	quedan.Store(int64(b.N))
	var fallo atomic.Pointer[error]
	var wg sync.WaitGroup
	b.ResetTimer()
	for i := range c {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for quedan.Add(-1) >= 0 {
				t0 := time.Now()
				if err := f(i); err != nil {
					fallo.Store(&err)
					return
				}
				ds[i] = append(ds[i], time.Since(t0))
			}
		}()
	}
	wg.Wait()
	b.StopTimer()
	if e := fallo.Load(); e != nil {
		b.Fatal(*e)
	}
	todas := slices.Concat(ds...)
	slices.Sort(todas)
	b.ReportMetric(float64(todas[len(todas)/2].Nanoseconds())/1e3, "p50-µs")
	b.ReportMetric(float64(todas[len(todas)*95/100].Nanoseconds())/1e3, "p95-µs")
}

func silenciar(b *testing.B) {
	log.SetOutput(io.Discard)
	b.Cleanup(func() { log.SetOutput(os.Stderr) })
}

func clienteHTTP(b *testing.B) *http.Client {
	tr := &http.Transport{MaxIdleConnsPerHost: 64}
	b.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

func llamar(cli *http.Client, metodo, url, sid, cuerpo string) (string, error) {
	req, err := http.NewRequest(metodo, url, strings.NewReader(cuerpo))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if sid != "" {
		req.Header.Set(SessionHeader, sid)
	}
	resp, err := cli.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("%s %s: %s: %s", metodo, url, resp.Status, b)
	}
	return resp.Header.Get(SessionHeader), nil
}

// Petición de una sesión ya abierta: el camino caliente del proxy.
func BenchmarkCargaSesion(b *testing.B) {
	silenciar(b)
	for _, c := range []int{1, 32} {
		b.Run(fmt.Sprintf("clientes=%d", c), func(b *testing.B) {
			addr, conexiones := invitadoContado(b, 1024)
			gw := New(api.NewClient(daemonDosMaquinas(b, "eco", addr)), 5*time.Minute, false, 0, "")
			srv := httptest.NewServer(gw.Handler(""))
			defer srv.Close()
			cli := clienteHTTP(b)
			sids := abrirSesiones(b, gw, srv.Config.Handler, c, 1)
			antes := conexiones.Load()
			conClientes(b, c, func(i int) error {
				_, err := llamar(cli, "POST", srv.URL+"/mcp/eco", sids[i], cuerpoCall)
				return err
			})
			b.ReportMetric(float64(conexiones.Load()-antes)/float64(b.N), "conns/op")
		})
	}
}

// Una conversación entera del agregador: initialize, un call_tool y DELETE.
func BenchmarkCargaConversacion(b *testing.B) {
	silenciar(b)
	for _, c := range []int{1, 32} {
		b.Run(fmt.Sprintf("clientes=%d", c), func(b *testing.B) {
			addr, conexiones := invitadoContado(b, 1024)
			gw := New(api.NewClient(daemonDosMaquinas(b, "eco", addr)), 5*time.Minute, false, 0, "")
			srv := httptest.NewServer(gw.Handler(""))
			defer srv.Close()
			cli := clienteHTTP(b)
			antes := conexiones.Load()
			conClientes(b, c, func(int) error {
				sid, err := llamar(cli, "POST", srv.URL+"/mcp/_all", "", cuerpoInit)
				if err != nil {
					return err
				}
				if _, err := llamar(cli, "POST", srv.URL+"/mcp/_all", sid, cuerpoCallTool); err != nil {
					return err
				}
				_, err = llamar(cli, "DELETE", srv.URL+"/mcp/_all", sid, "")
				return err
			})
			b.ReportMetric(float64(conexiones.Load()-antes)/float64(b.N), "conns/op")
		})
	}
}

// Petición a un servidor externo enlazado por /mcp/<servicio>.
func BenchmarkCargaEnlace(b *testing.B) {
	silenciar(b)
	for _, c := range []int{1, 32} {
		b.Run(fmt.Sprintf("clientes=%d", c), func(b *testing.B) {
			addr, conexiones := invitadoContado(b, 1024)
			gw := New(api.NewClient(daemonConEnlace(b, "http://"+addr+"/mcp", nil)), 5*time.Minute, false, 0, "")
			srv := httptest.NewServer(gw.Handler(""))
			defer srv.Close()
			cli := clienteHTTP(b)
			if _, err := llamar(cli, "POST", srv.URL+"/mcp/ext", "", cuerpoCall); err != nil {
				b.Fatal(err)
			}
			antes := conexiones.Load()
			conClientes(b, c, func(int) error {
				_, err := llamar(cli, "POST", srv.URL+"/mcp/ext", "", cuerpoCall)
				return err
			})
			b.ReportMetric(float64(conexiones.Load()-antes)/float64(b.N), "conns/op")
		})
	}
}

// Lo que cada initialize hace con las sesiones de todos: contar las del tenant.
func BenchmarkCargaHuecoSesion(b *testing.B) {
	silenciar(b)
	for _, n := range []int{100, 5000} {
		b.Run(fmt.Sprintf("sesiones=%d", n), func(b *testing.B) {
			addr, _ := invitadoContado(b, 16)
			gw := New(api.NewClient(daemonDosMaquinas(b, "eco", addr)), 5*time.Minute, false, 0, "")
			abrirSesiones(b, gw, gw.Handler(""), n, 20)
			for _, c := range []int{1, 32} {
				b.Run(fmt.Sprintf("clientes=%d", c), func(b *testing.B) {
					conClientes(b, c, func(int) error { gw.hayHuecoSesion("t3"); return nil })
				})
			}
		})
	}
}

// abrirSesiones deja n sesiones de tenants inquilinos ("t0", "t1"... o
// "default" si es uno) fijadas a la primaria de eco. Solo la primera pasa por
// un initialize: el invitado de mentira no guarda sesiones.
func abrirSesiones(b *testing.B, gw *Gateway, h http.Handler, n, tenants int) []string {
	b.Helper()
	sid := pedir(b, h, "POST", "/mcp/eco", "", cuerpoInit).Header().Get(SessionHeader)
	e := gw.Instance("eco", gw.Route(sid).MachineID())
	sids := []string{sid}
	for i := 1; i < n; i++ {
		tenant := "default"
		if tenants > 1 {
			tenant = fmt.Sprintf("t%d", i%tenants)
		}
		sid := scheduler.NewSessionKey()
		if err := gw.fijarSesion(sid, "s", "eco", e, tenant); err != nil {
			b.Fatal(err)
		}
		sids = append(sids, sid)
	}
	return sids
}

// daemonConEnlace es un daemon sin snapshots con el enlace externo "ext" a url.
// fallar, si no es nil y vale true, hace que el store conteste 500.
func daemonConEnlace(t testing.TB, url string, fallar *atomic.Bool) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "kmcp-enl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := net.Listen("unix", dir+"/d.sock")
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/snapshots", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) })
	mux.HandleFunc("/store/mcp/links", func(w http.ResponseWriter, _ *http.Request) {
		if fallar != nil && fallar.Load() {
			http.Error(w, "store down", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]*mcp.Link{"ext": {Name: "ext", URL: url}})
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return dir + "/d.sock"
}
