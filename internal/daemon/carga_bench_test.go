package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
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
	"github.com/juan52878911/kindling/internal/machine"
	"github.com/juan52878911/kindling/pkg/api"
)

// agenteDeSalida contesta a /exec/stream como pkg/guest: total bytes en
// eventos de trozo bytes, cada uno con su Flush, y el evento final.
func agenteDeSalida(tb testing.TB, total, trozo int) *httptest.Server {
	tb.Helper()
	dato := bytes.Repeat([]byte("salida de un comando\n"), trozo/21+1)[:trozo]
	ev, _ := json.Marshal(api.ExecEvent{Stream: "stdout", Data: dato})
	ev = append(ev, '\n')
	mux := http.NewServeMux()
	mux.HandleFunc("POST /exec/stream", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		for n := 0; n < total; n += trozo {
			_, _ = w.Write(ev)
			fl.Flush()
		}
		_, _ = io.WriteString(w, `{"exit":0,"duration_ms":1}`+"\n")
		fl.Flush()
	})
	srv := httptest.NewServer(mux)
	tb.Cleanup(srv.Close)
	return srv
}

// daemonConMaquinas sirve en un socket unix, como Listen, un daemon con n
// máquinas sembradas cuyo agente es agente (puede ser "").
func daemonConMaquinas(tb testing.TB, n int, agente string) string {
	tb.Helper()
	log.SetOutput(io.Discard)
	tb.Cleanup(func() { log.SetOutput(os.Stderr) })
	root := tb.TempDir()
	bus := events.New()
	mgr, err := machine.NewManager(root, "", "", bus)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(mgr.Close)
	ahora := time.Now()
	for i := range n {
		desde := ahora.Add(-time.Duration(i) * time.Second)
		mgr.SembrarParaPruebas(&api.Machine{
			ID: fmt.Sprintf("%012x", i+0xabc000), Name: fmt.Sprintf("maquina-%04d", i), Image: "node22",
			State: api.StateRunning, VCPUs: 2, MemMiB: 512, PID: 100000 + i, DiskBytes: 7 << 20,
			CreatedAt: desde, StartedAt: &desde, VMMStartedAt: &desde, From: "dorado-node22",
			Egress: "allowlist", AllowDomains: []string{"registry.npmjs.org", "github.com"},
			Forwards: map[string]string{"8080": agente}, AllowExec: true,
			Labels: map[string]string{"kind": "sandbox", "kling.ports": "3000", "equipo": fmt.Sprint("e", i%20)},
		})
	}
	s := &Server{mgr: mgr, root: root, bus: bus, store: &store{dir: filepath.Join(root, "store")},
		sondearAgente: func(context.Context, *api.Machine) error { return nil }}
	dir, err := os.MkdirTemp("", "kl")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "k.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		tb.Fatal(err)
	}
	srv := &http.Server{Handler: s.routes(), ConnContext: s.conContexto}
	go srv.Serve(s.escuchaConTope(ln))
	tb.Cleanup(func() { srv.Close() })
	return sock
}

// aLaVez reparte b.N llamadas entre c goroutines y da el p50 y el p95.
func aLaVez(b *testing.B, c int, f func() error) {
	b.Helper()
	if err := f(); err != nil {
		b.Fatal(err)
	}
	tiempos := make([]time.Duration, b.N)
	var wg sync.WaitGroup
	cola := make(chan int)
	errs := make(chan error, c)
	b.ReportAllocs()
	b.ResetTimer()
	for range c {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range cola {
				t0 := time.Now()
				if err := f(); err != nil {
					select {
					case errs <- err:
					default:
					}
				}
				tiempos[i] = time.Since(t0)
			}
		}()
	}
	for i := range b.N {
		cola <- i
	}
	close(cola)
	wg.Wait()
	b.StopTimer()
	select {
	case err := <-errs:
		b.Fatal(err)
	default:
	}
	slices.Sort(tiempos)
	b.ReportMetric(float64(tiempos[b.N/2].Microseconds()), "p50-µs")
	b.ReportMetric(float64(tiempos[b.N*95/100].Microseconds()), "p95-µs")
}

// clienteCrudo pide sin decodificar: lo que se mide es el daemon.
func clienteCrudo(sock string) func(metodo, ruta, cuerpo string) error {
	cl := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
		MaxIdleConnsPerHost: 64,
	}}
	bufs := sync.Pool{New: func() any { b := make([]byte, 64<<10); return &b }}
	return func(metodo, ruta, cuerpo string) error {
		req, err := http.NewRequest(metodo, "http://kling"+ruta, strings.NewReader(cuerpo))
		if err != nil {
			return err
		}
		resp, err := cl.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		b := bufs.Get().(*[]byte)
		defer bufs.Put(b)
		_, err = io.CopyBuffer(struct{ io.Writer }{io.Discard}, resp.Body, *b)
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s %s: %s", metodo, ruta, resp.Status)
		}
		return err
	}
}

func BenchmarkCargaListado(b *testing.B) {
	pedir := clienteCrudo(daemonConMaquinas(b, 1000, "127.0.0.1:1"))
	for _, c := range []int{1, 32} {
		b.Run(fmt.Sprintf("c=%d", c), func(b *testing.B) {
			aLaVez(b, c, func() error { return pedir("GET", "/machines", "") })
		})
	}
}

func BenchmarkCargaGet(b *testing.B) {
	pedir := clienteCrudo(daemonConMaquinas(b, 1000, "127.0.0.1:1"))
	for _, ref := range []string{"000000abc005", "maquina-0005"} {
		for _, c := range []int{1, 32} {
			b.Run(fmt.Sprintf("%s/c=%d", ref, c), func(b *testing.B) {
				aLaVez(b, c, func() error { return pedir("GET", "/machines/"+ref, "") })
			})
		}
	}
}

func BenchmarkCargaExec(b *testing.B) {
	for _, m := range []struct {
		nombre       string
		total, trozo int
	}{{"corto", 64, 64}, {"8MiB", 8 << 20, 32 << 10}, {"lineas", 256 << 10, 128}} {
		ag := agenteDeSalida(b, m.total, m.trozo)
		pedir := clienteCrudo(daemonConMaquinas(b, 10, strings.TrimPrefix(ag.URL, "http://")))
		for _, q := range []string{"", "?wait=1"} {
			for _, c := range []int{1, 16} {
				b.Run(fmt.Sprintf("%s%s/c=%d", m.nombre, strings.ReplaceAll(q, "?", "-"), c), func(b *testing.B) {
					b.SetBytes(int64(m.total))
					aLaVez(b, c, func() error {
						return pedir("POST", "/machines/maquina-0003/exec"+q, `{"cmd":["x"]}`)
					})
				})
			}
		}
	}
}
