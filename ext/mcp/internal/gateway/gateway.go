// Package gateway enruta llamadas MCP a microVMs bajo demanda.
//
// Es un proceso APARTE del daemon, y a propósito: el daemon nunca escucha en la
// red porque controlarlo equivale a root en su host. El gateway sí escucha, pero
// su superficie es mucho más estrecha — solo sabe despertar instancias de
// snapshots ya existentes y hacer de proxy.
//
//	cliente MCP ──HTTP──> gateway ──socket unix──> daemon ──> microVM
//	                          └────────HTTP proxy───────────────┘
package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/http/pprof"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
	"github.com/juan52878911/kindling/pkg/guest"
	"github.com/juan52878911/kindling/pkg/lazyre"

	"github.com/juan52878911/kindling/ext/mcp/internal/mcp"
	"github.com/juan52878911/kindling/pkg/panico"
	"github.com/juan52878911/kindling/pkg/scheduler"
)

// SessionHeader identifica la conversación MCP. El gateway la usa para enrutar
// SIEMPRE a la misma instancia: el estado de una sesión vive en el proceso del
// servidor MCP, así que mandar la segunda petición a otra microVM la rompería.
const SessionHeader = "Mcp-Session-Id"

// GuestPort es donde escucha el puente dentro de la microVM.
const GuestPort = api.GuestPort

// maxProxyBody acota lo que se guarda en memoria para poder reintentar. Coincide
// con el límite que ya aplica el puente al leer una petición.
const maxProxyBody = 8 << 20

// maxDeleteBody y plazoDeleteAislada acotan la respuesta que se guarda del
// DELETE de una sesión aislada: una respuesta a un DELETE es una línea.
const (
	maxDeleteBody      = 64 << 10
	plazoDeleteAislada = 30 * time.Second
)

// Gateway enruta llamadas MCP a microVMs. La planificación —despertar, congelar
// por inactividad, réplicas, precalentado, cuotas— es de pkg/scheduler; aquí
// vive lo que es MCP: la cabecera de sesión, el agregador _all, el catálogo, la
// memoria de uso, los servidores externos enlazados y la salud de cada servicio.
type Gateway struct {
	*scheduler.Scheduler

	PprofEnabled bool // expone /debug/pprof en Handler(); debe decidirlo el operador

	// MaxSesiones acota las sesiones que un tenant tiene acuñadas a la vez en
	// este gateway: directas, aisladas y del agregador. 0 = defaultMaxSesiones.
	// Cada una es estado que vive hasta su caducidad (y las directas, un hueco
	// en el puente del invitado): sin tope, un solo token en bucle de
	// initialize lo hace crecer sin medida.
	MaxSesiones int

	agg *aggregator // endpoint virtual que reúne a todos
	mem *memory     // memoria de uso; nil si está desactivada

	aisl isolationCache // qué servicios dan una microVM a cada sesión

	// duenos: clave de sesión acuñada -> nombre del tenant que la abrió. La
	// ruta del scheduler no sabe de tenants, y sin esto cualquier token válido
	// que conociera la clave de otro podía usar (o cerrar) su sesión. Se poda
	// en OnTick junto con las rutas que ya no existen.
	duenos sync.Map

	// Último estado de salud escrito por servicio, para no repetir la escritura
	// en cada petición. Ver anotarSalud.
	saludMu    sync.Mutex
	saludVista map[string]bool

	// Servidores MCP externos enlazados: no corren aquí, solo se enrutan.
	linkMu    sync.RWMutex
	linkCache []*mcp.Link
	linkAt    time.Time

	// El mux de routes(), hecho la primera vez que se pide.
	rutasOnce sync.Once
	rutas     http.Handler
}

// PoolOwnerDe da un id derivado de la dirección de escucha y del socket del
// daemon. Es el de antes de PoolOwnerGuardado, y solo queda de reserva para
// cuando el directorio de estado no se puede escribir: cambia con -listen, y
// con él las máquinas del fondo anterior se quedan sin dueño que las barra.
func PoolOwnerDe(listen string, c *api.Client) string {
	h := sha256.Sum256([]byte(listen + "\x00" + c.Endpoint()))
	return hex.EncodeToString(h[:8])
}

// poolOwnerFile es el fichero del directorio de estado del gateway que guarda
// el id de su fondo.
const poolOwnerFile = "pool-owner"

// ErrPoolOwnerInvalido es el error de PoolOwnerGuardado cuando el fichero
// existe y no guarda un id válido: no se arregla solo.
var ErrPoolOwnerInvalido = errors.New("the stored pool owner is not valid; fix or remove the file, or pass -pool-owner")

var poolOwnerRE = lazyre.New(`^[A-Za-z0-9._-]{1,63}$`)

// ValidarPoolOwner dice si v sirve de valor de la etiqueta kling.pool.owner
// (-pool-owner o el fichero): letras, dígitos, . _ - y hasta 63.
func ValidarPoolOwner(v string) error {
	if !poolOwnerRE.MatchString(v) {
		return fmt.Errorf("invalid pool owner %q: 1-63 letters, digits, '.', '_' or '-'", v)
	}
	return nil
}

// PoolOwnerGuardado da el id con que un gateway marca las máquinas de su fondo
// (scheduler.LabelPoolOwner): se genera una vez, se guarda en dir/pool-owner
// (0600) y se lee en cada arranque. No depende de -listen ni del socket del
// daemon, así que reiniciar o cambiar de puerto no deja huérfano el fondo
// anterior. Dos gateways sobre el mismo daemon necesitan directorios de estado
// distintos, o -pool-owner.
//
// Un fichero que no contiene un id válido es un error y no se pisa: otro id
// dejaría sin dueño las máquinas que lleven el anterior.
func PoolOwnerGuardado(dir string) (string, error) {
	p := filepath.Join(dir, poolOwnerFile)
	leer := func() (string, error) {
		b, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		v := strings.TrimSpace(string(b))
		if err := ValidarPoolOwner(v); err != nil {
			return "", fmt.Errorf("%s: %w (%w)", p, err, ErrPoolOwnerInvalido)
		}
		return v, nil
	}
	if v, err := leer(); !errors.Is(err, os.ErrNotExist) {
		return v, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b[:])
	// Escrito aparte y enlazado: dos gateways que arrancan a la vez no ven
	// nunca un fichero a medias, y el que llega segundo se queda con el id del
	// primero.
	tmp, err := os.CreateTemp(dir, ".pool-owner-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(id + "\n"); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return "", err
	}
	if err := os.Link(tmp.Name(), p); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	return leer()
}

