package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/juan52878911/kindling/ext/mcp/internal/mcp"
	"github.com/juan52878911/kindling/pkg/api"
	"github.com/juan52878911/kindling/pkg/scheduler"
)

// AggregatePath es el servicio virtual que reúne a todos los demás.
const AggregatePath = "_all"

// EL PROBLEMA DEL CONTEXTO.
//
// Un cliente MCP carga las definiciones de TODAS las herramientas al conectarse.
// Con veinte servicios de diez herramientas son doscientos esquemas JSON en el
// contexto del modelo antes de que empiece a trabajar — decenas de miles de
// tokens gastados en describir herramientas que quizá no use.
//
// Este agregador expone en su lugar CUATRO meta-herramientas. El modelo busca lo
// que necesita, pide el esquema de lo que va a usar, y llama. El coste fijo pasa
// de doscientas definiciones a cuatro.
//
// Para clientes que prefieran el catálogo entero está `mode=expand`, que aplana
// todas las herramientas con nombres `servicio.herramienta`.
type mode string

const (
	modeProxy  mode = "proxy"  // meta-herramientas (por defecto)
	modeExpand mode = "expand" // catálogo completo aplanado
)

// aggregator implementa un servidor MCP que enruta a los demás.
type aggregator struct {
	gw        *Gateway
	cat       *catalog
	ephemeral bool // una microVM por acción, que muere al terminar

	mu       sync.Mutex
	sessions map[string]*aggSession

	// snapOf cachea servicio -> snapshot. Está en el camino caliente del modo
	// efímero y solo cambia al importar un servicio.
	snapMu   sync.RWMutex
	snapOf   map[string]string
	stateful map[string]bool

	// vida: máquina -> última vez que el daemon la dio por viva. Una
	// conversación vuelve a la instancia donde tiene sesión sin pasar por
	// Ensure, y con ello se saltaba su comprobación de vida: si la máquina
	// moría por debajo, cada tools/call fallaba hasta que el latido del TTL la
	// sacaba (o nunca, sin renew). Se confirma con el daemon como mucho una vez
	// cada vidaTTL por máquina, no en cada llamada.
	vidaMu  sync.Mutex
	vida    map[string]time.Time
	vidaTTL time.Duration
}

// sessionLock devuelve el candado de creación de sesión de la conversación s
// con un servicio: N llamadas concurrentes de la MISMA conversación no abren N
// sesiones en el invitado, y las de otras conversaciones no esperan por ella.
// Vive en la conversación, así que se va con ella.
func (a *aggregator) sessionLock(s *aggSession, service string) *sync.Mutex {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s.initLocks == nil {
		s.initLocks = map[string]*sync.Mutex{}
	}
	l := s.initLocks[service]
	if l == nil {
		l = &sync.Mutex{}
		s.initLocks[service] = l
	}
	return l
}

type aggSession struct {
	id string
	// tenant es el nombre del tenant que abrió la conversación: solo él puede
	// usarla o cerrarla con su id.
	tenant string
	// services se lee con serviciosDe donde la sesión pueda ser la sombra de un
	// router: esa crece durante la conversación (ver routerAgg.subSession).
	services []string
	mode     mode
	// Sesiones abiertas contra los servicios de detrás: se reutilizan para que
	// el estado de una conversación sobreviva entre llamadas. La clave es
	// servicio + máquina para las microVMs (ver forward) y el servicio a secas
	// para los enlaces externos.
	backing map[string]string
	// aisladas son los servicios aislados en los que esta conversación ya
	// tiene (o tuvo) su microVM. Se toca con a.mu.
	aisladas map[string]bool
	// initLocks: candados de creación de sesión por servicio (sessionLock).
	// Se tocan con a.mu.
	initLocks map[string]*sync.Mutex
	lastUse   time.Time

	// lastQuery es la última búsqueda de find_tools: sirve para atribuir el
	// acierto a la herramienta que acabe usándose.
	lastQuery string
}

func (a *aggregator) serviciosDe(s *aggSession) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return s.services
}

func newAggregator(gw *Gateway, ephemeral bool) *aggregator {
	return &aggregator{
		gw: gw, cat: newCatalog(gw, 10*time.Minute),
		ephemeral: ephemeral, sessions: map[string]*aggSession{},
		snapOf: map[string]string{}, stateful: map[string]bool{},
		vida: map[string]time.Time{}, vidaTTL: 15 * time.Second,
	}
}

