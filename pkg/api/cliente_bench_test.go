package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"
)

// BenchmarkExecCliente mide lo que le cuesta a quien llama un exec, con el
// daemon contestando siempre lo mismo.
func BenchmarkExecCliente(b *testing.B) {
	for _, m := range []struct {
		nombre       string
		total, trozo int
	}{{"corto", 64, 64}, {"8MiB", 8 << 20, 32 << 10}} {
		ev, _ := json.Marshal(ExecEvent{Stream: "stdout", Data: bytes.Repeat([]byte("x"), m.trozo)})
		cuerpo := append(bytes.Repeat(append(ev, '\n'), m.total/m.trozo), `{"exit":0,"duration_ms":1}`+"\n"...)
		mux := http.NewServeMux()
		mux.HandleFunc("POST /machines/{ref}/exec", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = w.Write(cuerpo)
		})
		c := clienteDePrueba(b, mux)
		for _, flujo := range []bool{false, true} {
			b.Run(fmt.Sprintf("%s/onOutput=%v", m.nombre, flujo), func(b *testing.B) {
				b.SetBytes(int64(m.total))
				b.ReportAllocs()
				var on func(string, []byte) error
				if flujo {
					on = func(string, []byte) error { return nil }
				}
				for b.Loop() {
					res, err := c.Exec(context.Background(), "m", ExecRequest{Cmd: []string{"x"}}, on)
					if err != nil || (!flujo && len(res.Stdout) != m.total) {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkListCliente decodifica el listado de 1000 máquinas.
func BenchmarkListCliente(b *testing.B) {
	var l []*Machine
	ahora := time.Now()
	for i := range 1000 {
		l = append(l, &Machine{ID: fmt.Sprintf("%012x", i), Name: fmt.Sprint("maquina-", i), Image: "node22",
			State: StateRunning, VCPUs: 2, MemMiB: 512, PID: 1000 + i, CreatedAt: ahora, StartedAt: &ahora,
			Egress: "allowlist", AllowDomains: []string{"registry.npmjs.org"},
			Forwards: map[string]string{"8080": "127.0.0.1:29001"}, Labels: map[string]string{"kind": "sandbox"}})
	}
	cuerpo, _ := json.Marshal(l)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /machines", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(cuerpo) })
	c := clienteDePrueba(b, mux)
	b.SetBytes(int64(len(cuerpo)))
	b.ReportAllocs()
	for b.Loop() {
		if l, err := c.List(context.Background()); err != nil || len(l) != 1000 {
			b.Fatal(err)
		}
	}
}
