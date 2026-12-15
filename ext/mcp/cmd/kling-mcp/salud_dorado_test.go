package main

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/juan52878911/kindling/pkg/api"
)

// daemonConDorado es un daemon falso que lista un dorado sin servicio (el de un
// trabajador de delega), arranca máquinas y apunta lo que le piden.
type daemonConDorado struct {
	mu      sync.Mutex
	runs    []api.RunRequest
	borrado []string
}

func (d *daemonConDorado) servir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "kd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		d.mu.Lock()
		defer d.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/info":
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && r.URL.Path == "/snapshots":
			_, _ = w.Write([]byte(`[{"name":"personal-kindling","mem_mib":4096}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/machines":
			var req api.RunRequest
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &req)
			d.runs = append(d.runs, req)
			_, _ = w.Write([]byte(`{"id":"m1","name":"` + req.Name + `"}`))
		case r.Method == http.MethodDelete:
			d.borrado = append(d.borrado, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPut:
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not here"}`))
		}
	}))
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	t.Setenv("KLING_CONFIG", filepath.Join(dir, "config.json"))
	return sock
}

// Un dorado que no es un servicio MCP sale sano si arranca: antes se esperaba
// su puerto MCP, que nunca abre, y kling-heal lo marcaba enfermo cada 6 h. Y la
// sonda pide que el daemon la borre al vencer el TTL: congelada guardaba su
// copia del disco para siempre (una de 2,9 GB visto en kling-pve).
func TestHealthDoradoSinServicioBastaConArrancar(t *testing.T) {
	d := &daemonConDorado{}
	sock := d.servir(t)
	var err error
	out, _ := capturarSalida(t, func() { err = mcpHealth([]string{"-H", sock, "-wait", "1s"}) })
	if err != nil {
		t.Fatalf("mcp health failed on a golden that starts: %v\n%s", err, out)
	}
	if !strings.Contains(out, "healthy") || strings.Contains(out, "unhealthy") {
		t.Errorf("the golden should be healthy:\n%s", out)
	}
	if len(d.runs) != 1 {
		t.Fatalf("%d runs, want 1", len(d.runs))
	}
	if got := d.runs[0].OnTTL; got != "remove" {
		t.Errorf("probe OnTTL = %q, want remove", got)
	}
	if len(d.borrado) != 1 {
		t.Errorf("the probe machine wasn't removed: %v", d.borrado)
	}
}