// handleAggregate atiende el endpoint virtual /mcp/_all.
func (g *Gateway) handleAggregate(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		g.agg.drop(r.Context(), r.Header.Get(SessionHeader), scheduler.TenantFrom(r.Context()).Name())
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		api.HTTPError(w, "only POST and DELETE", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	// Con tope, como el resto de cuerpos del gateway: sin él un cliente podía
	// mandar un JSON sin fin y tumbar al gateway compartido por memoria.
	r.Body = http.MaxBytesReader(w, r.Body, maxProxyBody)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		api.HTTPError(w, "invalid JSON", http.StatusBadRequest)
		return
	}

	// Un solo GET /snapshots por petición, por muchos servicios que toque
	// (ver listados.go).
	ctx := conMemoListados(r.Context())
	// Una notificación sin sesión no abre conversación: nadie volverá con un id
	// que nunca recibió, y acuñarla solo dejaba basura hasta el segador.
	notificacion := len(req.ID) == 0 || string(req.ID) == "null"
	if notificacion && r.Header.Get(SessionHeader) == "" {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	// Solo el initialize abre conversación. Cualquier otra petición sin sesión
	// dejaba una acuñada por cada POST, que nadie iba a usar y que ocupaba
	// memoria hasta el segador. Streamable HTTP pide 400 en ese caso.
	if r.Header.Get(SessionHeader) == "" && req.Method != "initialize" {
		api.HTTPError(w, "no MCP session: start one with initialize", http.StatusBadRequest)
		return
	}
	// La misma cuota de peticiones en vuelo que /mcp/<servicio>. Este es el
	// camino de los clientes reales (call_tool), y sin ella un tenant con
	// MaxInflight no tenía tope aquí.
	tnt := scheduler.TenantFrom(ctx)
	if !g.TenantBegin(tnt) {
		escribirCuotaTenant(w, tnt)
		return
	}
	defer g.TenantEnd(tnt)
	s, created, err := g.agg.session(ctx, r)
	if errors.Is(err, errSesionDesconocida) {
		api.HTTPError(w, err.Error(), http.StatusNotFound)
		return
	}
	if errors.Is(err, errTopeSesiones) {
		escribirTopeSesiones(w, tnt.Name(), g.topeSesiones())
		return
	}
	if err != nil {
		writeRPCError(w, req.ID, -32000, err.Error())
		return
	}
	if created {
		w.Header().Set(SessionHeader, s.id)
	}
	// Notificación: sin id, sin respuesta.
	if notificacion {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	result, rpcErr := g.agg.dispatch(ctx, s, req.Method, req.Params)
	if rpcErr != nil {
		writeRPCError(w, req.ID, rpcErr.code, rpcErr.msg)
		return
	}
	writeRPCResult(w, req.ID, result)
}

type rpcFault struct {
	code int
	msg  string
}

func (a *aggregator) dispatch(ctx context.Context, s *aggSession, method string, params json.RawMessage) (any, *rpcFault) {
	switch method {
	case "initialize":
		return map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{
				"name":    "kindling",
				"version": "1.0.0",
			},
			"instructions": a.instructions(ctx, s),
		}, nil

	case "ping":
		return map[string]any{}, nil

	case "tools/list":
		return a.listTools(ctx, s)

	case "tools/call":
		return a.callTool(ctx, s, params)

	default:
		return nil, &rpcFault{-32601, "unsupported method: " + method}
	}
}

// instructions incluye el INVENTARIO COMPLETO de nombres.
//
// Los nombres son baratos (27 herramientas ocupan ~100 tokens); lo caro son los
// esquemas de argumentos. Poniéndolos aquí, el modelo sabe qué hay disponible
// desde el primer momento y se ahorra una llamada de descubrimiento: pasa
// directamente a describe_tool o a call_tool.
func (a *aggregator) instructions(ctx context.Context, s *aggSession) string {
	if s.mode == modeExpand {
		return "Tools from several MCP servers, with service.tool names."
	}

	var b strings.Builder
	b.WriteString("Available tools, grouped by service:\n\n")

	tools, errs := a.cat.all(ctx, s.services)
	external := a.cat.externalSet(ctx)
	bySvc := map[string][]string{}
	var order []string
	for _, t := range tools {
		if _, seen := bySvc[t.Service]; !seen {
			order = append(order, t.Service)
		}
		bySvc[t.Service] = append(bySvc[t.Service], t.Name)
	}
	for _, svc := range order {
		mark := ""
		if external[svc] {
			mark = " (external)"
		}
		if a.ephemeral && a.isStateful(ctx, svc) {
			mark += " [remembers between calls]"
		}
		fmt.Fprintf(&b, "%s%s: %s\n", svc, mark, strings.Join(bySvc[svc], ", "))
	}
	// Los que no contestaron se nombran. Omitirlos presentaba un catalogo
	// incompleto como si fuera el catalogo entero.
	if len(errs) > 0 {
		var caidos []string
		for svc := range errs {
			caidos = append(caidos, svc)
		}
		sort.Strings(caidos)
		fmt.Fprintf(&b, "\nNot listed right now (they did not answer): %s\n",
			strings.Join(caidos, ", "))
	}

	b.WriteString("\nCall them with call_tool and the full service.tool name " +
		"(e.g. filesystem.read_text_file). If you don't know its arguments, ask " +
		"describe_tool first. find_tools is for searching by keyword.")

	// Aviso explícito para los servidores externos: mezclarlos en una misma lista
	// con los snapshots sin marcar hacía creer al modelo que `/mcp/engram` o
	// `engram.*` iban a levantar una microVM, y al fallar devolvía un
	// "no hay snapshot" que no le decía nada.
	if len(external) > 0 {
		b.WriteString("\n\nServices marked (external) do not run in a microVM: " +
			"they live wherever their owner hosts them and kindling only routes to them. " +
			"They are called the same way as the rest, with `call_tool service.tool`, " +
			"or directly at their `/mcp/<service>` endpoint.")
	}

	if a.ephemeral {
		b.WriteString("\n\nEach call runs in an isolated machine that is destroyed when " +
			"it finishes, so tools marked stateless do NOT remember anything between calls.")
	}
	return b.String()
}

// ── modo proxy: cuatro meta-herramientas ──────────────────────────────────────

func (a *aggregator) metaTools() []map[string]any { return metaToolsList() }

// metaToolsList es una función de paquete (no un método) para que Router pueda
// ofrecer las mismas tres meta-herramientas en /mcp/_all sin necesitar un
// *aggregator de ningún host en particular.
func metaToolsList() []map[string]any {
	// Tres, no cuatro: el inventario va en las instrucciones del initialize, así
	// que `list_services` sobraba y obligaba a una llamada de más.
	return []map[string]any{
		{
			"name": "find_tools",
			"description": "Search for tools by keyword across every service. Returns names " +
				"and descriptions, WITHOUT the argument schemas, to save context.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":   map[string]any{"type": "string", "description": "what you need to do"},
					"service": map[string]any{"type": "string", "description": "limit to one service (optional)"},
				},
				"required": []string{"query"},
			},
		},
		{
			"name": "describe_tool",
			"description": "Returns the full argument schema of a tool. " +
				"Use it before call_tool if you don't know its parameters.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string", "description": "service.tool name"},
				},
				"required": []string{"name"},
			},
		},
		{
			"name":        "call_tool",
			"description": "Executes a tool from any service.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name":      map[string]any{"type": "string", "description": "service.tool name"},
					"arguments": map[string]any{"type": "object", "description": "the tool's arguments"},
				},
				"required": []string{"name"},
			},
		},
	}
}

