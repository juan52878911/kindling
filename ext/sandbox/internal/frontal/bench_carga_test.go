package frontal

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juan52878911/kindling/ext/sandbox/internal/hosts"
	"github.com/juan52878911/kindling/pkg/api"
)

// CARGA POR HTTP DE VERDAD, con 1 y con 32 clientes, contra el daemon de
// mentira. Todo corre en este proceso: los números sirven para comparar dos
// versiones del frontal, no como latencia absoluta.

// conClientes reparte b.N llamadas a f entre c goroutines y da p50 y p95.
func conClientes(b *testing.B, c int, f func() error) {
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
				if err := f(); err != nil {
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

type cargaFrontal struct {
	f        *falso
	s        *Servidor
	srv      *httptest.Server
	cli      *http.Client
	conGuest atomic.Int64 // conexiones TCP que abrió el ingress al servidor del sandbox
}

// montarCarga da un frontal con un host, otros sandboxes de bob en él, y un
// servidor de pruebas en el puerto 3000 de cada sandbox. alice tiene cuota,
// que es lo que obliga a contar en cada creación.
func montarCarga(b *testing.B, otros int) *cargaFrontal {
	b.Helper()
	c := &cargaFrontal{f: nuevoFalso(b)}
	cuerpo := bytes.Repeat([]byte("x"), 1024)
	guest := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(cuerpo) }))
	guest.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			c.conGuest.Add(1)
		}
	}
	guest.Start()
	b.Cleanup(guest.Close)
	_, p, _ := net.SplitHostPort(guest.Listener.Addr().String())
	pg, _ := strconv.Atoi(p)
	c.f.ing.backend = map[int]int{3000: pg}
	for range otros {
		c.f.sembrar(&api.Machine{Image: "base", Labels: map[string]string{LabelTenant: "bob", LabelTemplate: "node"}})
	}
	s, err := Nuevo(Opciones{
		Hosts:   hosts.Nuevo(map[string]string{"a": c.f.endpoint}),
		Tenants: []Tenant{{Nombre: "alice", Token: tokenAlice, MaxSandboxes: 1 << 20}, {Nombre: "bob", Token: tokenBob}},
		Log:     log.New(io.Discard, "", 0),
		Ingreso: IngresoOpciones{Dominio: dominioTest, Esquema: "http", Secreto: []byte("secreto-de-prueba-123")},
	})
	if err != nil {
		b.Fatal(err)
	}
	c.s, c.srv = s, httptest.NewServer(s)
	b.Cleanup(c.srv.Close)
	tr := &http.Transport{MaxIdleConnsPerHost: 64}
	b.Cleanup(tr.CloseIdleConnections)
	c.cli = &http.Client{Transport: tr}
	return c
}

func (c *cargaFrontal) pedir(metodo, ruta, host string, cuerpo []byte) (string, error) {
	req, err := http.NewRequest(metodo, c.srv.URL+ruta, bytes.NewReader(cuerpo))
	if err != nil {
		return "", err
	}
	if host != "" {
		req.Host = host
	}
	req.Header.Set("Authorization", "Bearer "+tokenAlice)
	resp, err := c.cli.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return "", err
	}
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("%s %s: %s", metodo, ruta, resp.Status)
	}
	return resp.Header.Get("Location"), nil
}

func BenchmarkCargaExec(b *testing.B) {
	cuerpo, _ := json.Marshal(api.ExecRequest{Cmd: []string{"true"}})
	for _, modo := range []string{"wait", "stream"} {
		for _, n := range []int{1, 32} {
			b.Run(fmt.Sprintf("%s/clientes=%d", modo, n), func(b *testing.B) {
				c := montarCarga(b, 10)
				mc := c.f.sembrar(&api.Machine{Image: "base", Labels: map[string]string{LabelTenant: "alice"}})
				ruta := "/v1/sandboxes/a/" + mc.ID + "/exec"
				if modo == "wait" {
					ruta += "?wait=1"
				}
				conClientes(b, n, func() error { _, err := c.pedir("POST", ruta, "", cuerpo); return err })
			})
		}
	}
}

// Reclamar una precalentada, con cuota y con otros sandboxes en el host.
func BenchmarkCargaReclamo(b *testing.B) {
	cuerpo, _ := json.Marshal(CrearPeticion{Template: "node"})
	for _, otros := range []int{10, 1000} {
		for _, n := range []int{1, 32} {
			b.Run(fmt.Sprintf("otros=%d/clientes=%d", otros, n), func(b *testing.B) {
				c := montarCarga(b, otros)
				c.f.conReclamo = true
				c.f.snapshots = []string{"sbx-node"}
				conPool(c.f, "node", 64)
				libre := func() {
					c.f.sembrar(&api.Machine{From: "sbx-node", Labels: map[string]string{LabelTemplate: "node"}})
				}
				for range 64 {
					libre()
				}
				conClientes(b, n, func() error {
					loc, err := c.pedir("POST", "/v1/sandboxes", "", cuerpo)
					if err != nil {
						return err
					}
					c.f.mu.Lock()
					delete(c.f.maquinas, loc[len("/v1/sandboxes/a/"):])
					c.f.mu.Unlock()
					libre()
					return nil
				})
				if c.f.creadas > 0 {
					b.Fatalf("%d creations missed the pool", c.f.creadas)
				}
			})
		}
	}
}

// Una petición a un puerto del sandbox con la entrada en caché.
func BenchmarkCargaIngress(b *testing.B) {
	for _, n := range []int{1, 32} {
		b.Run(fmt.Sprintf("clientes=%d", n), func(b *testing.B) {
			c := montarCarga(b, 10)
			mc := c.f.sembrar(&api.Machine{Image: "base", Labels: map[string]string{LabelTenant: "alice"}})
			host := "3000-" + hosts.IDaDNS("a/"+mc.ID) + "." + dominioTest
			if _, err := c.pedir("GET", "/", host, nil); err != nil {
				b.Fatal(err)
			}
			antes := c.conGuest.Load()
			conClientes(b, n, func() error { _, err := c.pedir("GET", "/", host, nil); return err })
			b.ReportMetric(float64(c.conGuest.Load()-antes)/float64(b.N), "conns/op")
		})
	}
}

// Lo que paga la petición que encuentra la entrada caducada (una por sandbox
// cada vidaCache), con otros sandboxes en el host.
func BenchmarkCargaIngressCaducada(b *testing.B) {
	for _, otros := range []int{10, 1000} {
		b.Run(fmt.Sprintf("otros=%d", otros), func(b *testing.B) {
			c := montarCarga(b, otros)
			mc := c.f.sembrar(&api.Machine{Image: "base", Labels: map[string]string{LabelTenant: "alice"}})
			id := "a/" + mc.ID
			host := "3000-" + hosts.IDaDNS(id) + "." + dominioTest
			conClientes(b, 1, func() error {
				g := c.s.ingreso
				g.mu.Lock()
				if e := g.cache[id]; e != nil {
					e.mu.Lock()
					e.hasta = time.Time{}
					e.mu.Unlock()
				}
				g.mu.Unlock()
				_, err := c.pedir("GET", "/", host, nil)
				return err
			})
		})
	}
}
