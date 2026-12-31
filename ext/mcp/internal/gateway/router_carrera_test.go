package gateway

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/juan52878911/kindling/ext/mcp/internal/mcp"
	"github.com/juan52878911/kindling/pkg/api"
)

// Dos call_tool a la vez de una misma conversación del router, cada uno a un
// servicio distinto del mismo host: el router apunta el segundo servicio en la
// sesión sombra mientras el primero la lee. Falla con -race.
func TestRouterLlamadasALaVezAVariosServicios(t *testing.T) {
	var links []*mcp.Link
	for i := range 8 {
		links = append(links, servicioEnlazadoBench(t, fmt.Sprintf("svc%d", i)))
	}
	sock, _ := daemonRouterContado(t, links, 0)
	r := NewRouter([]RouterHost{{Name: "h1", GW: New(api.NewClient(sock), 5*time.Minute, false, 0, "")}})
	h := r.Handler("")
	sid := abrirAgregado(t, h)
	var wg sync.WaitGroup
	for i := range links {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := pedir(t, h, "POST", "/mcp/_all", sid, fmt.Sprintf(
				`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"svc%d.hace","arguments":{}}}`, i))
			if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"error"`) {
				t.Errorf("svc%d: %d %s", i, rec.Code, rec.Body)
			}
		}()
	}
	wg.Wait()
}