func (a *aggregator) listTools(ctx context.Context, s *aggSession) (any, *rpcFault) {
	if s.mode == modeProxy {
		return map[string]any{"tools": a.metaTools()}, nil
	}

	// modeExpand: catálogo completo aplanado.
	tools, errs := a.cat.all(ctx, s.services)
	out := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		schema := t.Schema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, map[string]any{
			"name":        t.Qualified,
			"description": fmt.Sprintf("[%s] %s", t.Service, t.Description),
			"inputSchema": schema,
		})
	}
	res := map[string]any{"tools": out}
	if len(errs) > 0 {
		res["_errors"] = errs
	}
	return res, nil
}

func (a *aggregator) callTool(ctx context.Context, s *aggSession, params json.RawMessage) (any, *rpcFault) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	_ = json.Unmarshal(params, &p)

	if s.mode == modeProxy {
		switch p.Name {
		case "list_services":
			return a.doListServices(ctx, s)
		case "find_tools":
			return a.doFindTools(ctx, s, p.Arguments)
		case "describe_tool":
			return a.doDescribeTool(ctx, s, p.Arguments)
		case "call_tool":
			var inner struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			_ = json.Unmarshal(p.Arguments, &inner)
			res, fault := a.forward(ctx, s, inner.Name, inner.Arguments)
			if fault == nil && a.gw.mem != nil {
				a.mu.Lock()
				q := s.lastQuery
				a.mu.Unlock()
				a.gw.mem.Record(ctx, q, inner.Name)
			}
			return res, fault
		default:
			// Un nombre cualificado directo también vale: si el modelo ya lo sabe,
			// no tiene sentido obligarle a envolverlo en call_tool.
			if strings.Contains(p.Name, ".") {
				return a.forward(ctx, s, p.Name, p.Arguments)
			}
			return nil, &rpcFault{-32602, "unknown tool: " + p.Name}
		}
	}
	return a.forward(ctx, s, p.Name, p.Arguments)
}

func textResult(s string) map[string]any {
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": s}}}
}

func (a *aggregator) doListServices(ctx context.Context, s *aggSession) (any, *rpcFault) {
	var sb strings.Builder
	for _, svc := range s.services {
		tools, err := a.cat.toolsOf(ctx, svc)
		if err != nil {
			fmt.Fprintf(&sb, "%-20s (unavailable: %v)\n", svc, err)
			continue
		}
		names := make([]string, 0, len(tools))
		for _, t := range tools {
			names = append(names, t.Name)
		}
		fmt.Fprintf(&sb, "%-20s %d tool(s): %s\n", svc, len(tools), strings.Join(names, ", "))
	}
	if sb.Len() == 0 {
		return textResult("No services available."), nil
	}
	return textResult(sb.String()), nil
}

func (a *aggregator) doFindTools(ctx context.Context, s *aggSession, args json.RawMessage) (any, *rpcFault) {
	var p struct {
		Query   string `json:"query"`
		Service string `json:"service"`
	}
	_ = json.Unmarshal(args, &p)

	services := s.services
	if p.Service != "" {
		if !contains(services, p.Service) {
			return nil, &rpcFault{-32602, "service not available: " + p.Service}
		}
		services = []string{p.Service}
	}

	tools, errs := a.cat.all(ctx, services)
	// Los términos se expanden con sinónimos: el modelo pregunta en el idioma
	// del usuario y las herramientas se describen en inglés.
	terms := expandTerms(p.Query)

	type scored struct {
		t Tool
		n int
	}
	var hits []scored
	for _, t := range tools {
		n := 0
		for _, term := range terms {
			if strings.Contains(t.haystack, term) {
				n++
			}
		}
		if n > 0 {
			hits = append(hits, scored{t, n})
		}
	}
	// Sin coincidencias se devuelve todo: es mejor que el modelo vea el catálogo
	// compacto a que concluya que no hay herramientas.
	if len(hits) == 0 {
		for _, t := range tools {
			hits = append(hits, scored{t, 0})
		}
	}
	// Y si NO HAY NADA que devolver porque los servicios no contestaron, hay que
	// decirlo. Descartar el mapa de errores hacia que un catalogo vacio por
	// fallo fuera indistinguible de uno vacio de verdad: el modelo concluia "no
	// hay herramientas" y dejaba de intentarlo, sin que nada indicara que el
	// problema era de conexion.
	if len(hits) == 0 && len(errs) > 0 {
		var caidos []string
		for svc := range errs {
			caidos = append(caidos, svc)
		}
		sort.Strings(caidos)
		return nil, &rpcFault{-32000, fmt.Sprintf(
			"no tools could be listed: %d service(s) did not answer (%s). "+
				"This is not an empty catalog, it is a failure to reach them",
			len(caidos), strings.Join(caidos, ", "))}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].n != hits[j].n {
			return hits[i].n > hits[j].n
		}
		return hits[i].t.Qualified < hits[j].t.Qualified
	})

	// Si la memoria está activa, lo que ya funcionó antes va primero.
	if a.gw.mem != nil {
		ordered := make([]Tool, 0, len(hits))
		for _, h := range hits {
			ordered = append(ordered, h.t)
		}
		ordered = a.gw.mem.Rank(p.Query, ordered)
		hits = hits[:0]
		for _, t := range ordered {
			hits = append(hits, scored{t, 0})
		}
	}

	// La consulta se recuerda para poder anotar qué herramienta la resolvió.
	a.mu.Lock()
	s.lastQuery = p.Query
	a.mu.Unlock()

	var sb strings.Builder
	for i, h := range hits {
		if i >= 25 {
			fmt.Fprintf(&sb, "... and %d more; narrow your search\n", len(hits)-i)
			break
		}
		fmt.Fprintf(&sb, "%-28s %s\n", h.t.Qualified, h.t.Description)
	}
	sb.WriteString("\nUse describe_tool to see the arguments, or call_tool to run it.")
	return textResult(sb.String()), nil
}