func New(client *api.Client, idle time.Duration, ephemeral bool, prewarm int, memService string) *Gateway {
	g := &Gateway{Scheduler: scheduler.New(client, idle, ephemeral, prewarm)}
	g.agg = newAggregator(g, ephemeral)
	g.mem = newMemory(g, memService)

	// Lo que el planificador no sabe de MCP entra por sus ganchos.
	//
	// Una precalentada se entrega con la sesión MCP ya abierta: el initialize
	// se paga al calentarla, no cuando llega la petición.
	//
	// PrepareAddr (no Prepare): en macOS la IP del invitado no se alcanza desde
	// el host y solo la dirección con el reenvío sirve (ver docs/backend-vz.md
	// §3). PrepareAddr gana a Prepare en pkg/scheduler, así que basta con fijar
	// este.
	g.PrepareAddr = func(ctx context.Context, addr string) (string, error) {
		return mcpInit(ctx, "http://"+addr)
	}
	// Una instancia que ya corría cuando arrancó este gateway trae las sesiones
	// del proceso anterior en su puente: se limpian antes de usarla (#187).
	//
	// Pero OnAdopt salta en CADA adopción, no solo al arrancar: si un sondeo de
	// vida falla un momento, handleProxy suelta la instancia (DropInstance) y
	// Ensure readopta la misma máquina, que sigue corriendo. Resetear ahí
	// borraba las sesiones vivas de este mismo gateway justo antes de
	// reapuntarlas a ella. Si este proceso tiene sesiones fijadas a esa
	// máquina, no es una heredada: se deja como está.
	g.OnAdopt = func(ctx context.Context, service string, m *api.Machine) {
		if n := g.sesionesEn(m.ID); n > 0 {
			log.Printf("%s: re-adopted machine %s with %d live session(s) of this gateway; its bridge is not reset",
				service, m.ID, n)
			return
		}
		resetBridge(ctx, service, "http://"+m.Addr(GuestPort))
	}
	// Los servicios con estado no se precalientan: su instancia es persistente.
	g.Skip = mcp.Stateful
	// Una instancia que no contesta marca la salud del servicio.
	g.OnProxyError = g.anotarFallo
	// Las sesiones del agregador viven más que las instancias: son baratas.
	g.OnTick = func(ctx context.Context) {
		g.agg.reap(ctx, g.Idle()*4)
		g.podarDuenos()
	}
	return g
}

// sesionesEn cuenta las sesiones de ESTE gateway que viven en el puente de la
// máquina machineID: las directas fijadas en el planificador y las del
// agregador. Más que cero significa que la máquina es nuestra, no heredada.
func (g *Gateway) sesionesEn(machineID string) int {
	n := g.SessionsOn(machineID)
	if g.agg != nil {
		n += g.agg.backedOn(machineID)
	}
	return n
}

// Handler expone las rutas del gateway.
//
// El token llega por parámetro en vez de vivir en el Gateway para que arrancar
// sin autenticación sea una decisión explícita de quien compone el servidor: el
// compilador obliga a escribir algo, aunque sea la cadena vacía.
func (g *Gateway) Handler(token string) http.Handler {
	// El registro va POR FUERA de la autenticación: los 401 son justo lo que
	// hay que poder ver cuando alguien sondea el puerto. AuthHandler resuelve
	// el token a un tenant (el único = "default") y lo cuelga del contexto
	// para que handleProxy pueda aplicar las cuotas.
	return logging(conLoopback(g.Scheduler, g.AuthHandler(g.routes(), token), token))
}

// conLoopback: sin token (-no-auth, solo en loopback) el gateway solo atiende
// peticiones dirigidas a loopback y de un origen de loopback; ver
// scheduler.SoloLoopback.
func conLoopback(s *scheduler.Scheduler, h http.Handler, token string) http.Handler {
	if s.AuthDisabled(token) {
		return scheduler.SoloLoopback(h)
	}
	return h
}

// routes construye el mux SIN autenticación ni registro.
//
// Separado de Handler para que Router (multi-host) pueda reutilizar las rutas
// de cada host tal cual —proxy, cuotas, sesiones pegajosas, todo lo que ya
// tenía un solo host— y envolver el token UNA sola vez él mismo, en vez de una
// vez por host.
// routes devuelve el mux del gateway, construido una sola vez: el router lo
// pide en cada petición que delega en este host, y rehacerlo eran ~17
// patrones analizados y 77 reservas por petición. PprofEnabled se lee la
// primera vez, así que se fija antes de servir (como hace kling-mcp).
func (g *Gateway) routes() http.Handler {
	g.rutasOnce.Do(func() { g.rutas = g.construirRutas() })
	return g.rutas
}

func (g *Gateway) construirRutas() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/services", g.handleServices)
	// El agregador tiene que registrarse ANTES que el comodín de servicio, o
	// "_all" se interpretaría como el nombre de un servicio cualquiera.
	mux.HandleFunc("/mcp/"+AggregatePath, g.handleAggregate)
	mux.HandleFunc("/mcp/"+AggregatePath+"/", g.handleAggregate)
	mux.HandleFunc("/mcp/{service}/", g.handleProxy)
	mux.HandleFunc("/mcp/{service}", g.handleProxy)

	// pprof SOLO si el operador lo pidió con -pprof, y SOLO en loopback: eso lo
	// comprueba quien construye el gateway.
	//
	// Queda además detrás de Auth, porque Auth envuelve el mux entero. Que no se
	// le añada nunca una exención como la de /healthz: un volcado de goroutines
	// o la línea de comandos completa no son cosas que deba poder pedir alguien
	// que no tenga el token.
	if g.PprofEnabled {
		mux.HandleFunc("/debug/pprof/", pprof.Index)
		mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
		mux.Handle("/debug/pprof/goroutine", pprof.Handler("goroutine"))
		mux.Handle("/debug/pprof/heap", pprof.Handler("heap"))
		mux.Handle("/debug/pprof/allocs", pprof.Handler("allocs"))
		mux.Handle("/debug/pprof/block", pprof.Handler("block"))
		mux.Handle("/debug/pprof/mutex", pprof.Handler("mutex"))
		mux.Handle("/debug/pprof/threadcreate", pprof.Handler("threadcreate"))
	}

	return mux
}

func logging(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		h.ServeHTTP(w, r)
		// %q: la ruta ya decodificada es del cliente (aún sin autenticar) y
		// puede traer saltos de línea o secuencias de terminal.
		log.Printf("%s %q (%s)", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
	})
}

