package credproxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// BenchmarkProxyHTTP es una petición entera a través del proxy: invitado en
// claro, proveedor HTTPS en 127.0.0.1 y registro de auditoría en disco.
func BenchmarkProxyHTTP(b *testing.B) {
	texto := []byte(`{"id":"obj_123","name":"algo de texto normal","n":42},`)
	evento := []byte(`data: {"id":"chatcmpl-1","choices":[{"delta":{"content":"hola"}}]}` + "\n\n")
	conCL := func(n int) http.HandlerFunc {
		cuerpo := bytes.Repeat(texto, n/len(texto)+1)[:n]
		return func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(cuerpo)
		}
	}
	for _, m := range []struct {
		nombre string
		h      http.HandlerFunc
		subida int
		cuerpo bool // la credencial cambia el marcador también en el cuerpo
	}{
		{"get-2KiB", conCL(2 << 10), 0, false},
		{"get-1MiB", conCL(1 << 20), 0, false},
		{"post-256KiB", conCL(200), 256 << 10, false},
		{"post-256KiB-body", conCL(200), 256 << 10, true},
		{"sse-200", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for range 200 {
				_, _ = w.Write(evento)
				w.(http.Flusher).Flush()
			}
		}, 0, false},
	} {
		up := httptest.NewUnstartedServer(m.h)
		var nuevas atomic.Int64
		up.Config.ConnState = func(_ net.Conn, s http.ConnState) {
			if s == http.StateNew {
				nuevas.Add(1)
			}
		}
		up.StartTLS()
		b.Cleanup(up.Close)
		// El transporte de verdad, desviado al proveedor de pega.
		tr := salidaSegura(nil)
		tr.TLSClientConfig = up.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, up.Listener.Addr().String())
		}
		p := New(Options{Transport: tr, AuditPath: filepath.Join(b.TempDir(), "audit.log")})
		b.Cleanup(func() { p.Close() })
		if _, err := p.SetCredentials([]Credential{
			{Env: "KEY", Domain: "example.com", Placeholder: testPlace, Secret: testSecret, Body: m.cuerpo},
			{Env: "ORG", Domain: "example.com", Placeholder: testPlace2, Secret: testSecret2, Headers: []string{"x-org"}},
		}); err != nil {
			b.Fatal(err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			b.Fatal(err)
		}
		srv := NewServer(p)
		go srv.Serve(ln)
		b.Cleanup(func() { srv.Close() })
		cl := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
		subida := bytes.Repeat(texto, m.subida/len(texto)+1)[:m.subida]
		bufs := sync.Pool{New: func() any { b := make([]byte, 64<<10); return &b }}
		pedir := func() error {
			metodo := "GET"
			var cuerpo io.Reader
			if m.subida > 0 {
				metodo, cuerpo = "POST", bytes.NewReader(subida)
			}
			req, _ := http.NewRequest(metodo, "http://"+ln.Addr().String()+"/v1/charges?limit=1", cuerpo)
			req.Host = "example.com"
			req.Header.Set("Authorization", "Bearer "+testPlace)
			resp, err := cl.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			b := bufs.Get().(*[]byte)
			defer bufs.Put(b)
			if _, err := io.CopyBuffer(struct{ io.Writer }{io.Discard}, resp.Body, *b); err != nil {
				return err
			}
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("estado %d", resp.StatusCode)
			}
			return nil
		}
		for _, c := range []int{1, 16} {
			b.Run(fmt.Sprintf("%s/c=%d", m.nombre, c), func(b *testing.B) {
				if err := pedir(); err != nil {
					b.Fatal(err)
				}
				nuevas.Store(0)
				tiempos := make([]time.Duration, b.N)
				cola := make(chan int)
				var wg sync.WaitGroup
				b.ReportAllocs()
				b.ResetTimer()
				for range c {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for i := range cola {
							t0 := time.Now()
							if err := pedir(); err != nil {
								b.Error(err)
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
				slices.Sort(tiempos)
				b.ReportMetric(float64(tiempos[b.N/2].Microseconds()), "p50-µs")
				b.ReportMetric(float64(tiempos[b.N*95/100].Microseconds()), "p95-µs")
				b.ReportMetric(float64(nuevas.Load())/float64(b.N), "conns/op")
			})
		}
	}
}