func (a *aggregator) doDescribeTool(ctx context.Context, s *aggSession, args json.RawMessage) (any, *rpcFault) {
	var p struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(args, &p)

	t, fault := a.lookup(ctx, s, p.Name)
	if fault != nil {
		return nil, fault
	}
	schema := "{}"
	if len(t.Schema) > 0 {
		schema = string(t.Schema)
	}
	return textResult(fmt.Sprintf("%s\n\n%s\n\nArguments:\n%s",
		t.Qualified, t.Description, schema)), nil
}

func (a *aggregator) lookup(ctx context.Context, s *aggSession, name string) (*Tool, *rpcFault) {
	service, tool, ok := strings.Cut(name, ".")
	if !ok {
		return nil, &rpcFault{-32602, "use the qualified name service.tool, not " + name}
	}
	if !contains(a.serviciosDe(s), service) {
		return nil, &rpcFault{-32602, "service not available: " + service}
	}
	tools, err := a.cat.toolsOf(ctx, service)
	if err != nil {
		return nil, &rpcFault{-32000, err.Error()}
	}
	for i := range tools {
		if tools[i].Name == tool {
			return &tools[i], nil
		}
	}
	return nil, &rpcFault{-32602, "no such tool: " + name}
}

// forward ejecuta la llamada contra el servicio real.
func (a *aggregator) forward(ctx context.Context, s *aggSession, name string, args json.RawMessage) (any, *rpcFault) {
	t, fault := a.lookup(ctx, s, name)
	if fault != nil {
		return nil, fault
	}

	// Antes de nada, reparar los tipos que el cliente pudiera haber estropeado.
	// Se hace aquí, con el esquema declarado por la herramienta a mano.
	// El aviso no lleva los argumentos: pueden traer secretos o datos del
	// usuario, y el log del gateway lo lee quien opera el host, no el dueño de
	// la conversación. Basta con saber qué herramienta y cuánto ocupaban.
	before := len(args)
	reparados := coerceArgs(args, t.Schema)
	if !bytes.Equal(reparados, args) {
		log.Printf("%s: argument types repaired (%d -> %d bytes)", t.Qualified, before, len(reparados))
	}
	args = reparados

	// Servidor externo enlazado: no hay microVM que despertar, se enruta y ya.
	// Es la vía para traer un servicio de memoria propio sin que kindling tenga
	// que implementar almacenamiento.
	if l := a.gw.linkFor(ctx, t.Service); l != nil {
		return a.callLink(ctx, s, l, t, args)
	}

	// A partir de aquí la llamada despierta una microVM: se cuenta para el
	// prewarm por popularidad, como en handleProxy. Sin esto los servicios que
	// solo se usan por call_tool parecían fríos y su fondo se precalentaba el
	// último.
	a.gw.Observe(t.Service)

	// Modo efímero: la acción se ejecuta en una microVM propia que muere después.
	//
	// Salvo que el servicio esté marcado como stateful: destruir su máquina se
	// llevaría por delante lo que acumula —un grafo de conocimiento, una cadena
	// de razonamiento— y cada llamada empezaría de cero. Esos van por la ruta
	// persistente, que congela la instancia al quedar ociosa en vez de matarla.
	if a.ephemeral && !a.isStateful(ctx, t.Service) {
		return a.callEphemeral(ctx, t, args)
	}

	tEnsure := time.Now()
	var e *scheduler.Instance
	aislado, err := a.gw.aislado(ctx, t.Service)
	if err != nil {
		return nil, &rpcFault{-32000, err.Error()}
	}
	if aislado {
		// Servicio que aísla cada sesión: esta conversación del agregador
		// tiene SU microVM del servicio, la misma en cada llamada. El resto
		// del camino (sesión del invitado por máquina) no cambia.
		//
		// Solo se crea la PRIMERA vez. Si la conversación ya tuvo máquina y
		// ya no está (caducó, o se la llevó el recolector del daemon), crear
		// otra le daría un disco vacío como si fuera el suyo: se dice, igual
		// que el 404 del camino directo.
		a.mu.Lock()
		yaTenia := s.aisladas[t.Service]
		a.mu.Unlock()
		e, err = a.gw.IsolatedSession(ctx, t.Service, claveAislada(s.id, t.Service),
			scheduler.TenantFrom(ctx), !yaTenia)
		if yaTenia && (errors.Is(err, scheduler.ErrNoSuchSession) || errors.Is(err, scheduler.ErrSessionLost)) {
			return nil, &rpcFault{-32000, fmt.Sprintf("%s: this conversation's isolated machine is gone "+
				"(expired or removed) and with it what the tool had written; start a new conversation", t.Service)}
		}
		if err == nil {
			a.mu.Lock()
			if s.aisladas == nil {
				s.aisladas = map[string]bool{}
			}
			s.aisladas[t.Service] = true
			a.mu.Unlock()
		}
	} else if r := a.instanciaRespaldada(ctx, s, t.Service); r != nil {
		// La conversación ya tiene sesión en una instancia viva del servicio
		// (la primaria o una réplica a la que escaló): se vuelve a ESA. Partir
		// siempre de la primaria hacía que, con la primaria llena, cada
		// tools/call creara otra réplica y la conversación perdiera el estado
		// de su proceso MCP.
		e = r
	} else {
		e, err = a.gw.Ensure(ctx, t.Service)
	}
	if err != nil {
		return nil, &rpcFault{-32000, err.Error()}
	}
	// Contar la llamada como trabajo en vuelo, igual que handleProxy. Sin esto,
	// el agregador —que es el camino que usan los clientes reales con call_tool—
	// quedaba fuera de la protección: evictLRU y el segador podían congelar la
	// instancia en plena llamada, y un scan de dos minutos moría con un timeout
	// que parecía un fallo de la herramienta.
	a.gw.Begin(e)
	defer func() { a.gw.End(e) }() // e puede cambiar: ver el scale-out de abajo
	dEnsure := time.Since(tEnsure)
	// e.Addr resuelve el reenvío de macOS; en Linux es e.IP()+puerto de siempre.
	base := "http://" + e.Addr(GuestPort)

	// Una sesión por servicio y por conversación: el estado del servidor MCP debe
	// persistir entre llamadas del mismo cliente.
	//
	// La creación va bajo candado por servicio. Sin él, N llamadas concurrentes
	// que llegan antes de existir la sesión crean N sesiones, y cada sesión lanza
	// un proceso del servidor MCP dentro de la microVM: ocho peticiones paralelas
	// arrancaban ocho procesos de node en 384 MiB y la máquina se ahogaba.
	//
	// La sesión del invitado se guarda POR INSTANCIA, no solo por servicio. Un
	// id de sesión solo significa algo dentro del proceso que lo dio: si la
	// primaria cambia (congelada y reconstruida, otra máquina del mismo
	// snapshot), mandarle el id de la anterior podía caer en la sesión de OTRO
	// cliente de la nueva, porque réplicas restauradas del mismo snapshot
	// llegaron a repartir ids idénticos. Con la máquina en la clave, una
	// instancia nueva siempre recibe un initialize propio.
	//
	// El candado es de la conversación y el servicio, no del servicio entero:
	// con uno por servicio, un initialize lento (node en frío, un invitado que
	// no contesta) paraba todas las llamadas a ese servicio de todas las
	// conversaciones y tenants, aunque ya tuvieran su sesión. Y una
	// conversación que ya tiene sesión ni lo toma.
	bkey := t.Service + "\x00" + e.MachineID()
	initLock := a.sessionLock(s, t.Service)
	a.mu.Lock()
	sid := s.backing[bkey]
	a.mu.Unlock()
	bloqueado := false
	if sid == "" {
		initLock.Lock()
		bloqueado = true
		a.mu.Lock()
		sid = s.backing[bkey]
		a.mu.Unlock()
		if sid == "" && !aislado {
			// Otra llamada de la conversación pudo abrir sesión en una réplica
			// mientras esperábamos el candado: se usa esa en vez de escalar otra.
			if r := a.instanciaRespaldada(ctx, s, t.Service); r != nil && r != e {
				a.gw.Begin(r)
				a.gw.End(e)
				e, base = r, "http://"+r.Addr(GuestPort)
				bkey = t.Service + "\x00" + e.MachineID()
				a.mu.Lock()
				sid = s.backing[bkey]
				a.mu.Unlock()
			}
		}
	}
	if sid == "" {
		newSid, ierr := mcpInit(ctx, base)
		if errors.Is(ierr, errSessionLimit) && !aislado {
			// La primaria está llena (sesiones directas, u otras conversaciones
			// del agregador): como en el initialize directo, una réplica con
			// hueco, la que ya esté naciendo si la hay.
			e2, serr := a.gw.JoinOrScaleOut(ctx, t.Service, scheduler.TenantFrom(ctx))
			if serr != nil {
				log.Printf("%s: primary full and no replica for the aggregator: %v", t.Service, serr)
			}
			if serr == nil {
				a.gw.Begin(e2)
				a.gw.End(e)
				e, base = e2, "http://"+e2.Addr(GuestPort)
				bkey = t.Service + "\x00" + e.MachineID()
				a.mu.Lock()
				sid = s.backing[bkey]
				a.mu.Unlock()
				newSid, ierr = sid, nil
				if sid == "" {
					newSid, ierr = mcpInit(ctx, base)
				}
			}
		}
		if ierr != nil {
			initLock.Unlock()
			return nil, &rpcFault{-32000, fmt.Sprintf("%s: %v", t.Service, ierr)}
		}
		sid = newSid
		a.mu.Lock()
		s.backing[bkey] = sid
		a.mu.Unlock()
	}
	if bloqueado {
		initLock.Unlock()
	}
	dLock := time.Since(tEnsure) - dEnsure
	tCall := time.Now()

	call := func(sid string) (json.RawMessage, error) {
		if len(args) == 0 {
			args = json.RawMessage("{}")
		}
		// nextRPCID() y no un id fijo. Con "id":10 quemado, dos call_tool
		// concurrentes de la MISMA sesión compartían entrada en la tabla de
		// pendientes del puente: la segunda pisaba a la primera, que se quedaba
		// esperando una respuesta ya entregada a otro. Era el único sitio del
		// gateway que aún lo hacía.
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`,
			nextRPCID(), t.Name, args)
		return mcpCall(ctx, base, sid, body)
	}

	raw, err := call(sid)
	if err != nil && !errors.Is(err, errStaleSession) {
		// Error de transporte o HTTP: no se reintenta (la llamada pudo
		// ejecutarse), pero la vida de la máquina se vuelve a mirar en la
		// siguiente en vez de fiarse de la última confirmación.
		a.olvidarVida(e.MachineID())
		return nil, &rpcFault{-32000, fmt.Sprintf("%s: %v", t.Service, err)}
	}
	if d := time.Since(tCall); d > 2*time.Second || dEnsure > time.Second || dLock > time.Second {
		log.Printf("slow %s: ensure=%s lock=%s call=%s",
			t.Qualified, dEnsure.Round(time.Millisecond), dLock.Round(time.Millisecond),
			d.Round(time.Millisecond))
	}
	// SOLO se rehace el handshake si el puente dijo que no conoce la sesión. Un
	// timeout NO es eso: reintentarlo re-ejecutaría un tools/call que quizá ya
	// escribió en un volumen o guardó en memoria. Antes cualquier error entraba
	// aquí, y una herramienta lenta se ejecutaba dos veces en silencio.
	if errors.Is(err, errStaleSession) {
		initLock.Lock()
		a.mu.Lock()
		cur := s.backing[bkey]
		a.mu.Unlock()
		if cur == sid { // nadie la rehízo mientras esperábamos
			newSid, ierr := mcpInit(ctx, base)
			if ierr != nil {
				// Sin la sesión caducada: la siguiente llamada abre una por el
				// camino normal, que sabe ir a una réplica si esta está llena.
				a.mu.Lock()
				delete(s.backing, bkey)
				a.mu.Unlock()
				initLock.Unlock()
				return nil, &rpcFault{-32000, fmt.Sprintf("%s: %v", t.Service, ierr)}
			}
			cur = newSid
			a.mu.Lock()
			s.backing[bkey] = cur
			a.mu.Unlock()
		}
		initLock.Unlock()
		if raw, err = call(cur); err != nil {
			return nil, &rpcFault{-32000, fmt.Sprintf("%s: %v", t.Service, err)}
		}
	}

	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, &rpcFault{-32000, "unreadable response from " + t.Service}
	}
	if resp.Error != nil {
		return nil, &rpcFault{resp.Error.Code, resp.Error.Message}
	}
	return json.RawMessage(resp.Result), nil
}

// ── sesiones del agregador ────────────────────────────────────────────────────

// errSesionDesconocida: el cliente trae un Mcp-Session-Id que no es nuestro.
var errSesionDesconocida = errors.New("unknown or expired MCP session; start a new one with initialize")

// session resuelve la sesión, tomando la selección de servicios de la URL.
//
//	/mcp/_all                          todos, con meta-herramientas
//	/mcp/_all?services=eco,files       solo esos dos
//	/mcp/_all?mode=expand              catálogo completo aplanado
func (a *aggregator) session(ctx context.Context, r *http.Request) (*aggSession, bool, error) {
	tenant := scheduler.TenantFrom(ctx).Name()
	if sid := r.Header.Get(SessionHeader); sid != "" {
		a.mu.Lock()
		s, ok := a.sessions[sid]
		// La de otro tenant es, para este, una sesión que no existe.
		ok = ok && s.tenant == tenant
		if ok {
			s.lastUse = time.Now()
		}
		a.mu.Unlock()
		if !ok {
			// Id que no conocemos (reinicio, segada, inventado): 404 y el
			// cliente rehace el initialize, como pide Streamable HTTP. Acuñar
			// otra en silencio dejaba backing vacío, y cada tools/call
			// arrancaba otro initialize y otro proceso en la microVM.
			return nil, false, errSesionDesconocida
		}
		return s, false, nil
	}

	q := r.URL.Query()
	m := modeProxy
	if mode(q.Get("mode")) == modeExpand {
		m = modeExpand
	}

	available, err := a.cat.services(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("cannot list services: %w", err)
	}
	services := available
	if sel := q.Get("services"); sel != "" {
		services = nil
		for _, want := range strings.Split(sel, ",") {
			want = strings.TrimSpace(want)
			if want == "" {
				continue
			}
			if !contains(available, want) {
				return nil, false, fmt.Errorf("service %q not found (available: %s)", want, strings.Join(available, ", "))
			}
			services = append(services, want)
		}
	}
	if len(services) == 0 {
		return nil, false, fmt.Errorf("no services available: create one with `kling commit`")
	}

	s := &aggSession{
		id: newSessionID(), tenant: tenant, services: services, mode: m,
		backing: map[string]string{}, lastUse: time.Now(),
	}
	// Las directas se cuentan fuera de a.mu (duenos tiene su propio cerrojo);
	// las del agregador, dentro, junto con el alta: dos initialize a la vez no
	// comparten el último hueco.
	directas := a.gw.sesionesDirectas(tenant)
	a.mu.Lock()
	if directas+a.deTenantLocked(tenant) >= a.gw.topeSesiones() {
		a.mu.Unlock()
		return nil, false, errTopeSesiones
	}
	a.sessions[s.id] = s
	a.mu.Unlock()
	return s, true, nil
}

// deTenant cuenta las conversaciones del agregador abiertas por el tenant.
func (a *aggregator) deTenant(tenant string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.deTenantLocked(tenant)
}

func (a *aggregator) deTenantLocked(tenant string) int {
	n := 0
	for _, s := range a.sessions {
		if s.tenant == tenant {
			n++
		}
	}
	return n
}

// backedOn cuenta las conversaciones del agregador con una sesión abierta en el
// puente de la máquina machineID (la clave de backing es servicio + máquina,
// ver forward).
func (a *aggregator) backedOn(machineID string) int {
	suf := "\x00" + machineID
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, s := range a.sessions {
		for k := range s.backing {
			if strings.HasSuffix(k, suf) {
				n++
				break
			}
		}
	}
	return n
}

// instanciaRespaldada devuelve una instancia viva del servicio en la que la
// conversación s ya tiene sesión abierta, o nil. Si hay varias (la primaria se
// reconstruyó y luego escaló), cualquiera vale: todas tienen sesión de s.
//
// Viva quiere decir que el daemon la da por viva (ver respaldoViva). Una que
// murió por debajo se suelta como en handleProxy, y la conversación sigue por
// Ensure con otra.
func (a *aggregator) instanciaRespaldada(ctx context.Context, s *aggSession, service string) *scheduler.Instance {
	pre := service + "\x00"
	a.mu.Lock()
	var maquinas []string
	for k := range s.backing {
		if mid, ok := strings.CutPrefix(k, pre); ok {
			maquinas = append(maquinas, mid)
		}
	}
	a.mu.Unlock()
	for _, mid := range maquinas {
		e := a.gw.Instance(service, mid)
		if e == nil {
			a.olvidarVida(mid)
			continue
		}
		if a.respaldoViva(ctx, mid) {
			return e
		}
		log.Printf("%s: machine %s of a pinned conversation is gone; moving it to another instance", service, mid)
		a.gw.DropInstance(service, mid)
	}
	return nil
}

// respaldoViva dice si la máquina mid sigue corriendo según el daemon, con la
// respuesta guardada vidaTTL. Lo mismo que hace Ensure con la primaria. Solo un
// «no existe» o un estado distinto de running la dan por muerta: si el daemon
// no contesta, se sigue confiando en ella, como antes de esta comprobación.
func (a *aggregator) respaldoViva(ctx context.Context, mid string) bool {
	a.vidaMu.Lock()
	t, ok := a.vida[mid]
	a.vidaMu.Unlock()
	if ok && time.Since(t) < a.vidaTTL {
		return true
	}
	c := a.gw.Client()
	if c == nil {
		return true
	}
	m, err := c.Get(ctx, mid)
	if err != nil && !api.IsNotFound(err) {
		return true
	}
	if err != nil || m.State != api.StateRunning {
		a.olvidarVida(mid)
		return false
	}
	a.vidaMu.Lock()
	a.vida[mid] = time.Now()
	// Las máquinas que se van sin pasar por aquí dejarían su entrada: se podan
	// las caducadas cuando el mapa crece.
	if len(a.vida) > 256 {
		for k, v := range a.vida {
			if time.Since(v) >= a.vidaTTL {
				delete(a.vida, k)
			}
		}
	}
	a.vidaMu.Unlock()
	return true
}

func (a *aggregator) olvidarVida(mid string) {
	a.vidaMu.Lock()
	delete(a.vida, mid)
	a.vidaMu.Unlock()
}

// cerrarRespaldos termina en el puente las sesiones que la conversación s
// tenía abiertas en microVMs. Sin esto, cada conversación cerrada o segada
// dejaba un proceso MCP huérfano por servicio hasta que el puente lo recogía
// por inactividad. Las de máquinas que ya no están no cuestan nada.
func (a *aggregator) cerrarRespaldos(ctx context.Context, s *aggSession) {
	a.mu.Lock()
	backing := make(map[string]string, len(s.backing))
	for k, v := range s.backing {
		backing[k] = v
	}
	aisladas := make(map[string]bool, len(s.aisladas))
	for k, v := range s.aisladas {
		aisladas[k] = v
	}
	a.mu.Unlock()
	for k, sid := range backing {
		svc, mid, ok := strings.Cut(k, "\x00")
		if !ok || aisladas[svc] {
			// Enlace externo (no es un proceso nuestro) o servicio aislado: su
			// máquina entera se destruye en soltarAisladas.
			continue
		}
		if e := a.gw.Instance(svc, mid); e != nil {
			mcpClose(ctx, "http://"+e.Addr(GuestPort), sid)
		}
	}
}

// soltar libera lo que la conversación s retiene por detrás: sus microVMs
// aisladas, antes de volver (quien recibe el 204 sabe que ya no existen), y sus
// sesiones en los puentes compartidos, en segundo plano y con contexto propio:
// quien cierra (un DELETE, el segador) no espera a un invitado lento.
func (a *aggregator) soltar(ctx context.Context, s *aggSession) {
	a.soltarAisladas(ctx, s)
	go a.cerrarRespaldos(context.WithoutCancel(ctx), s)
}

// drop cierra la conversación sid si es del tenant; la de otro no se toca.
func (a *aggregator) drop(ctx context.Context, sid, tenant string) {
	a.mu.Lock()
	s := a.sessions[sid]
	if s != nil && s.tenant != tenant {
		s = nil
	}
	if s != nil {
		delete(a.sessions, sid)
	}
	a.mu.Unlock()
	if s != nil {
		a.soltar(ctx, s)
	}
}

func (a *aggregator) reap(ctx context.Context, idle time.Duration) {
	var muertas []*aggSession
	a.mu.Lock()
	for id, s := range a.sessions {
		if time.Since(s.lastUse) > idle {
			delete(a.sessions, id)
			muertas = append(muertas, s)
		}
	}
	a.mu.Unlock()
	for _, s := range muertas {
		a.soltar(ctx, s)
	}
}

// claveAislada es la clave de sesión aislada de una conversación del agregador
// con uno de sus servicios: una microVM por conversación y servicio. No choca
// con las del camino directo, que son 32 caracteres hex (NewSessionKey).
func claveAislada(aggSID, service string) string { return "agg/" + aggSID + "/" + service }

// soltarAisladas destruye las microVMs que la conversación s tenía en servicios
// aislados. Las que no existan no cuestan nada: ReleaseIsolated no las encuentra.
func (a *aggregator) soltarAisladas(ctx context.Context, s *aggSession) {
	for _, svc := range a.serviciosDe(s) {
		a.gw.ReleaseIsolated(ctx, claveAislada(s.id, svc))
	}
}

// ── utilidades ────────────────────────────────────────────────────────────────

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func writeRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	// El resultado de un tools/call llega ya como JSON: se escribe tal cual,
	// en trozos y sin copiarlo. Pasarlo por el Encoder lo compactaba en un
	// búfer y lo volvía a copiar al suyo: dos copias más de hasta 16 MiB por
	// llamada. Se valida igual (sin reservar memoria): es del invitado.
	if raw, ok := result.(json.RawMessage); ok && json.Valid(id) && json.Valid(raw) {
		_, _ = io.WriteString(w, `{"id":`)
		_, _ = w.Write(id)
		_, _ = io.WriteString(w, `,"jsonrpc":"2.0","result":`)
		_, _ = w.Write(raw)
		_, _ = io.WriteString(w, "}\n")
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0", "id": id, "result": result,
	})
}

func writeRPCError(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": code, "message": msg},
	})
}

// isStateful consulta si el servicio conserva estado entre llamadas.
//
// Se cachea junto al resto de metadatos del snapshot: está en el camino caliente
// y solo cambia al reimportar el servicio.
func (a *aggregator) isStateful(ctx context.Context, service string) bool {
	a.snapMu.RLock()
	v, ok := a.stateful[service]
	a.snapMu.RUnlock()
	if ok {
		return v
	}

	snaps, err := listarSnapshots(ctx, a.gw.Client())
	if err != nil {
		return false
	}
	a.snapMu.Lock()
	for _, s := range snaps {
		if svc := s.Service(); svc != "" {
			a.stateful[svc] = mcp.Stateful(s)
		}
		a.stateful[s.Name] = mcp.Stateful(s)
	}
	v = a.stateful[service]
	a.snapMu.Unlock()
	return v
}

// callLink enruta hacia un servidor MCP externo.
//
// Se mantiene una sesión por enlace y conversación, igual que con las microVMs:
// un servicio de memoria necesita saber quién le habla para no mezclar contextos.
func (a *aggregator) callLink(ctx context.Context, s *aggSession, l *mcp.Link, t *Tool, args json.RawMessage) (any, *rpcFault) {
	base := strings.TrimSuffix(l.URL, "/mcp")

	lock := a.sessionLock(s, t.Service)
	lock.Lock()
	a.mu.Lock()
	sid := s.backing[t.Service]
	a.mu.Unlock()
	if sid == "" {
		newSid, err := mcpInitAt(ctx, l.URL)
		if err != nil {
			lock.Unlock()
			return nil, &rpcFault{-32000, fmt.Sprintf("%s: %v", t.Service, err)}
		}
		sid = newSid
		a.mu.Lock()
		s.backing[t.Service] = sid
		a.mu.Unlock()
	}
	lock.Unlock()
	_ = base

	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	body := func(sid string) (json.RawMessage, error) {
		return mcpCallAt(ctx, l.URL, sid, fmt.Sprintf(
			`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`,
			nextRPCID(), t.Name, args))
	}
	raw, err := body(sid)
	// SOLO se reintenta la sesión caducada, que es la única señal de que el
	// servidor rechazó la llamada ANTES de ejecutarla (contesta 400/404 sin
	// tocar la herramienta).
	//
	// Antes se reintentaba ante CUALQUIER error, timeout incluido. Y un timeout
	// significa lo contrario: la petición salió y puede haberse ejecutado ya.
	// Reenviarla ejecuta el tools/call DOS VECES — en un servicio con estado
	// como engram, una escritura lenta se guarda dos veces sin que nada lo diga.
	// Es la misma distinción que forward() ya hacía en gateway.go: "no llegué"
	// se reintenta, "tardó" no.
	if err != nil && !errors.Is(err, errStaleSession) {
		return nil, &rpcFault{-32000, fmt.Sprintf("%s: %v", t.Service, err)}
	}
	if err != nil {
		// Un servidor externo puede reiniciarse por su cuenta —lo controla su
		// dueño, no kindling— y su sesión deja de existir. Se rehace y se
		// reintenta una vez en vez de devolver un error que el modelo no puede
		// interpretar.
		lock.Lock()
		newSid, ierr := mcpInitAt(ctx, l.URL)
		if ierr == nil {
			a.mu.Lock()
			s.backing[t.Service] = newSid
			a.mu.Unlock()
		}
		lock.Unlock()
		if ierr != nil {
			return nil, &rpcFault{-32000, fmt.Sprintf("%s: %v", t.Service, ierr)}
		}
		if raw, err = body(newSid); err != nil {
			return nil, &rpcFault{-32000, fmt.Sprintf("%s: %v", t.Service, err)}
		}
	}

	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, &rpcFault{-32000, "unreadable response from " + t.Service}
	}
	if resp.Error != nil {
		return nil, &rpcFault{resp.Error.Code, resp.Error.Message}
	}
	return json.RawMessage(resp.Result), nil
}