// handleServices lista qué snapshots hay disponibles como servicios MCP.
func (g *Gateway) handleServices(w http.ResponseWriter, r *http.Request) {
	snaps, err := g.Client().Snapshots(r.Context())
	if err != nil {
		api.HTTPError(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	for _, s := range snaps {
		name := s.Name
		if svc := s.Service(); svc != "" {
			name = svc
		}
		st := g.Status(name)
		status := "cold"
		if st.Prewarmed > 0 {
			status = fmt.Sprintf("%d prewarmed instance(s)", st.Prewarmed)
		}
		if st.Warm {
			// st.Addr (host:puerto real) en vez de st.IP: en macOS la IP del
			// invitado es la misma para todas las instancias y no dice nada.
			status = fmt.Sprintf("warm at %s · %d session(s) · idle %s",
				st.Addr, st.Sessions, st.Idle.Round(time.Second))
		}
		fmt.Fprintf(w, "%-24s snapshot=%-20s %s\n", name, s.Name, status)
	}
}

// handleProxy es el camino caliente: asegura instancia y hace de proxy.
//
// Con sesión MCP el enrutado es PEGAJOSO: la misma conversación vuelve siempre a
// la misma microVM, porque su estado vive en el proceso del servidor MCP.
func (g *Gateway) handleProxy(w http.ResponseWriter, r *http.Request) {
	service := r.PathValue("service")
	if service == "" {
		api.HTTPError(w, "missing service in path", http.StatusBadRequest)
		return
	}

	// La ruta que ve la herramienta no incluye el prefijo de enrutado. Cuando no
	// queda nada detrás del nombre del servicio, la petición va a /mcp: es donde
	// sirve el protocolo un servidor Streamable HTTP nativo, y donde el puente
	// escucha también. Mandarla a "/" solo funcionaba con puente.
	r.URL.Path = strings.TrimPrefix(r.URL.Path, "/mcp/"+service)
	if r.URL.Path == "" || r.URL.Path == "/" {
		r.URL.Path = "/mcp"
	}

	// El cuerpo se guarda para poder REENVIARLO una vez. Sin esto, el único
	// reintento posible tras un fallo de conexión es imposible: ReverseProxy ya
	// consumió el original. Las peticiones MCP son JSON de tamaño moderado y el
	// puente ya las acota, así que el coste es asumible.
	if r.Body != nil && r.Method == http.MethodPost {
		body, err := api.LeerCuerpo(r.Body, maxProxyBody)
		_ = r.Body.Close()
		if err != nil {
			api.HTTPError(w, "could not read body", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(body)), nil
		}
		r.ContentLength = int64(len(body))
	}

	// Enlace externo: no hay microVM que despertar, se reenvía HTTP al servidor
	// del dueño. Sin este desvío, un servicio registrado con `kling mcp link`
	// respondía 502 "no hay snapshot" porque ensure() lo buscaba en el catálogo
	// de VMs y no lo encontraba.
	if l := g.linkFor(r.Context(), service); l != nil {
		// La cuota del tenant es por petición, vaya donde vaya: sin ella un
		// cliente en bucle contra un enlace acaparaba el gateway igual. El GET
		// (stream SSE) no cuenta, como en el camino de las microVMs.
		if r.Method != http.MethodGet {
			tnt := scheduler.TenantFrom(r.Context())
			if !g.TenantBegin(tnt) {
				escribirCuotaTenant(w, tnt)
				return
			}
			defer g.TenantEnd(tnt)
		}
		g.handleLinkProxy(w, r, l)
		return
	}

	// Las rutas de control del agente (/resync, /volume/*, /exec, /files, /dns)
	// y el /reset del puente son del HOST, no de los clientes del servicio. El
	// puente atiende "/" entero y el proxy reenvía cualquier ruta, así que sin
	// este corte un cliente con token podía mover el reloj de la microVM,
	// desmontarle los volúmenes o cerrar las sesiones de los demás.
	if p := path.Clean(r.URL.Path); guest.IsControlPath(p) || p == "/reset" {
		http.NotFound(w, r)
		return
	}

	// Un GET SIN sesión es la sonda del "stream SSE independiente" del transporte
	// Streamable HTTP: el cliente pregunta si el servidor le empujará mensajes por
	// su cuenta. Nuestro puente no ofrece ese stream sin una sesión previa, y
	// devolvía 404 —que clientes como opencode interpretan como "servidor caído" y
	// abandonan la conexión, así que un `kling connect <servicio>` / `migrate` no
	// llegaba a cargar—. El spec de MCP dice que un endpoint sin ese stream debe
	// responder 405; entonces el cliente cae a POST y conecta. Se responde aquí,
	// ANTES de despertar la microVM: una sonda no debe costar un thaw. El GET CON
	// sesión sí sigue (abre el stream de esa conversación en el puente).
	if r.Method == http.MethodGet && r.Header.Get(SessionHeader) == "" {
		w.Header().Set("Allow", "POST, DELETE")
		api.HTTPError(w, "this endpoint does not offer a standalone SSE stream; use POST",
			http.StatusMethodNotAllowed)
		return
	}

	// A partir de aquí es un servicio respaldado por microVM. La llegada se
	// cuenta para el prewarm por popularidad (g.Observe) solo cuando el nombre
	// del servicio está validado —una sesión suya o un ensure con éxito—: el
	// historial se persiste, y un nombre inventado no debe quedarse en él.

	// Cuota de peticiones en vuelo del tenant. Es reparto justo, NO seguridad
	// (ver quota.go): un solo cliente en bucle no debe acaparar todas las
	// conexiones y dejar a los demás esperando. El 429 envuelve TODA la petición
	// —tanto el camino pegajoso como el que despierta instancia— con un único
	// begin/end, así que basta contabilizar aquí una vez.
	tnt := scheduler.TenantFrom(r.Context())
	if !g.TenantBegin(tnt) {
		escribirCuotaTenant(w, tnt)
		return
	}
	// El hueco se suelta al acabar, o antes si la petición resulta ser un
	// stream SSE (ver más abajo): un stream ocioso no es trabajo en vuelo.
	cuota := true
	soltarCuota := func() {
		if cuota {
			cuota = false
			g.TenantEnd(tnt)
		}
	}
	defer soltarCuota()

	// Sesión ya conocida: directo a su instancia.
	//
	// El id que trae el cliente es SIEMPRE uno acuñado por el gateway, nunca el
	// del invitado: el del invitado sale de un proceso que tratamos como hostil,
	// y réplicas restauradas del mismo snapshot llegaron a dar ids idénticos.
	// Con el id del invitado como clave del mapa de rutas, el segundo cliente
	// reapuntaba en silencio la sesión del primero a su microVM. La ruta guarda
	// el del invitado aparte y aquí se traduce en los dos sentidos.
	//
	// Pero antes se COMPRUEBA que esa instancia sigue siendo la de este servicio,
	// y no un cadáver. El estado del gateway y el de las microVMs divergen por
	// tres caminos —el segador congela por TTL, evictLRU hace sitio, ensure la
	// reconstruye— y ninguno tocaba las rutas fijadas. Una sesión soldada a una
	// instancia congelada enrutaba a un invitado pausado: SYN sin respuesta, i/o
	// timeout, y como route() refresca lastUse en cada intento, la ruta no
	// expiraba nunca. Era el cuelgue permanente de context7.
	//
	// La ironía es que congelar preserva la memoria del invitado, así que la
	// sesión del puente SOBREVIVE: basta con descongelar la misma instancia para
	// que siga funcionando.
	if ext := r.Header.Get(SessionHeader); ext != "" {
		// El GET de la sesión es el stream SSE: no es trabajo, así que no
		// cuenta como uso (ni de la sesión ni de su instancia) y nunca despierta
		// una microVM. Si contara, un cliente que reconecta el stream mantenía
		// viva para siempre una sesión aislada que nadie usa.
		esStream := r.Method == http.MethodGet
		var rt *scheduler.Route
		if esStream {
			rt = g.PeekRoute(ext)
		} else {
			rt = g.Route(ext)
		}
		if rt == nil || rt.Service() != service || !g.esDe(ext, tnt.Name()) {
			// Id desconocido, caducado, inventado o de otro servicio: NO se
			// reenvía al invitado —que podría tener una sesión con ese id, de
			// otro cliente—. 404 es lo que pide el transporte Streamable HTTP
			// para una sesión que no existe: el cliente rehace el initialize.
			api.HTTPError(w, "unknown or expired MCP session; start a new one with initialize",
				http.StatusNotFound)
			return
		}
		if !esStream {
			g.Observe(service)
		}
		// La instancia de la sesión puede ser la primaria O una réplica de
		// scale-out: se busca por machineID entre todas, no solo la primaria
		// (mirar solo g.services rompía las sesiones enrutadas a una réplica).
		e := g.Instance(rt.Service(), rt.MachineID())

		// Dos formas de que la instancia haya muerto bajo la sesión: que el
		// GATEWAY la retirara (ya no aparece por machineID) o que el DAEMON la
		// congelara por TTL (aún figura, pero el invitado no responde). Lo
		// segundo solo se ve comprobando vida, y se comprueba UNA vez por
		// petición (antes eran dos dials seguidos cuando estaba viva).
		//
		// No se cachea: con una confirmación de hace unos segundos, una
		// conexión keep-alive a un invitado pausado escribe la petición y
		// espera la respuesta hasta ResponseHeaderTimeout (minutos), que es el
		// cuelgue de arriba. TestSesionAisladaCongeladaPorDebajo lo fija.
		vivo := e != nil && scheduler.AliveAddr(rt.Addr(GuestPort))
		if !vivo && esStream {
			// Instancia dormida o retirada: el stream no la despierta. 405 es lo
			// que pide Streamable HTTP cuando no se ofrece stream; el cliente
			// sigue por POST, que sí la despierta, y la sesión no se pierde.
			w.Header().Set("Allow", "POST, DELETE")
			api.HTTPError(w, "the session's instance is asleep: no SSE stream until the next POST",
				http.StatusMethodNotAllowed)
			return
		}
		if !vivo && g.IsIsolated(ext) {
			// Sesión aislada: solo SU máquina sirve, congelada o no. Ver
			// aislamiento.go.
			if e = g.recuperarAislada(w, r, rt.Service(), rt.MachineID(), ext); e == nil {
				return
			}
			if rt = g.Route(ext); rt == nil {
				api.HTTPError(w, "unknown or expired MCP session; start a new one with initialize",
					http.StatusNotFound)
				return
			}
			// Recién despertada: se confirma antes de enrutar (camino raro).
			vivo = scheduler.AliveAddr(rt.Addr(GuestPort))
		}
		if !vivo {
			// Se invalida la instancia congelada (si aún figura) para que
			// ensure la reconstruya en vez de devolverla tal cual, y se
			// reconstruye la primaria del servicio.
			g.DropInstance(rt.Service(), rt.MachineID())
			var err error
			e, err = g.Ensure(r.Context(), rt.Service())
			if err != nil {
				g.Forget(ext)
				if errors.Is(err, scheduler.ErrTenantInstances) {
					api.WriteError(w, http.StatusTooManyRequests, api.CodeTenantQuota,
						fmt.Sprintf("could not recover session for %q: %v", rt.Service(), err))
					return
				}
				api.HTTPError(w, fmt.Sprintf("could not recover session for %q: %v", rt.Service(), err),
					http.StatusBadGateway)
				return
			}
			if e.MachineID() != rt.MachineID() {
				// Máquina distinta: su puente no conoce esta sesión. Se olvida y
				// el cliente rehace el handshake contra la instancia nueva.
				g.Forget(ext)
				api.HTTPError(w, "the MCP session was lost with its instance; start a new one with initialize",
					http.StatusNotFound)
				return
			}
			// Mismo VMM descongelado: la sesión del puente sigue viva, solo hay
			// que reapuntar al proxy nuevo.
			g.Rebind(ext, e)
			if rt = g.Route(ext); rt == nil {
				api.HTTPError(w, "unknown or expired MCP session; start a new one with initialize",
					http.StatusNotFound)
				return
			}
		}

		r.Header.Set(SessionHeader, guestSIDOf(rt, ext))
		// GET con sesión: el stream SSE de la conversación. El cliente lo deja
		// abierto mientras dure la sesión, esperando notificaciones; contarlo
		// como petición en vuelo dejaba la microVM despierta para siempre (el
		// segador no congela con trabajo en vuelo, evictLRU la saltaba) y
		// retenía un hueco de la cuota del tenant por stream: N streams, 429
		// para el resto. Se apunta aparte y se corta si la instancia se
		// congela; la sesión, si sigue enrutable, sobrevive al despertar.
		//
		// Un stream por sesión: el GET nuevo corta el anterior, y si la
		// instancia salió del mapa entre tanto se corta al momento.
		if esStream {
			soltarCuota()
			ctx, cortar := context.WithCancel(r.Context())
			defer cortar()
			defer g.BeginStream(e, ext, cortar)()
			rt.ServeHTTP(&sidWriter{ResponseWriter: w, ext: ext}, r.WithContext(ctx))
			return
		}
		g.Begin(e)
		defer g.End(e)
		// DELETE de una sesión aislada: su máquina se destruye ANTES de que
		// salga la respuesta, y con ella su overlay. Quien recibe el 204 sabe
		// que su capa ya no existe. Por eso la respuesta del invitado (una
		// línea) se guarda y se entrega después, en vez de dejar que el proxy
		// la escriba y confiar en cuándo se vacía el búfer.
		//
		// Con tope y plazo: el invitado es hostil, y un cuerpo sin fin crecía en
		// la memoria del gateway mientras retenía la máquina.
		if r.Method == http.MethodDelete && g.IsIsolated(ext) {
			rec := &grabadorAcotado{ResponseRecorder: httptest.NewRecorder(), max: maxDeleteBody}
			ctxDel, cancelar := context.WithTimeout(r.Context(), plazoDeleteAislada)
			rt.ServeHTTP(&sidWriter{ResponseWriter: rec, ext: ext}, r.WithContext(ctxDel))
			cancelar()
			g.ReleaseIsolated(r.Context(), ext)
			g.Forget(ext)
			if rec.excedido {
				api.HTTPError(w, fmt.Sprintf("the guest answered DELETE with more than %d bytes; the session was closed anyway", maxDeleteBody),
					http.StatusBadGateway)
				return
			}
			for k, vs := range rec.Header() {
				w.Header()[k] = vs
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		cw := &codigoVisto{ResponseWriter: &sidWriter{ResponseWriter: w, ext: ext}, code: http.StatusOK}
		rt.ServeHTTP(cw, r)
		// DELETE cierra la sesión: se olvida la ruta para no acumularlas. Un
		// 404 del puente a un POST de /mcp dice lo mismo desde el otro lado
		// (la sesión ya no existe allí: cosechada, o su servidor murió): la
		// ruta se olvida también, o seguía contando como sesión de la
		// instancia y forzaba réplicas para sesiones que no existen.
		//
		// Si la sesión era aislada, su máquina se libera también: sin ruta ya
		// nadie llega a ella (el cliente rehace el initialize y recibe otra),
		// y seguía ocupando memoria y overlay hasta su caducidad.
		if r.Method == http.MethodDelete ||
			(r.Method == http.MethodPost && r.URL.Path == "/mcp" && cw.code == http.StatusNotFound) {
			if g.IsIsolated(ext) {
				g.ReleaseIsolated(r.Context(), ext)
			}
			g.Forget(ext)
		}
		return
	}

	// Sesión NUEVA de un servicio que aísla cada sesión: microVM propia.
	aislado, err := g.aislado(r.Context(), service)
	if err != nil {
		api.HTTPError(w, err.Error(), http.StatusBadGateway)
		return
	}
	if aislado {
		g.serveIsolatedSession(w, r, service, tnt)
		return
	}

	// Sesión NUEVA (initialize): se coloca en una instancia con hueco, escalando a
	// una réplica si todas están llenas. Es lo que permite el uso en paralelo.
	g.serveNewSession(w, r, service, tnt)
}

// escribirCuotaTenant contesta el 429 de la cuota de peticiones en vuelo.
func escribirCuotaTenant(w http.ResponseWriter, tnt *scheduler.Tenant) {
	api.WriteError(w, http.StatusTooManyRequests, api.CodeTenantQuota, fmt.Sprintf(
		"429: tenant %q has reached its quota of %d in-flight requests.\n"+
			"This is a fair-share limit, not a security limit: retry once the earlier ones finish.",
		tnt.Name(), tnt.MaxInflight()))
}

// guestSIDOf es el id que el INVITADO dio a la sesión ext. Una ruta fijada con
// Bind (sin id del invitado aparte) usa la clave tal cual.
func guestSIDOf(rt *scheduler.Route, ext string) string {
	if g := rt.GuestSID(); g != "" {
		return g
	}
	return ext
}

// sidWriter traduce la cabecera de sesión de la respuesta del invitado al id
// externo antes de que salga: el cliente no debe ver nunca el id del invitado,
// ni adoptar otro que el invitado quiera colarle. Con ext vacío la quita.
type sidWriter struct {
	http.ResponseWriter
	ext   string
	hecho bool
}

func (s *sidWriter) reescribir() {
	if s.hecho {
		return
	}
	s.hecho = true
	h := s.ResponseWriter.Header()
	if len(h.Values(SessionHeader)) == 0 {
		return
	}
	if s.ext == "" {
		h.Del(SessionHeader)
		return
	}
	h.Set(SessionHeader, s.ext)
}

func (s *sidWriter) WriteHeader(code int) {
	// Las 1xx no son la respuesta final: las cabeceras aún pueden cambiar.
	if code >= 200 {
		s.reescribir()
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *sidWriter) Write(b []byte) (int, error) {
	s.reescribir()
	return s.ResponseWriter.Write(b)
}

// Flush hace falta para el streaming (SSE) de una sesión: sin reenviarlo, las
// respuestas se quedarían en el buffer hasta cerrar.
func (s *sidWriter) Flush() {
	s.reescribir()
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap deja a http.ResponseController (que usa ReverseProxy) llegar al
// ResponseWriter de verdad.
func (s *sidWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// maxScaleOut acota cuántas réplicas se crean para un servicio en una ráfaga de
// sesiones nuevas. Es un cortacircuitos: la cuota de instancias del tenant y la
// memoria del host ya limitan antes; esto solo evita un bucle si el puente
// devolviera "lleno" para siempre por un motivo inesperado.
const maxScaleOut = 16

// serveNewSession atiende una petición SIN sesión previa —típicamente el
// initialize de una conversación nueva—: la coloca en una instancia con hueco, y
// si todas están llenas crea una RÉPLICA y reintenta. N sesiones concurrentes de
// la misma herramienta acaban en varias instancias, que es lo que las hace
// usables en paralelo.
//
// La respuesta se BUFEREA para poder reintentar sin habérsela mandado ya al
// cliente. Solo se buferea AQUÍ, donde la respuesta es un initialize pequeño; las
// peticiones de una sesión ya establecida (tools/call, que pueden devolver mucho
// o en streaming) siguen yendo directas por el camino pegajoso.
func (g *Gateway) serveNewSession(w http.ResponseWriter, r *http.Request, service string, tnt *scheduler.Tenant) {
	// Sin cuerpo reenviable no hay reintento posible: se sirve directo por la
	// primaria. handleProxy prepara GetBody para los POST, así que esto solo pasa
	// con métodos sin cuerpo, que no crean sesión y por tanto nunca dan el 400 de
	// tope.
	if r.GetBody == nil {
		e, err := g.Ensure(r.Context(), service)
		if err != nil {
			g.newSessionError(w, r, service, err)
			return
		}
		g.Observe(service)
		g.Begin(e)
		defer g.End(e)
		// El codigo se mira DESPUES de servir: anotar el exito por haber
		// conseguido la instancia daba por sano un servicio que no contestaba.
		// Sin sesión fijada no hay id externo que dar: si el invitado pone uno,
		// se quita, para que el cliente no acabe usando el del invitado.
		cw := &codigoVisto{ResponseWriter: &sidWriter{ResponseWriter: w}, code: http.StatusOK}
		e.Proxy().ServeHTTP(cw, r)
		if cw.code < 500 {
			g.anotarExito(service)
		}
		return
	}

	// Solo un initialize abre sesión, como en el agregador. Cualquier otra
	// petición sin sesión se sirve igual (un servidor sin estado no las usa),
	// pero si el invitado devuelve un id no se fija: cada POST suelto dejaba una
	// ruta y un dueño acuñados hasta su caducidad.
	abre := esInitialize(r)
	if abre && !g.hayHuecoSesion(tnt.Name()) {
		escribirTopeSesiones(w, tnt.Name(), g.topeSesiones())
		return
	}

	for try := 0; try < maxScaleOut; try++ {
		var e *scheduler.Instance
		var err error
		if try == 0 {
			e, err = g.PickInstance(r.Context(), service, tnt)
		} else {
			// El intento anterior chocó con el tope de una instancia: va a una
			// réplica que ya esté naciendo con hueco, o a una nueva.
			e, err = g.JoinOrScaleOut(r.Context(), service, tnt)
		}
		if err != nil {
			g.newSessionError(w, r, service, err)
			return
		}
		if try == 0 {
			g.Observe(service)
		}
		if b, berr := r.GetBody(); berr == nil {
			r.Body = b
		}
		rec := &grabadorAcotado{ResponseRecorder: httptest.NewRecorder(), max: maxProxyBody}
		g.Begin(e)
		e.Proxy().ServeHTTP(rec, r)
		g.End(e)
		if rec.excedido {
			api.HTTPError(w, fmt.Sprintf("the %q guest answered initialize with more than %d bytes", service, maxProxyBody),
				http.StatusBadGateway)
			return
		}

		// ¿El puente rechazó por tope de sesiones? Esa instancia está llena: se crea
		// otra y se reintenta. Cualquier otra respuesta (incluido otro 400) se
		// entrega tal cual al cliente.
		if rec.Code == http.StatusBadRequest && strings.Contains(rec.Body.String(), "session limit") {
			continue
		}

		// Sano si SIRVIO, no si se consiguio instancia. Un 5xx aqui ya lo anoto
		// el ErrorHandler como fallo; anotar exito tambien lo borraria.
		if rec.Code < 500 {
			g.anotarExito(service)
		}

		// Fijar la ruta de la sesión a ESTA instancia (primaria o réplica) ANTES
		// de contestar —un cliente rápido manda la siguiente petición en cuanto
		// lee la respuesta— y entregar la respuesta bufereada.
		//
		// El cliente recibe un id ACUÑADO aquí, no el del invitado: ver
		// handleProxy. Dos instancias que den el mismo id acaban en dos
		// sesiones distintas, cada una con su microVM.
		ext := ""
		if guestSID := rec.Header().Get(SessionHeader); guestSID != "" && abre {
			var berr error
			for i := 0; i < 3; i++ {
				ext = scheduler.NewSessionKey()
				if berr = g.fijarSesion(ext, guestSID, service, e, tnt.Name()); berr == nil {
					break
				}
			}
			if berr != nil {
				api.HTTPError(w, fmt.Sprintf("could not register the session for %q: %v", service, berr),
					http.StatusInternalServerError)
				return
			}
		}
		for k, vs := range rec.Header() {
			if k == SessionHeader {
				continue
			}
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		if ext != "" {
			w.Header().Set(SessionHeader, ext)
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return
	}
	api.HTTPError(w, fmt.Sprintf("could not place session for %q: all replicas full or no room on host", service),
		http.StatusServiceUnavailable)
}

// grabadorAcotado buferea la respuesta del initialize con tope. El invitado es
// hostil: sin tope, un initialize que no acaba nunca de escribir llenaba la
// memoria del gateway, porque esta respuesta se guarda entera antes de
// reenviarla (hay que ver su id de sesión y su código primero).
type grabadorAcotado struct {
	*httptest.ResponseRecorder
	max      int
	excedido bool
}

func (g *grabadorAcotado) Write(b []byte) (int, error) {
	if g.Body.Len()+len(b) > g.max {
		g.excedido = true
		return 0, errors.New("initialize response too large")
	}
	return g.ResponseRecorder.Write(b)
}

func (g *Gateway) newSessionError(w http.ResponseWriter, r *http.Request, service string, err error) {
	// Sin snapshot puede ser un enlace recién creado que la caché aún no ve.
	if strings.Contains(err.Error(), "no snapshot for service") {
		if l := g.linkRecien(r.Context(), service); l != nil {
			// El cuerpo pudo leerse en un intento anterior: se rebobina.
			if r.GetBody != nil {
				if b, gerr := r.GetBody(); gerr == nil {
					r.Body = b
				}
			}
			g.handleLinkProxy(w, r, l)
			return
		}
	}
	// La cuota de instancias del tenant es un 429 (reparto justo), no un 502: el
	// servicio no falla, es que este tenant ya tiene todas las suyas.
	if errors.Is(err, scheduler.ErrTenantInstances) {
		api.WriteError(w, http.StatusTooManyRequests, api.CodeTenantQuota, fmt.Sprintf("could not prepare %q: %v", service, err))
		return
	}
	// El tope de réplicas tampoco es un fallo del servicio: está sano y lleno.
	// Anotarlo como fallo lo marcaba roto en el meta justo cuando más se usaba,
	// y un 502 invita a pensar en el invitado. 503: que el cliente reintente.
	if errors.Is(err, scheduler.ErrMaxReplicas) {
		api.HTTPError(w, fmt.Sprintf("could not place session for %q: all replicas full (%v)", service, err),
			http.StatusServiceUnavailable)
		return
	}
	g.anotarFallo(service, err)
	api.HTTPError(w, fmt.Sprintf("could not prepare %q: %v", service, err), http.StatusBadGateway)
}

// anotarFallo guarda en el snapshot que este servicio no se pudo preparar.
//
// El caso que lo motiva: nueve servicios estuvieron 26 HORAS caídos —sus snapshots
// habían quedado irrestaurables tras reiniciar el host— mientras `kling status`
// informaba «services: ✓ 9» y la columna HEALTH decía «not probed». El fallo se
// veía en cada petición y no se guardaba en ningún sitio.
//
// Es mejor señal que un sondeo periódico y no cuesta nada: un sondeo activo
// levanta una microVM por servicio y por vuelta, y sólo mira cuando le toca;
// esto refleja lo que de verdad le pasa a quien usa el servicio, en el momento
// en que le pasa.
//
// En segundo plano y sin bloquear la respuesta al cliente: el error ya está
// decidido, y si anotarlo falla no hay nada mejor que hacer que registrarlo.
// saludCambio registra el estado nuevo y dice si difiere del último anotado.
//
// Vive aparte de anotarSalud para poder comprobarse: la decisión de escribir es
// la parte con lógica, y la escritura es un viaje al daemon dentro de una
// goroutine que un test no debería tener que montar.
//
// El estado se apunta ya (así las peticiones que llegan mientras se escribe no
// lanzan cada una su escritura), pero si la escritura falla saludFallida lo
// deshace: sin eso, un fallo al anotar con el daemon a 503 dejaba el recuerdo
// en "roto" y los fallos siguientes, con el daemon ya bien, ni se intentaban.
func (g *Gateway) saludCambio(service string, sano bool) bool {
	g.saludMu.Lock()
	defer g.saludMu.Unlock()
	if previo, hay := g.saludVista[service]; hay && previo == sano {
		return false
	}
	if g.saludVista == nil {
		g.saludVista = map[string]bool{}
	}
	g.saludVista[service] = sano
	return true
}

// saludFallida deshace lo que apuntó saludCambio cuando la escritura no llegó
// al daemon, para que la siguiente noticia del mismo estado lo reintente. Si
// entretanto el estado cambió, no toca nada: esa otra escritura manda.
func (g *Gateway) saludFallida(service string, sano bool) {
	g.saludMu.Lock()
	defer g.saludMu.Unlock()
	if previo, hay := g.saludVista[service]; hay && previo == sano {
		delete(g.saludVista, service)
	}
}

func (g *Gateway) anotarExito(service string) {
	g.anotarSalud(service, true, "")
}

func (g *Gateway) anotarFallo(service string, causa error) {
	g.anotarSalud(service, false, causa.Error())
}

// anotarSalud escribe en el meta del snapshot SOLO cuando el estado cambia.
//
// Sin esa memoria haría una escritura a disco por petición atendida, que es
// justo lo que no puede permitirse un camino caliente. Con ella, un servicio
// sano no cuesta nada y uno que se rompe (o se recupera) lo anota una vez.
//
// El recuerdo vive en memoria: tras reiniciar el gateway, la primera petición de
// cada servicio vuelve a escribir su estado. Es barato y deja el meta al día
// aunque algo lo cambiara mientras estaba parado.
func (g *Gateway) anotarSalud(service string, sano bool, causa string) {
	// El recuerdo en memoria se actualiza SIEMPRE, haya daemon o no: es lo que
	// evita una escritura por peticion, y no depende de poder persistir.
	if !g.saludCambio(service, sano) {
		return
	}
	// Lo que si depende del daemon es escribirlo en el meta. Sin cliente no hay
	// donde, y la goroutine de abajo desreferenciaria un nulo — que, por ser una
	// goroutine, se llevaria el PROCESO entero y no solo esta anotacion.
	if g.Client() == nil {
		return
	}
	go func() {
		panico.Contener("gateway.anotarSalud", func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := mcp.SetHealth(ctx, g.Client(), service, sano, causa); err != nil {
				g.saludFallida(service, sano)
				log.Printf("%s: couldn't record its health in the snapshot (will retry on the next request): %v", service, err)
			}
		})
	}()
}

// trEnlaces es el transporte hacia los servidores enlazados. El por defecto
// solo guarda 2 conexiones ociosas por host: con más clientes a la vez, casi
// cada petición abría una nueva.
var trEnlaces = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 32
	return t
}()

// handleLinkProxy reenvía la petición HTTP al servidor MCP externo.
//
// El enlace expone la URL completa de su servidor (p. ej. http://host:8080/mcp).
// El cliente, en cambio, pidió `/mcp/<servicio>/...` y ya le quitamos el prefijo
// en el llamador, así que r.URL.Path empieza por `/mcp`. Para que el proxy no
// concatene dos veces la ruta, se elimina el sufijo `/mcp` de la URL del enlace
// antes de construir el destino.
func (g *Gateway) handleLinkProxy(w http.ResponseWriter, r *http.Request, l *mcp.Link) {
	base := strings.TrimSuffix(l.URL, "/mcp")
	target, err := url.Parse(base)
	if err != nil {
		api.HTTPError(w, fmt.Sprintf("invalid link URL: %v", err), http.StatusInternalServerError)
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = trEnlaces
	proxy.BufferPool = scheduler.ProxyBuffers
	// El destino es una URL de TERCEROS, puesta con `kling mcp link`. Mandarle el
	// token del gateway seria filtrar la credencial de todo el sistema a un host
	// que no controlamos.
	scheduler.WithoutGatewayCredential(proxy)
	// Tampoco decide adónde va el cliente ni qué credenciales le pide: sus
	// redirecciones salen como 502 y sus cabeceras pasan por la lista blanca.
	scheduler.FilterUpstreamResponse(proxy)
	proxy.ServeHTTP(w, r)
}

// trunc acorta cadenas para los registros de diagnóstico.
func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// codigoVisto recuerda el codigo con el que se respondio, para poder decidir la
// salud por el RESULTADO. httptest.NewRecorder no vale en el camino sin cuerpo
// reenviable: ahi se sirve directo al cliente, sin bufferear.
type codigoVisto struct {
	http.ResponseWriter
	code int
}

func (c *codigoVisto) WriteHeader(code int) {
	c.code = code
	c.ResponseWriter.WriteHeader(code)
}

// Flush hace falta para el streaming (SSE): sin reenviarlo, envolver el
// ResponseWriter dejaria las respuestas en el buffer hasta cerrar.
func (c *codigoVisto) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// newSessionID genera el identificador de una sesión del agregador.
func newSessionID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// maxEnlacesViejos es cuánto se usa la última lista de enlaces si el daemon no
// contesta.
const maxEnlacesViejos = 5 * time.Minute

// links devuelve los servidores externos registrados, cacheados brevemente: el
// agregador los consulta en cada resolución de servicio.
func (g *Gateway) links(ctx context.Context) []*mcp.Link { return g.linksCon(ctx, false) }

// linksCon es links; forzar relee aunque la caché esté fresca, salvo que se
// haya leído hace menos de 100 ms (para que una ráfaga de peticiones a un
// servicio inexistente no se convierta en una ráfaga contra el daemon). No más:
// con un segundo, enlazar un servicio y usarlo acto seguido seguía fallando.
func (g *Gateway) linksCon(ctx context.Context, forzar bool) []*mcp.Link {
	g.linkMu.RLock()
	edad := time.Since(g.linkAt)
	if edad < 30*time.Second && (!forzar || edad < 100*time.Millisecond) {
		out := g.linkCache
		g.linkMu.RUnlock()
		return out
	}
	g.linkMu.RUnlock()

	ls, err := mcp.Links(ctx, g.Client())
	g.linkMu.Lock()
	defer g.linkMu.Unlock()
	if err != nil {
		// Se sigue un rato con la última lista: con nil, un fallo suelto del
		// daemon hacía desaparecer los servicios enlazados, que no dependen de
		// él. Con tope, para no servir sin fin un enlace que ya se borró.
		if time.Since(g.linkAt) < maxEnlacesViejos {
			return g.linkCache
		}
		return nil
	}
	g.linkCache, g.linkAt = ls, time.Now()
	return ls
}

// linkFor busca el enlace que sirve a un servicio, o nil si lo sirve una microVM.
func (g *Gateway) linkFor(ctx context.Context, service string) *mcp.Link {
	return buscarLink(g.links(ctx), service)
}

// linkRecien relee los enlaces aunque la caché esté fresca y busca ahí el
// servicio. Se usa SOLO cuando el servicio no tiene snapshot, justo antes de
// contestar que no existe: un `kling mcp link` recién hecho no existía para el
// gateway durante los 30 s de caché, y la primera petición acababa en "no
// snapshot for service" (lo encontró el e2e de la extensión). Llamarlo en cada
// fallo de caché costaría una lectura del store por cada petición a un
// servicio en microVM, que nunca está entre los enlaces.
func (g *Gateway) linkRecien(ctx context.Context, service string) *mcp.Link {
	return buscarLink(g.linksCon(ctx, true), service)
}

func buscarLink(ls []*mcp.Link, service string) *mcp.Link {
	for _, l := range ls {
		if l.Service() == service || l.Name == service {
			return l
		}
	}
	return nil
}

// defaultMaxSesiones es el tope de sesiones por tenant si no se fija otro.
// Holgado para muchos agentes del mismo tenant a la vez.
const defaultMaxSesiones = 256

// errTopeSesiones: el tenant ya tiene MaxSesiones sesiones acuñadas.
var errTopeSesiones = errors.New("too many open MCP sessions for this tenant; close some (DELETE) or let them expire")

func (g *Gateway) topeSesiones() int {
	if g.MaxSesiones > 0 {
		return g.MaxSesiones
	}
	return defaultMaxSesiones
}

// sesionesDirectas cuenta las sesiones directas y aisladas vivas del tenant.
// PeekRoute y no Route: contar no es usar, y no debe alargarles la vida.
func (g *Gateway) sesionesDirectas(tenant string) int {
	n := 0
	g.duenos.Range(func(k, v any) bool {
		if v.(string) == tenant && g.PeekRoute(k.(string)) != nil {
			n++
		}
		return true
	})
	return n
}

// hayHuecoSesion dice si el tenant puede abrir otra sesión. Se mira antes de
// pasarle el initialize al invitado, así que dos initialize a la vez pueden
// pasar los dos con un hueco: el exceso lo acota la cuota de peticiones en
// vuelo del tenant, no crece sin medida.
func (g *Gateway) hayHuecoSesion(tenant string) bool {
	return g.sesionesDirectas(tenant)+g.agg.deTenant(tenant) < g.topeSesiones()
}

func escribirTopeSesiones(w http.ResponseWriter, tenant string, tope int) {
	api.WriteError(w, http.StatusTooManyRequests, api.CodeTenantQuota,
		fmt.Sprintf("tenant %q already has %d MCP sessions open: %v", tenant, tope, errTopeSesiones))
}

// esInitialize dice si el cuerpo es un initialize de JSON-RPC (no un lote:
// initialize no puede ir en uno).
func esInitialize(r *http.Request) bool {
	if r.GetBody == nil {
		return false
	}
	b, err := r.GetBody()
	if err != nil {
		return false
	}
	defer b.Close()
	var req struct {
		Method string `json:"method"`
	}
	return json.NewDecoder(b).Decode(&req) == nil && req.Method == "initialize"
}

// fijarSesion fija la ruta de una sesión nueva y apunta qué tenant la abrió.
func (g *Gateway) fijarSesion(key, guestSID, service string, e *scheduler.Instance, tenant string) error {
	if err := g.BindGuest(key, guestSID, service, e); err != nil {
		return err
	}
	g.duenos.Store(key, tenant)
	return nil
}

// esDe dice si la sesión key la abrió el tenant. Una clave sin dueño apuntado
// no es de nadie: falla cerrado.
func (g *Gateway) esDe(key, tenant string) bool {
	v, ok := g.duenos.Load(key)
	return ok && v.(string) == tenant
}

// podarDuenos olvida los dueños de sesiones cuya ruta ya no existe (Forget,
// caducidad, máquina destruida).
func (g *Gateway) podarDuenos() {
	g.duenos.Range(func(k, _ any) bool {
		// PeekRoute y no Route: mirar no es usar. Con Route, cada tick
		// refrescaba la sesión y su instancia, y ninguna caducaba.
		if g.PeekRoute(k.(string)) == nil {
			g.duenos.Delete(k)
		}
		return true
	})
}
