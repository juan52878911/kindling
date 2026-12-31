// Package gateway enruta llamadas MCP a microVMs bajo demanda.
//
// Es un proceso APARTE del daemon, y a propósito: el daemon nunca escucha en la
// red porque controlarlo equivale a root en su host. El gateway sí escucha, pero
// su superficie es mucho más estrecha — solo sabe despertar instancias de
// snapshots ya existentes y hacer de proxy.
//
//	cliente MCP ──HTTP──> gateway ──socket unix──> daemon ──> microVM
//	                          └────────HTTP proxy───────────────┘
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
	"github.com/juan52878911/kindling/pkg/panico"
)

// GuestPort es donde se espera que escuche el servidor MCP dentro de la microVM.
const GuestPort = api.GuestPort

// preguntárselo al daemon. El vigilante del daemon detecta las muertes en 10 s,
// así que comprobarlo más a menudo desde aquí no aporta nada y sí cuesta.
const livenessTTL = 15 * time.Second

// retryKey marca una petición que ya se reintentó, para que el ErrorHandler no
// pueda entrar en bucle consigo mismo.
type retryKey struct{}

func markRetried(ctx context.Context) context.Context {
	return context.WithValue(ctx, retryKey{}, true)
}

func retried(r *http.Request) bool {
	v, _ := r.Context().Value(retryKey{}).(bool)
	return v
}

// readyTimeout acota la espera a que la herramienta abra su puerto. Generoso
// para el arranque en frío, irrelevante tras un thaw.
const readyTimeout = 20 * time.Second

// alive dice si el invitado acepta conexiones AHORA, con un solo intento corto.
//
// El camino sticky lo llama en cada petición, así que tiene que ser barato: en
// LAN, un dial a un puerto abierto es submilisegundo. Lo que detecta es lo que
// el machineID no puede — que el DAEMON congeló la instancia por debajo, sin
// que el gateway tocara su mapa.
func alive(ip string, port int) bool { return aliveAddr(net.JoinHostPort(ip, strconv.Itoa(port))) }

// aliveAddr es alive sobre una dirección host:puerto ya resuelta. Es la forma
// que vale en los dos sistemas: en macOS el invitado no se alcanza por su IP
// sino por el reenvío que da api.Machine.Addr.
func aliveAddr(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 400*time.Millisecond)
	if err != nil {
		return false
	}
	// RST en vez de FIN: se marca una vez por petición de sesión, y cada cierre
	// normal deja un TIME_WAIT (30-60 s) hacia el mismo invitado. A unos cientos
	// de peticiones por segundo se acababan los puertos efímeros, el dial
	// fallaba y una instancia sana se daba por muerta.
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	conn.Close()
	return true
}

// waitReady sondea el puerto del invitado hasta que acepta conexiones.
func waitReady(ctx context.Context, ip string, port int, timeout time.Duration) error {
	return waitReadyAddr(ctx, net.JoinHostPort(ip, strconv.Itoa(port)), timeout)
}

// waitReadyAddr es waitReady sobre una dirección host:puerto ya resuelta.
func waitReadyAddr(ctx context.Context, addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			conn.Close()
			return nil
		}
		last = err
		time.Sleep(25 * time.Millisecond)
	}
	return last
}

// esperarListo espera a que el agente del invitado escuche.
//
// En macOS (la máquina trae reenvíos) no vale sondear la dirección: el puerto
// de loopback lo abre kling-vz y acepta siempre, escuche el invitado o no. Se
// pregunta al daemon con probe_only, que mira dentro del invitado. En Linux,
// el dial directo de siempre, que es submilisegundo.
func (g *Scheduler) esperarListo(ctx context.Context, mc *api.Machine, timeout time.Duration) error {
	return g.esperarListoEn(ctx, mc, g.port(), timeout)
}

// esperarListoEn es esperarListo sobre el puerto port del invitado (el de
// PortFor para el servicio).
func (g *Scheduler) esperarListoEn(ctx context.Context, mc *api.Machine, port int, timeout time.Duration) error {
	if len(mc.Forwards) > 0 && g.client != nil {
		_, err := g.client.Guest(ctx, mc.ID, api.GuestRequest{
			Port: port, ProbeOnly: true, WaitMS: int(timeout / time.Millisecond),
		})
		return err
	}
	return waitReadyAddr(ctx, mc.Addr(port), timeout)
}

// Scheduler mantiene instancias calientes por servicio: las despierta al llegar
// trabajo, las congela cuando se quedan ociosas, añade réplicas cuando una no da
// abasto, desaloja por memoria y precalienta las más usadas.
//
// No sabe qué protocolo habla el invitado. El gateway MCP lo usa con la cabecera
// Mcp-Session-Id como clave de afinidad; un sandbox usaría su identificador. Lo
// específico de cada uno entra por los ganchos (Prepare, Skip, OnProxyError,
// OnTick).
type Scheduler struct {
	client    *api.Client
	idle      time.Duration
	Ephemeral bool
	// KeepWarm mantiene caliente la primaria de los N servicios más populares en
	// modo PERSISTENTE, para que la primera sesión no pague el arranque en frío
	// (~16 s bajo KVM anidado en Mac; ~3 s en Linux nativo). 0 = desactivado (por
	// defecto). Lo decide el operador: en un host con la RAM
	// justa (la caja x86 de pruebas) mantener instancias que nadie usa provoca
	// desalojos, así que es una palanca para hosts donde el cuello es el ARRANQUE y
	// no la memoria. A diferencia del prewarm (fondo efímero), esto puebla
	// g.services normales: la siguiente petición reutiliza la instancia caliente, o
	// —si el segador la congeló por ociosa— paga solo un thaw (~25 ms).
	KeepWarm int
	// MaxInflight es cuántas peticiones en vuelo aguanta una instancia antes de
	// que la siguiente sesión provoque una réplica nueva, aunque aún le quepan
	// sesiones. 0 = solo cuenta sesiones, como siempre.
	MaxInflight int
	// MaxReplicas acota cuántas instancias puede tener un servicio al escalar
	// por carga. 0 = sin tope (el límite lo pone la memoria del host).
	MaxReplicas int
	// MaxReplicasFor, si está, da el tope de instancias de UN servicio (0 =
	// MaxReplicas). El gateway de IA lo usa para que cada modelo tenga el suyo:
	// una réplica de un modelo grande cuesta el doble que una de uno pequeño.
	MaxReplicasFor func(service string) int
	// PorServicio son los ganchos por servicio de la ronda 8 (porservicio.go):
	// puerto, en vuelo, ociosidad, sonda y olvido. Todos nil = lo de hoy.
	PorServicio

	// Port es el puerto del invitado al que se espera que escuche el servicio y
	// al que apunta el proxy de cada instancia. 0 = GuestPort (el puente MCP).
	// Un modelo VON sirve en von.Port (8000).
	Port int
	// MachineLabels se añaden a las máquinas que crea el planificador y, si hay
	// alguna, son condición para ADOPTAR una máquina existente: dos productos
	// que comparten daemon (el gateway MCP y el de IA, o un humano con `kling
	// run -from`) no deben congelarse las máquinas el uno al otro.
	MachineLabels map[string]string
	// PoolOwner identifica a este planificador en las máquinas del fondo
	// (etiqueta LabelPoolOwner) y tiene que ser estable entre reinicios. El
	// barrido de huérfanas solo borra las pool=true con SU id; vacío = no barre
	// (y las del fondo no llevan etiqueta de dueño).
	PoolOwner string
	// NamePrefix, si no está vacío, da nombre a las máquinas nuevas:
	// <prefijo><servicio>-<aleatorio>. Vacío = el daemon elige.
	NamePrefix string
	// MachineTTL es el TTL de red de seguridad que se pone a las máquinas
	// nuevas por si el planificador muriera. 0 = 2 × idle (lo de siempre);
	// negativo = ninguno. Contra un daemon con la capacidad "renew" es un
	// arrendamiento (ver renovarTTL): se renueva al adoptar, antes de cada
	// thaw y en cada vuelta del segador. Sin ella, el daemon lo cuenta desde
	// que creó la máquina y un thaw no lo reinicia, así que una instancia
	// vieja que se despierta vuelve a congelarse aunque esté atendiendo.
	MachineTTL time.Duration
	// OnAcquire, si está, se llama cada vez que una instancia pasa a estar
	// lista: how es "adopt" (ya corría), "thaw" (estaba congelada) o
	// "restore" (nueva desde el snapshot), y d lo que costó hasta que el
	// puerto aceptó. Es la métrica de arranques en frío del gateway de IA.
	OnAcquire func(service, how string, d time.Duration)
	// OnSleep, si está, se llama con el servicio y la dirección (Addr del
	// puerto Port) de cada instancia que se va a congelar o pausar (segador o
	// desalojo), justo antes de hacerlo. El gateway de IA cierra ahí sus
	// conexiones reutilizables hacia ella: no sobreviven a un despertar.
	OnSleep func(service, addr string)
	// OnWake, si está, se llama junto a OnAcquire con el desglose por fases
	// de ese despertar (ver WakeTrace).
	OnWake func(service string, t *WakeTrace)
	// OnAdopt, si está, se llama al adoptar una máquina que ya corría y que
	// este planificador no tenía como instancia (la dejó el proceso anterior
	// del gateway, al reiniciarlo), antes de enrutarle nada. El gateway MCP
	// limpia ahí las sesiones que el puente aún guarda de ese proceso: nadie
	// las va a usar, y ocupaban el tope de sesiones de la instancia (#187).
	// También se llama al READOPTAR una máquina propia que se dejó de tener
	// como instancia (DropInstance tras un fallo de vida pasajero): ver
	// SessionsOn para distinguir un caso del otro.
	OnAdopt func(ctx context.Context, service string, m *api.Machine)
	// PausedMiB es el presupuesto del nivel "pausada" (ver pausa.go), en MiB de
	// mem_mib configurada: 0 = nunca se pausa, todo se congela; < 0 = derivado
	// de la memoria del host en cada vuelta (presupuestoPausadas).
	PausedMiB int
	// PausedFor es cuánto dura una pausada sin uso antes de congelarse de
	// verdad. 0 = 10 × idle.
	PausedFor time.Duration
	// pausadas son las instancias pausadas por el segador. Se toca con mu.
	pausadas map[string]pausada
	// pauseFn sustituye la llamada al daemon en los tests, como freezeFn.
	pauseFn func(id string) error
	// pauseCap: 0 no se sabe, 1 el daemon sabe pausar, 2 no.
	pauseCap atomic.Int32
	// nacientes son, por servicio, las réplicas de scale-out que están
	// naciendo: cuentan para el tope de réplicas igual que las ya registradas
	// y, además, ofrecen sus huecos a las sesiones que llegan mientras
	// arrancan (ver scaleOut y unirseANaciente). Se toca con mu.
	nacientes map[string][]*naciente
	// adquiriendo son las máquinas elegidas por un acquire que aún no están
	// registradas como instancia: sin esto, dos acquire concurrentes (un
	// ensure y un scale-out) podían descongelar o adoptar la MISMA máquina y
	// acabar con dos entradas sobre ella. Se toca con mu.
	adquiriendo map[string]bool
	// sinRenovar son las máquinas cuya última renovación del TTL falló: el
	// segador las renueva en su vuelta siguiente sin esperar al umbral (ver
	// renovarTTL). Se toca con mu.
	sinRenovar map[string]bool
	// olvidos son las instancias que salieron del mapa y aún no se han
	// avisado a OnForget (ver avisarOlvidos). Se toca con g.mu.
	olvidos []olvido
	// tenantCreando cuenta, por tenant, las instancias que se están
	// creando/despertando pero aún no están registradas en g.services/g.extra:
	// sin esto, dos buildEntry concurrentes de SERVICIOS DISTINTOS del mismo
	// tenant leían ambos "hay menos que el tope" (ver reservarTenant/G-01). Se
	// toca con mu, no con tenantMu: hay que leerlo junto con tenantInstances(),
	// que ya recorre g.services/g.extra bajo mu.
	tenantCreando map[string]int
	// keepwarming son los servicios con un ensure en vuelo lanzado por
	// KeepWarmAll de una pasada anterior: sin esto, cada vuelta del segador
	// (idle/3) mientras un servicio arranca en frío apilaba otra goroutine
	// bloqueada en el mismo candado de ensureLock, todas cargando el ctx del
	// segador para nada (G-05). Se toca con mu.
	keepwarming map[string]bool
	// buildFn sustituye a buildEntry en el scale-out de los tests: crear una
	// réplica de verdad necesita un daemon con KVM/vz.
	buildFn func(ctx context.Context, service string, tnt *tenant, fresh bool) (*entry, error)
	// freezeFn sustituye la llamada al daemon en los tests. En producción es nil
	// y se usa el cliente: el desalojo por falta de memoria no se puede ejercitar
	// de otro modo sin levantar un daemon con KVM.
	freezeFn func(id string) error
	// removeFn sustituye el borrado de máquinas en los tests (ver
	// destruirAislada).
	removeFn func(ctx context.Context, id string) error
	// renewCap dice si el daemon sabe renovar TTLs (capacidad "renew"): 0 aún
	// no se sabe, 1 sí, 2 no. Ver renovarTTL.
	renewCap atomic.Int32

	// SessionTTL es cuánto vive una sesión AISLADA sin uso antes de destruir
	// su microVM (ver aislada.go). Congelarla por inactividad no la cierra:
	// esto sí. 0 = defaultSessionTTL.
	SessionTTL time.Duration
	// aisladas son las sesiones con microVM propia: clave de sesión -> su
	// máquina, despierta o congelada. Se toca con mu.
	aisladas map[string]*aislada
	// aisladaMu serializa, por clave de sesión, crear o despertar su máquina
	// (el equivalente de ensureMu para una sesión aislada).
	aisladaMu sync.Map
	// creandoAisladas cuenta, por servicio, las sesiones aisladas cuya máquina
	// está naciendo: cuentan para el tope como las ya registradas. Aparte de
	// creando, que es de las réplicas compartidas. Se toca con mu.
	creandoAisladas map[string]int
	// repuestos son, por servicio, las instancias de repuesto listas
	// (repuesto.go); reponiendo, las que están naciendo; conRepuesto, los
	// servicios a los que el segador mantiene el número de repuestos;
	// retiros, cuántas veces se retiró cada servicio (Retire). Todo con mu.
	repuestos        map[string][]*repuesto
	reponiendo       map[string]int
	conRepuesto      map[string]bool
	retiros          map[string]int
	repuestosCerrado bool
	// repuestoWG cuenta las reposiciones en vuelo, para que DrainSpares las
	// espere.
	repuestoWG sync.WaitGroup

	// barridoAt es la última vez que se buscaron máquinas aisladas huérfanas
	// (ver barrerAisladas). Se toca con mu.
	barridoAt time.Time

	mu       sync.Mutex
	services map[string]*entry        // servicio -> instancia "por defecto" (primaria)
	extra    map[string][]*entry      // servicio -> RÉPLICAS de scale-out (además de la primaria)
	routes   map[string]*sessionRoute // clave de sesión -> instancia fija (afinidad)
	pool     *pool                    // instancias pre-calentadas por servicio
	ensureMu sync.Map                 // servicio -> *sync.Mutex; ver ensure()
	pop      *popularity              // popularidad por servicio; guía el prewarm

	// Cuotas por tenant (token con nombre). Reparto justo, NO seguridad: ver
	// quota.go. extraTenants son los tokens con nombre; tenantInflight lleva la
	// cuenta de peticiones en vuelo por tenant, bajo su propio candado para no
	// pelear con g.mu en el camino caliente.
	extraTenants   []TenantLimit
	tenantMu       sync.Mutex
	tenantInflight map[string]int

	// GANCHOS. Lo que depende del protocolo del invitado entra por aquí; todos
	// son opcionales.

	// Prepare deja lista una instancia recién restaurada para el pool (el
	// gateway MCP hace el initialize). Devuelve un testigo opaco que acompaña a
	// la instancia (la sesión MCP abierta). nil = basta con que escuche.
	Prepare func(ctx context.Context, ip string) (token string, err error)

	// PrepareAddr es Prepare recibiendo la dirección host:puerto del agente
	// (api.Machine.Addr(GuestPort)) en vez de la IP. Si está, gana a Prepare:
	// en macOS la IP del invitado no se alcanza desde el host y solo la
	// dirección sirve. Prepare se conserva para no romper a quien ya lo usa.
	PrepareAddr func(ctx context.Context, addr string) (token string, err error)

	// Skip excluye un snapshot del precalentado y del keepwarm (el gateway MCP
	// excluye los servicios con estado).
	Skip func(*api.Snapshot) bool

	// OnProxyError se llama cuando una instancia no contesta a una petición
	// reenviada (el gateway MCP anota la salud del servicio).
	OnProxyError func(service string, err error)

	// OnTick corre en cada vuelta del segador, dentro de la misma protección
	// contra pánicos (el gateway MCP poda sus sesiones de agregador).
	OnTick func(ctx context.Context)
}

type entry struct {
	machineID string
	ip        string
	// fwd son los reenvíos de puertos de la máquina (api.Machine.Forwards):
	// vacío en Linux. Se guardan para resolver direcciones con Addr sin volver
	// a preguntar al daemon.
	fwd     map[string]string
	lastUse time.Time
	proxy   *httputil.ReverseProxy

	// checkedAt es cuándo se confirmó por última vez que la instancia vive.
	checkedAt time.Time

	// renewedAt es cuándo se renovó por última vez el TTL de la máquina en el
	// daemon (ver renovarTTL). Se toca con g.mu.
	renewedAt time.Time

	// tenant es a quién se atribuye esta instancia despierta: el primer tenant
	// que la despertó o creó. Guía la cuota de instancias y el fairness de
	// evictLRU (un tenant sacrifica lo suyo antes que lo ajeno). Vacío = sin
	// dueño conocido (p. ej. adoptada de un arranque anterior). Se toca con g.mu.
	tenant string

	// cuotaTenant es el tenant cuya reserva de cuota (reservarTenant) sigue
	// tomada a nombre de esta entrada hasta que se registra; vacío si no hay
	// ninguna. Ver soltarCuotaLocked. Se toca con g.mu.
	cuotaTenant string

	// inflight cuenta las peticiones que se están atendiendo AHORA.
	//
	// Sin esto, "inactivo" se medía por la LLEGADA de peticiones, y una
	// herramienta que tarda más que g.idle en responder —un analizador estático
	// sobre un árbol grande— se quedaba sin microVM a media faena: el segador la
	// congelaba por debajo del trabajo que estaba corriendo. El cliente veía un
	// "connection timed out" de TCP, que no se parece en nada a la causa.
	//
	// Se toca siempre con g.mu tomado, igual que lastUse.
	inflight int

	// streams son los GET SSE de sesión abiertos AHORA sobre la instancia, con
	// la función que los corta. NO cuentan en inflight: un stream es una
	// conversación a la espera de notificaciones, no trabajo, y el cliente lo
	// deja abierto toda la sesión. Contado como trabajo, la microVM no se
	// congelaba nunca y retenía un hueco de la cuota del tenant por stream
	// ocioso. Al salir la instancia del mapa (congelada, desalojada, retirada)
	// se cortan: el cliente ve el fin del stream en vez de colgarse contra un
	// invitado pausado. Se toca con g.mu.
	streams map[uint64]context.CancelFunc
	// streamDe es el stream de cada sesión (clave de sesión -> id en streams):
	// uno por sesión como mucho, ver beginStream. Se toca con g.mu.
	streamDe map[string]uint64

	// maxSessions es cuántas sesiones (procesos servidor) caben en ESTA instancia,
	// derivado de su memoria con la misma fórmula que el puente (ver gwMaxSessions).
	// Cuando las sesiones de un servicio superan la capacidad de una instancia, el
	// gateway crea RÉPLICAS (g.extra) y reparte: es lo que permite usar la misma
	// herramienta en paralelo. Se fija al crear la instancia y no cambia.
	maxSessions int

	// reservas son las sesiones nuevas que pickInstance/scaleOut entregaron
	// aquí y que aún no tienen ruta: el initialize va en camino. Cuentan para
	// maxSessions; sin ellas, N initialize concurrentes leían todos el mismo
	// hueco y elegían la misma instancia (y el puente rechazaba a N-1). Se
	// sueltan en end —el initialize acaba antes de fijar la sesión— o al
	// vencer reservaPlazo, por si quien la pidió no llega a usarla. Se toca
	// con g.mu.
	reservas []time.Time

	// memMiB es la memoria configurada de la máquina: el coste de pausarla.
	memMiB int

	// port es el puerto del invitado de su servicio (PortFor) con que se
	// sondeó y al que apunta proxy; 0 = g.port() (ver puertoDe).
	port int

	// porTrabajo: la instancia se reparte por trabajo (MaxInflightFor del
	// servicio) y no por sesiones. Entonces Begin convierte una reserva en
	// petición en vuelo (y End ya no suelta reservas), para que la carga que
	// se compara con el tope, inflight + reservas, no cuente dos veces una
	// petición (R8-07). Se toca con g.mu.
	porTrabajo bool

	// aislada es la clave de la sesión dueña de esta instancia cuando es la
	// microVM propia de una sesión aislada (ver aislada.go); vacía en el resto.
	// Una instancia aislada vive en g.extra para que el segador, el desalojo,
	// el latido del TTL y las cuotas la traten como a cualquier otra, pero
	// NUNCA recibe una sesión que no sea la suya: entriesLocked la excluye.
	aislada string

	// wake es el desglose del despertar que dejó lista esta instancia, hasta
	// que la primera petición lo recoge (TakeWake).
	wake atomic.Pointer[WakeTrace]

	// sucesora es la entrada que sustituyó a esta cuando ensure readoptó la
	// MISMA máquina (el daemon la había congelado por debajo). Las peticiones
	// que seguían en vuelo conservan el puntero viejo: su End debe descontar
	// en la entrada que está en el mapa, que heredó su inflight. Se toca con
	// g.mu.
	sucesora *entry

	// marcada: la máquina recibió secretos en claro (api.Machine.HasSecrets,
	// AfterRestore). No se congela nunca; ociosa o desalojada, se borra.
	marcada bool
	// retirada: Retire la sacó del mapa con peticiones en vuelo; la última en
	// acabar (end) la borra. Se toca con g.mu.
	retirada bool
}

// vigenteLocked sigue la cadena de sucesoras hasta la entrada que representa
// hoy a la máquina. Se llama con g.mu tomado.
func (e *entry) vigenteLocked() *entry {
	for e.sucesora != nil {
		e = e.sucesora
	}
	return e
}

// begin y end marcan el trabajo en vuelo de una instancia.
//
// begin refresca además lastUse: una petición que empieza es uso, aunque tarde
// en terminar. Y end lo vuelve a refrescar, para que el plazo de inactividad se
// cuente desde que la respuesta salió y no desde que la petición entró.
func (g *Scheduler) begin(e *entry) {
	g.mu.Lock()
	e = e.vigenteLocked()
	e.inflight++
	if e.porTrabajo && len(e.reservas) > 0 {
		e.reservas = e.reservas[1:]
	}
	e.lastUse = time.Now()
	g.mu.Unlock()
}

func (g *Scheduler) end(e *entry) {
	g.mu.Lock()
	e = e.vigenteLocked()
	if e.inflight > 0 {
		e.inflight--
	}
	// Retirada (Retire) con su última petición acabando: ya no está en el
	// mapa y nadie más la va a usar.
	if e.retirada && e.inflight == 0 {
		e.retirada = false
		go g.borrarApartadas(context.Background(), "", []string{e.machineID}, "retired")
	}
	// La petición que acaba puede no ser la que reservó (no llevan nombre),
	// pero soltar antes de tiempo solo deja pasar a otra al puente, que la
	// rechaza y el gateway escala: lo de antes, nunca una fuga.
	if !e.porTrabajo && len(e.reservas) > 0 {
		e.reservas = e.reservas[1:]
	}
	e.lastUse = time.Now()
	g.mu.Unlock()
}

// streamSeq numera los streams para poder soltarlos sin buscar por función.
var streamSeq atomic.Uint64

// beginStream apunta un GET SSE abierto sobre e y devuelve con qué soltarlo.
// No toca inflight ni lastUse (ver entry.streams): un stream abierto no impide
// congelar la instancia. Si e ya no está en el mapa, cortar no sirve de nada y
// se corta al momento.
//
// sesion es la conversación del stream: cada una tiene como mucho UNO, y el
// nuevo sustituye al anterior (que se corta). Un cliente que reconecta sin
// haber cerrado el de antes, o uno que abre GET en bucle, no acumula streams ni
// goroutines. Vacío = sin conversación conocida, sin tope por sesión.
func (g *Scheduler) beginStream(e *entry, sesion string, cortar context.CancelFunc) (end func()) {
	id := streamSeq.Add(1)
	g.mu.Lock()
	e = e.vigenteLocked()
	if !g.enMapaLocked(e) {
		g.mu.Unlock()
		cortar()
		return func() {}
	}
	if e.streams == nil {
		e.streams = map[uint64]context.CancelFunc{}
	}
	if sesion != "" {
		if e.streamDe == nil {
			e.streamDe = map[string]uint64{}
		}
		if prev, ok := e.streamDe[sesion]; ok {
			if c := e.streams[prev]; c != nil {
				c()
			}
			delete(e.streams, prev)
		}
		e.streamDe[sesion] = id
	}
	e.streams[id] = cortar
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		delete(e.streams, id)
		if sesion != "" && e.streamDe[sesion] == id {
			delete(e.streamDe, sesion)
		}
		g.mu.Unlock()
	}
}

// enMapaLocked dice si e sigue siendo una instancia del gateway (primaria o
// réplica de algún servicio). Se llama con g.mu tomado.
func (g *Scheduler) enMapaLocked(e *entry) bool {
	for _, p := range g.services {
		if p == e {
			return true
		}
	}
	for _, es := range g.extra {
		for _, x := range es {
			if x == e {
				return true
			}
		}
	}
	return false
}

// cortarStreamsLocked corta los streams abiertos sobre e. Cancelar un contexto
// no ejecuta código ajeno en esta goroutine, así que vale con g.mu tomado.
func (e *entry) cortarStreamsLocked() {
	for id, cortar := range e.streams {
		cortar()
		delete(e.streams, id)
	}
	e.streamDe = nil
}

// sessionRoute recuerda a qué instancia pertenece cada sesión MCP.
type sessionRoute struct {
	service string
	// guestSID es el id de sesión que dio el INVITADO, cuando quien enruta
	// acuña su propia clave (BindGuest). Vacío si la clave es la del invitado.
	//
	// Se separan porque el id del invitado no es de fiar: sale de un proceso
	// que este proyecto trata como hostil, y dos réplicas del mismo snapshot
	// llegaron a dar ids idénticos (CSPRNG copiado en la restauración). Usarlo
	// como clave de un mapa global dejaba que una sesión pisara a otra.
	guestSID  string
	machineID string
	ip        string
	fwd       map[string]string
	proxy     *httputil.ReverseProxy
	lastUse   time.Time
}

// pickInstance devuelve una instancia del servicio con hueco de sesión. Despierta
// la primaria si hace falta, y si todas las instancias (primaria + réplicas) están
// al tope, crea una réplica nueva.
// elegirInstancia decide a qué instancia va una sesión nueva. Devuelve la
// elegida si hay una con hueco de sesión y sin saturar de trabajo; si todas las
// que tienen hueco están saturadas, devuelve nil y la menos cargada de ellas
// (libre), por si no se puede escalar. Pura, para poder probarla sin daemon.
//
// Las reservas (sesiones con el initialize en camino) cuentan para elegir,
// pero no para libre: si no se puede escalar, compartir con una sesión que
// quizá no llegue es mejor que rechazar. Se llama con g.mu tomado.
func elegirInstancia(entries []*entry, sesiones func(string) int, maxInflight int) (elegida, libre *entry) {
	for _, e := range entries {
		n := sesiones(e.machineID)
		if n >= e.maxSessions {
			continue
		}
		if n+e.reservasLocked() < e.maxSessions && (maxInflight <= 0 || e.inflight < maxInflight) {
			return e, nil
		}
		if libre == nil || e.inflight < libre.inflight {
			libre = e
		}
	}
	return nil, libre
}

// reservaPlazo es lo que dura una reserva de sesión que nadie suelta.
const reservaPlazo = 30 * time.Second

// reservarLocked apunta en e una sesión nueva en camino. Con g.mu tomado.
//
// Refresca lastUse: entre elegir la instancia y que llegue el initialize (que
// es cuando begin la marca en vuelo) el segador podía congelar una instancia
// que llevaba más de idle ociosa, y el initialize daba en un invitado pausado:
// 502 en la primera petición de la sesión.
func (e *entry) reservarLocked() {
	ahora := time.Now()
	e.reservas = append(e.reservas, ahora)
	e.lastUse = ahora
}

// reservasLocked cuenta las reservas vigentes de e, olvidando las vencidas.
// Con g.mu tomado.
func (e *entry) reservasLocked() int {
	i := 0
	for i < len(e.reservas) && time.Since(e.reservas[i]) > reservaPlazo {
		i++
	}
	e.reservas = e.reservas[i:]
	return len(e.reservas)
}

func (g *Scheduler) pickInstance(ctx context.Context, service string, tnt *tenant) (*entry, error) {
	if _, err := g.ensure(ctx, service); err != nil {
		return nil, err
	}
	// Con MaxInflightFor el servicio se reparte por trabajo (R8-07). El
	// gancho se consulta antes de tomar g.mu.
	tope := g.maxInflightPropio(service)
	// La elegida se reserva con el mismo candado con que se eligió: soltarlo
	// antes dejaba a N initialize concurrentes leer el mismo hueco.
	g.mu.Lock()
	var elegida, libre *entry
	if tope > 0 {
		elegida, libre = elegirPorTrabajo(g.entriesLocked(service), tope)
	} else {
		elegida, libre = elegirInstancia(g.entriesLocked(service), g.sessionCountLocked, g.MaxInflight)
	}
	if elegida != nil {
		elegida.reservarLocked()
		g.mu.Unlock()
		return elegida, nil
	}
	g.mu.Unlock()

	// Todas las que tienen hueco están saturadas de trabajo. Contar solo
	// sesiones dejaba a una réplica con una sesión y veinte llamadas en vuelo
	// sirviéndolo todo mientras sobraban recursos para otra. Se escala, con
	// tope, y si no se puede se usa la menos cargada: una sesión atendida lenta
	// es mejor que una rechazada.
	//
	// Antes de crear, la sesión se apunta a una réplica que ya esté naciendo
	// y tenga hueco (ver scaleOutUniendo). Sin esto, una ráfaga de M sesiones
	// arrancaba una réplica por sesión hasta el tope (16 en vez de
	// ceil(M/maxSessions) = 4 en la matriz de thaw a escala) y las que no
	// cabían recibían 503.
	e, err := g.scaleOutUniendo(ctx, service, tnt, true)
	if err != nil && ctx.Err() == nil && libre != nil {
		g.mu.Lock()
		libre.reservarLocked()
		g.mu.Unlock()
		return libre, nil
	}
	return e, err
}

// naciente es una réplica de scale-out que está arrancando. Mientras arranca,
// las sesiones nuevas que no caben en ninguna instancia registrada se apuntan
// a ella (pendientes) hasta su capacidad estimada, y esperan a que nazca en vez
// de crear cada una la suya. Al registrarla se reserva un hueco por cada
// pendiente con el mismo candado, para que nadie más los vea libres.
type naciente struct {
	capacidad  int           // sesiones que se le pueden apuntar (ver capacidadNacienteLocked)
	pendientes int           // sesiones apuntadas, incluida la que la creó; con g.mu
	listo      chan struct{} // se cierra al nacer o fallar; entonces e/err son definitivos
	e          *entry
	err        error
	inquilino  string // de quien la creó: su cuota no es la de los demás
	// cancelada: falló porque se canceló el contexto de quien la creó. Lo
	// decide ctx.Err() de la creadora, no el error: un timeout de red del
	// invitado también cumple errors.Is(err, context.DeadlineExceeded).
	cancelada bool
}

// errNacienteRota es lo que heredan las sesiones apuntadas a una réplica cuyo
// build entró en pánico: la naciente se cierra igual y nadie espera para siempre.
var errNacienteRota = errors.New("the replica being created aborted")

// maxReintentosNaciente acota cuántas veces vuelve a empezar una sesión cuyas
// réplicas nacientes fallaron por algo ajeno; después crea la suya.
const maxReintentosNaciente = 3

// ajenaPara dice si el fallo de la naciente no es de la sesión del inquilino
// tnt: se canceló la petición que la creó, o la creadora chocó con la cuota de
// SU inquilino, que no es el de tnt. La sesión sigue viva y vuelve a empezar
// (se apuntará a otra naciente o creará la suya) en vez de heredar un fallo
// que no es suyo. Cualquier otro fallo (el invitado no levanta, el VMM falla)
// lo hereda: reintentarlo solo encadena réplicas que fallarán igual.
func (n *naciente) ajenaPara(tnt *tenant) bool {
	if n.err == nil {
		return false
	}
	return n.cancelada || (errors.Is(n.err, errTenantInstances) && nombreInquilino(tnt) != n.inquilino)
}

func nombreInquilino(tnt *tenant) string {
	if tnt == nil {
		return ""
	}
	return tnt.name
}

// capacidadNacienteLocked estima cuántas sesiones cabrán en una réplica que
// aún no existe: las réplicas salen del mismo snapshot que las instancias del
// servicio y tienen su misma memoria, así que su maxSessions vale. Sin ninguna
// registrada se supone 1, que es lo de antes: cada sesión, su réplica. Si la
// estimación se pasa, el puente rechaza la sobrante y el gateway escala, como
// con cualquier otra reserva. Con g.mu tomado.
func (g *Scheduler) capacidadNacienteLocked(service string) int {
	c := 0
	for _, e := range g.entriesLocked(service) {
		c = max(c, e.maxSessions)
	}
	return max(c, 1)
}

// unirseANacienteLocked apunta una sesión a la primera réplica naciente del
// servicio con hueco y la devuelve; nil si no hay ninguna. Con g.mu tomado.
func (g *Scheduler) unirseANacienteLocked(service string) *naciente {
	for _, n := range g.nacientes[service] {
		if n.pendientes < n.capacidad {
			n.pendientes++
			return n
		}
	}
	return nil
}

// joinOrScaleOut es scaleOut para una sesión que el puente acaba de rechazar
// por tope: si ya nace una réplica con hueco, se apunta a ella y la espera; si
// no, crea la suya. Sin esto, cada sesión rechazada de una ráfaga arrancaba
// una réplica para ella sola.
func (g *Scheduler) joinOrScaleOut(ctx context.Context, service string, tnt *tenant) (*entry, error) {
	return g.scaleOutUniendo(ctx, service, tnt, true)
}

// esperarNaciente espera a que nazca la réplica a la que se apuntó la sesión.
// El plazo es el de quien la crea (buildEntry espera hasta readyTimeout) y el
// de la petición: si esta se cancela antes, suelta su plaza para otra.
func (g *Scheduler) esperarNaciente(ctx context.Context, n *naciente) (*entry, error) {
	select {
	case <-n.listo:
		return n.e, n.err
	case <-ctx.Done():
		g.mu.Lock()
		select {
		case <-n.listo:
			// Nació mientras tanto: su hueco ya quedó reservado y vencerá solo.
		default:
			n.pendientes--
		}
		g.mu.Unlock()
		return nil, ctx.Err()
	}
}

// topeReplicas es el máximo de instancias del servicio (0 = sin tope).
func (g *Scheduler) topeReplicas(service string) int {
	if g.MaxReplicasFor != nil {
		if n := g.MaxReplicasFor(service); n > 0 {
			return n
		}
	}
	return g.MaxReplicas
}

// sinCredencialDelGateway quita la cabecera Authorization antes de reenviar.
//
// `Authorization` NO es hop-by-hop, asi que httputil.ReverseProxy la propaga
// verbatim. Sin esto, el token que autentica a los clientes del gateway llega
// entero a cada servidor MCP invitado —que este codigo declara HOSTILES por
// diseno, ver internal/machine/mmds.go— y a cada URL externa enlazada.
//
// Con ese token, un invitado comprometido llama al gateway como cliente
// legitimo: despertar un snapshot ES ejecutar codigo, y desde ahi puede invocar
// cualquier herramienta de cualquier servicio y cruzar tenants. Las cuotas no
// son una frontera de seguridad y no lo impedirian.
//
// Lo que el destino necesite para autenticarse es SUYO y se anade aparte: los
// enlaces (api.Link) no llevan credencial, asi que aqui no hay nada que
// reponer.
// proxyInvitado arma el proxy hacia una microVM, sin la credencial del gateway.
func proxyInvitado(target *url.URL) *httputil.ReverseProxy {
	p := httputil.NewSingleHostReverseProxy(target)
	p.BufferPool = ProxyBuffers
	sinCredencialDelGateway(p)
	soloRespuestaPermitida(p)
	return p
}

// ProxyBuffers son los búferes con los que un ReverseProxy copia el cuerpo de
// la respuesta. Sin ellos pide 32 KiB por petición: más de la mitad de lo que
// reservaba el camino de una sesión MCP.
var ProxyBuffers httputil.BufferPool = &buferesProxy{}

type buferesProxy struct{ p sync.Pool }

func (b *buferesProxy) Get() []byte {
	if v, ok := b.p.Get().(*[32 << 10]byte); ok {
		return v[:]
	}
	return make([]byte, 32<<10)
}

func (b *buferesProxy) Put(buf []byte) { b.p.Put((*[32 << 10]byte)(buf)) }

// cabecerasDelInvitado son las cabeceras de respuesta que el otro lado puede
// imponer al cliente: las del protocolo MCP (Streamable HTTP) y las de HTTP que
// hacen falta para leer el cuerpo. El resto (WWW-Authenticate, Set-Cookie,
// CORS, Location, Alt-Svc...) se descarta: el cliente habla con el gateway, y
// que el puente pidiera credenciales con su propio realm, plantara una cookie
// en el origen del gateway o le mandara a otra ruta es suplantarlo.
var cabecerasDelInvitado = map[string]bool{
	"Mcp-Session-Id":       true,
	"Mcp-Protocol-Version": true,
	"Content-Type":         true,
	"Content-Length":       true,
	"Content-Encoding":     true,
	"Cache-Control":        true,
	"Date":                 true,
	"Vary":                 true,
	"Allow":                true,
	"Retry-After":          true,
	"X-Accel-Buffering":    true,
}

// soloRespuestaPermitida filtra lo que el otro lado del proxy devuelve. Un 3xx
// se convierte en 502 sin Location ni cuerpo: con un 307 a /mcp/<otro>, un
// invitado hostil reenviaría al cliente (con su token) a un servicio ajeno del
// mismo gateway. Se reescribe la respuesta en vez de devolver un error para no
// entrar en el ErrorHandler, que trata los fallos de conexión y reintenta.
func soloRespuestaPermitida(p *httputil.ReverseProxy) {
	p.ModifyResponse = func(res *http.Response) error {
		if res.StatusCode == http.StatusSwitchingProtocols {
			// La subida (WebSocket) necesita Upgrade y Connection para que
			// ReverseProxy la complete; solo ocurre si el cliente la pidió.
			filtrarCabeceras(res.Header, "Upgrade", "Connection", "Sec-Websocket-Accept", "Sec-Websocket-Protocol")
			return nil
		}
		if res.StatusCode >= 300 && res.StatusCode < 400 {
			_ = res.Body.Close()
			msg := fmt.Sprintf("the upstream answered %d (a redirect): the gateway does not forward redirects\n", res.StatusCode)
			res.StatusCode, res.Status = http.StatusBadGateway, "502 Bad Gateway"
			res.Header = http.Header{"Content-Type": {"text/plain; charset=utf-8"}}
			res.Body = io.NopCloser(strings.NewReader(msg))
			res.ContentLength = int64(len(msg))
			res.Header.Set("Content-Length", strconv.Itoa(len(msg)))
			res.Trailer = nil
			return nil
		}
		filtrarCabeceras(res.Header)
		filtrarCabeceras(res.Trailer)
		return nil
	}
}

func filtrarCabeceras(h http.Header, extra ...string) {
	for k := range h {
		if !cabecerasDelInvitado[http.CanonicalHeaderKey(k)] && !slices.Contains(extra, http.CanonicalHeaderKey(k)) {
			delete(h, k)
		}
	}
}

func sinCredencialDelGateway(p *httputil.ReverseProxy) {
	dir := p.Director
	p.Director = func(r *http.Request) {
		if dir != nil {
			dir(r)
		}
		r.Header.Del("Authorization")
	}
}

func (g *Scheduler) route(sid string) *sessionRoute {
	g.mu.Lock()
	defer g.mu.Unlock()
	rt, ok := g.routes[sid]
	if !ok {
		return nil
	}
	rt.lastUse = time.Now()
	// Mantener viva la instancia CONCRETA de esta sesión —primaria o réplica—: si
	// se refrescara solo la primaria, el segador congelaría una réplica con
	// sesiones activas por debajo.
	if e := g.entryByMachineLocked(rt.service, rt.machineID); e != nil {
		e.lastUse = time.Now()
	}
	// Una sesión aislada se usa aunque su máquina esté congelada: es lo que
	// retrasa que caduque (ver reapOnce).
	if a := g.aisladas[sid]; a != nil {
		a.lastUse = time.Now()
	}
	return rt
}

// errSessionTaken: la clave ya está fijada a OTRA instancia viva.
var errSessionTaken = errors.New("session key already bound to another instance")

// bind fija la sesión sid a e. Si sid ya estaba fijada a otra instancia NO la
// pisa y devuelve errSessionTaken: antes se sobrescribía a ciegas, y dos
// clientes que recibían el mismo id del invitado acababan con la sesión del
// primero apuntando a la microVM del segundo. Volver a fijarla a la MISMA
// instancia sí vale (actualiza guestSID).
func (g *Scheduler) bind(sid, guestSID, service string, e *entry) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if prev, ok := g.routes[sid]; ok && (prev.service != service || prev.machineID != e.machineID) {
		log.Printf("%s: session %s is already bound to another instance (%s); refusing to re-point it",
			service, short(sid), short(prev.machineID))
		return errSessionTaken
	}
	g.routes[sid] = &sessionRoute{
		service: service, guestSID: guestSID, machineID: e.machineID, ip: e.ip, fwd: e.fwd,
		proxy: e.proxy, lastUse: time.Now(),
	}
	log.Printf("%s: session %s bound to %s", service, short(sid), e.Addr(g.puertoDe(e)))
	return nil
}

// rebind reapunta una sesión a la instancia actual de su servicio, conservando
// la sesión: se usa cuando el MISMO VMM se descongeló y solo cambió el proxy.
func (g *Scheduler) rebind(sid string, e *entry) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if rt, ok := g.routes[sid]; ok {
		// Una copia: quien ya tiene la ruta la lee sin candado mientras sirve.
		nueva := *rt
		nueva.machineID, nueva.ip, nueva.fwd, nueva.proxy = e.machineID, e.ip, e.fwd, e.proxy
		nueva.lastUse = time.Now()
		g.routes[sid] = &nueva
	}
}

func (g *Scheduler) forget(sid string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.routes, sid)
}

// ensure devuelve una instancia viva del servicio, despertándola si hace falta.
//
// Tres casos, de más barato a más caro:
//  1. ya hay una caliente          -> 0 ms
//  2. hay una congelada            -> ~30 ms de thaw
//  3. no hay ninguna               -> se instancia del snapshot dorado
func (g *Scheduler) ensure(ctx context.Context, service string) (_ *entry, err error) {
	// Serializado POR SERVICIO. Sin esto, N llamadas concurrentes que llegan
	// antes de existir la instancia entran todas en acquire() y cada una crea la
	// suya: ocho peticiones paralelas levantaban ocho microVMs del mismo servicio
	// persistente, cada una con su proceso de node. El host se quedaba sin RAM y
	// todas acababan agotando su tiempo de espera.
	//
	// Es el mismo patrón que ya protegía la creación de sesión, aplicado un nivel
	// más arriba: quien llega segundo debe esperar y reutilizar, no duplicar.
	lock := g.lockEnsure(service)
	defer lock.Unlock()
	// Un nombre sin snapshot no deja su candado en ensureMu: la ruta
	// /mcp/<servicio> admite cualquier nombre de quien tenga token, y cada uno
	// dejaba un mutex que nunca se podaba. Se quita con el candado tomado;
	// quien esperaba en él lo nota en lockEnsure y toma el nuevo.
	defer func() {
		if errors.Is(err, errNoSnapshot) {
			g.ensureMu.CompareAndDelete(service, lock)
		}
	}()

	tnt := tenantFrom(ctx)

	var muerta string // la primaria que se descartó por muerta, si la hubo
	var vieja *entry  // su entrada, por si vuelve la misma máquina
	g.mu.Lock()
	if e, ok := g.services[service]; ok {
		e.lastUse = time.Now()
		// La instancia ya está caliente: no se despierta nada nuevo, así que no
		// se aplica la cuota de instancias. Si no tenía dueño, lo adopta el primer
		// tenant que la usa —importa para el fairness de evictLRU—.
		if e.tenant == "" {
			e.tenant = tnt.name
		}
		recent := time.Since(e.checkedAt) < livenessTTL
		g.mu.Unlock()

		// Comprobar que sigue viva cuesta un List() al daemon, y List() recorre
		// el disco de TODAS las máquinas para calcular su ocupación. Hacerlo en
		// cada llamada, bajo el candado del servicio, serializaba todo: ocho
		// peticiones paralelas se ponían en fila detrás de ocho recorridos de
		// disco y agotaban su tiempo de espera.
		//
		// Se confía en la instancia durante un rato. Si de verdad murió, la
		// llamada fallará y el manejador de errores del proxy la reconstruye:
		// más barato equivocarse una vez que verificar mil.
		if recent {
			return e, nil
		}
		viva, sabido := g.alive(ctx, e.machineID)
		if viva {
			g.mu.Lock()
			e.checkedAt = time.Now()
			g.mu.Unlock()
			return e, nil
		}
		// No se pudo saber (el daemon reiniciándose, el cliente que canceló):
		// eso no es una muerte. Descartarla aquí la readoptaba con una entrada
		// nueva a inflight 0 y el segador congelaba debajo de las llamadas en
		// curso (B-01). Se devuelve tal cual, sin refrescar checkedAt, para
		// volver a mirar en la siguiente; si de verdad murió, el proxy lo nota.
		if !sabido {
			return e, nil
		}
		// Murió por debajo (o el daemon la congeló): se descarta como
		// cualquier otra retirada y se reconstruye.
		g.mu.Lock()
		g.removeEntryLocked(service, e.machineID)
		muerta, vieja = e.machineID, e
	}
	g.mu.Unlock()
	g.avisarOlvidos()

	// A partir de aquí se DESPIERTA/CREA la instancia primaria del servicio.
	e, err := g.buildEntry(ctx, service, tnt, false)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	g.services[service] = e
	delete(g.adquiriendo, e.machineID)
	g.soltarCuotaLocked(e)
	// Si volvió la MISMA máquina (estaba congelada), sus sesiones siguen vivas
	// en el invitado y el gateway solo las reapunta (rebind). Si es otra, las
	// rutas a la vieja apuntan a un invitado que ya no existe: se olvidan, y
	// el cliente rehace el initialize con un 404 en vez de un 502.
	if muerta != "" && muerta != e.machineID {
		g.olvidarRutasLocked(service, muerta)
	}
	// La misma máquina: las peticiones en vuelo sobre la entrada vieja siguen
	// vivas en el invitado tras el thaw. Su trabajo cuenta en la nueva (si no,
	// el segador la vería ociosa) y su End descuenta aquí, vía sucesora.
	if vieja != nil && muerta == e.machineID && vieja != e {
		e.inflight += vieja.inflight
		vieja.inflight = 0
		vieja.sucesora = e
	}
	g.mu.Unlock()
	return e, nil
}

// olvidarRutasLocked quita las sesiones fijadas a la máquina machineID del
// servicio, salvo las aisladas (su máquina es suya y la gestiona aislada.go).
// Se llama con g.mu tomado.
func (g *Scheduler) olvidarRutasLocked(service, machineID string) {
	for sid, rt := range g.routes {
		if _, aislada := g.aisladas[sid]; aislada {
			continue
		}
		if rt.service == service && rt.machineID == machineID {
			delete(g.routes, sid)
		}
	}
}

// soltarSinEscuchar se deshace de una máquina ya despierta cuya herramienta no
// llegó a escuchar: no queda registrada como instancia, así que el segador no
// la ve, y con MachineTTL negativo nada más la pararía nunca. Una recién
// restaurada se borra, como hace el fondo (no guarda nada de nadie); una
// adoptada o descongelada se congela: conserva su estado, que en una sesión
// aislada es la sesión, y queda para el siguiente acquire.
func (g *Scheduler) soltarSinEscuchar(ctx context.Context, service, id, how string) {
	// Sin el ctx de quien llama: puede ser justo el que venció esperando.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var err error
	hecho := "frozen"
	switch {
	case how == "restore":
		hecho = "removed"
		if g.removeFn != nil {
			err = g.removeFn(rctx, id)
		} else {
			err = g.client.Remove(rctx, id)
		}
	case g.freezeFn != nil:
		err = g.freezeFn(id)
	default:
		_, err = g.client.Freeze(rctx, id)
	}
	if err != nil && !api.IsNotFound(err) {
		log.Printf("%s: machine %s never listened and could not be %s: %v", service, short(id), hecho, err)
		return
	}
	log.Printf("%s: machine %s never listened; %s", service, short(id), hecho)
}

// buildEntry despierta o crea UNA instancia del servicio y la devuelve montada
// (con su proxy), SIN registrarla: quien llama decide si es la primaria
// (g.services) o una réplica de scale-out (g.extra). Aplica siempre la cuota de
// instancias del tenant y el desalojo por memoria, porque siempre crea/despierta
// —el camino de reutilizar una instancia caliente retorna antes de llegar aquí—.
func (g *Scheduler) buildEntry(ctx context.Context, service string, tnt *tenant, fresh bool) (*entry, error) {
	return g.buildEntryWith(ctx, service, tnt, func(tr *WakeTrace) (*api.Machine, string, error) {
		return g.acquire(ctx, service, fresh, tr)
	})
}

// buildEntryWith es buildEntry con la forma de conseguir la máquina a elegir:
// acquire para la primaria y las réplicas, o crear/despertar una máquina
// concreta para una sesión aislada (ver aislada.go). La máquina que devuelva
// adquirir tiene que quedar marcada en g.adquiriendo, como hace acquire.
func (g *Scheduler) buildEntryWith(ctx context.Context, service string, tnt *tenant,
	adquirir func(tr *WakeTrace) (*api.Machine, string, error)) (*entry, error) {
	// Cuota de instancias del tenant: reparto justo, no seguridad (ver quota.go).
	liberarCuota, err := g.reservarTenant(tnt)
	if err != nil {
		return nil, err
	}
	// Si falla, se suelta aquí; si no, viaja en la entrada (cuotaTenant) y la
	// suelta quien la registra, bajo el mismo g.mu (G-01).
	cuotaEntregada := false
	defer func() {
		if !cuotaEntregada {
			liberarCuota()
		}
	}()

	t0 := time.Now()
	tr := &WakeTrace{}
	mc, how, err := adquirir(tr)
	// No cabe: se hace sitio congelando instancias ociosas y se reintenta,
	// EN BUCLE. Una sola puede no bastar —si el anfitrión está muy justo hacen
	// falta varias—, y rendirse tras la primera dejaba el 502 igual que antes.
	for api.IsInsufficientMemory(err) || api.IsMachineLimit(err) {
		// No cabe: se hace sitio en vez de rendirse.
		//
		// Un anfitrión justo no puede tener todos los servicios despiertos a la
		// vez, y eso NO debería significar que el último que llega no funcione
		// nunca. Antes fallaba con un 502 perfectamente explicado y perfectamente
		// inútil: el usuario no tiene forma de saber que la solución es esperar a
		// que otro servicio se enfríe.
		//
		// Se congela el más antiguo SIN trabajo en vuelo. Congelar cuesta un par
		// de segundos y descongelar 25 ms, así que la instancia sacrificada
		// vuelve barata; el que espera, en cambio, no tenía alternativa.
		//
		// El tope de máquinas del daemon no se arregla congelando: una máquina
		// congelada sigue contando. Lo único que baja el contador es destruir, y
		// lo que se puede destruir sin perder trabajo de nadie es el fondo de
		// precalentadas.
		if api.IsMachineLimit(err) {
			if (g.pool == nil || !g.pool.evictOne(ctx)) && !g.evictRepuesto(ctx, service) {
				break
			}
			log.Printf("%s: at the daemon's machine limit; dropped a prewarmed instance", service)
			mc, how, err = adquirir(tr)
			continue
		}
		victima := g.evictLRU(ctx, service, tnt.name)
		if victima == "" {
			// No queda nada ocioso que sacrificar: ahora sí hay que rendirse, y
			// el error de falta de memoria explica por qué.
			break
		}
		if victima == evictedPool {
			log.Printf("%s: didn't fit; dropped a prewarmed instance to make room", service)
		} else {
			log.Printf("%s: didn't fit; froze %s to make room", service, victima)
		}
		mc, how, err = adquirir(tr)
	}
	if err != nil {
		return nil, err
	}
	// Desde aquí la máquina está marcada como "adquiriéndose": si algo falla
	// antes de registrarla, se desmarca para que otro acquire pueda usarla.
	registrada := false
	defer func() {
		if !registrada {
			g.mu.Lock()
			delete(g.adquiriendo, mc.ID)
			g.mu.Unlock()
		}
	}()

	// Tener la microVM en marcha no significa que la herramienta escuche ya. Tras
	// un thaw el proceso está listo casi al instante, pero en frío el invitado aún
	// arranca. Sin esperar aquí, la primera petición se comería un "connection
	// refused" que el cliente MCP interpretaría como que la herramienta no existe.
	wr0 := time.Now()
	// Una reanudada escuchaba cuando se pausó y su VMM no se ha movido: el
	// sondeo sería una vuelta más (0,2 ms de 2) para nada. Si por lo que sea
	// no contestara, la primera petición falla al conectar y postGuest/el
	// proxy ya reintentan con otra.
	//
	// Con ReadyFor, tras restaurar o adoptar no basta con que el puerto
	// acepte: un servidor que lo abre antes de cargar pasaría el dial y la
	// primera petición recibiría el error (R8-08). El plazo de la sonda acota
	// las dos esperas; al adoptar, con el candado del servicio tomado, se
	// recorta a adoptReadyTimeout.
	//
	// Un repuesto (how "spare", repuesto.go) ya pasó por todo esto, y por
	// AfterRestore y WarmSpare, antes de quedar disponible.
	port := g.portFor(service)
	if how != "resume" && how != "spare" {
		sonda := g.readyFor(service)
		if how != "restore" && how != "adopt" {
			sonda = nil
		}
		espera := plazoListo(sonda, how)
		hasta := time.Now().Add(espera)
		// La generación de retiro se lee antes del gancho: si un Retire del
		// servicio (rotación de un secreto en claro) llega mientras esta
		// arranca, lo que el gancho le entregó puede ser lo de antes.
		retiro := g.retiroDe(service)
		err := g.esperarListoEn(ctx, mc, port, espera)
		if err == nil && how == "restore" {
			err = g.despuesDeRestaurar(ctx, service, mc)
		}
		if err == nil && sonda != nil {
			err = esperarSonda(ctx, mc.Addr(port), sonda, hasta)
		}
		if err == nil && how == "restore" && g.AfterRestore != nil && g.retiroDe(service) != retiro {
			err = errRetiradaAlNacer
		}
		if err != nil {
			g.soltarSinEscuchar(ctx, service, mc.ID, how)
			return nil, fmt.Errorf("tool did not start listening: %w", err)
		}
	}
	tr.Ready = time.Since(wr0)
	tr.Total = time.Since(t0)
	tr.How = how
	// Cuánto tardó el 8080 en aceptar es la métrica que discrimina el cuello de
	// botella del arranque (ver docs de rendimiento en Mac): un thaw acepta casi al
	// instante, un arranque en frío bajo KVM anidado tarda segundos. Se registra solo
	// cuando es notable, para no ensuciar el log con los thaws de milisegundos.
	if d := time.Since(wr0); d > 500*time.Millisecond {
		log.Printf("%s: waitReady %v (%s)", service, d.Round(time.Millisecond), how)
	}
	if g.OnAcquire != nil {
		g.OnAcquire(service, how, tr.Total)
	}
	if g.OnWake != nil {
		g.OnWake(service, tr)
	}

	target, _ := url.Parse("http://" + mc.Addr(port))
	e := &entry{
		machineID:   mc.ID,
		ip:          mc.IP,
		fwd:         mc.Forwards,
		lastUse:     time.Now(),
		checkedAt:   time.Now(),
		renewedAt:   time.Now(), // acquire la renovó, o runFresh la acaba de crear
		tenant:      tnt.name,   // quien la despertó es su dueño para cuota y fairness
		maxSessions: gwMaxSessions(mc.MemMiB),
		memMiB:      mc.MemMiB,
		port:        port,
		proxy:       proxyInvitado(target),
		marcada:     mc.HasSecrets,
	}
	e.wake.Store(tr)
	// El dial es corto —o hay alguien escuchando o no lo hay— pero la ESPERA A
	// LA RESPUESTA es larga a propósito: al otro lado hay una herramienta, y una
	// herramienta puede tardar. Un escaneo de semgrep sobre un repo pasa del
	// minuto sin que nada vaya mal, y con 60 s el gateway lo mataba y devolvía
	// un 502 que parecía un fallo del servicio.
	e.proxy.Transport = transporteInvitado()
	e.proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		// UNA sola oportunidad, y solo si el cuerpo se puede reenviar.
		//
		// Reintentar llamando otra vez a ServeHTTP con la MISMA petición era una
		// recursión infinita: el cuerpo ya se consumió en el primer intento, así
		// que el reintento falla con "invalid Read on closed Body", eso vuelve a
		// entrar aquí, y así hasta que el cliente se rinde. Medido: 4 min 40 s
		// girando en vacío, con la pila creciendo en cada vuelta.
		//
		// GetBody solo existe si alguien preparó el cuerpo para reenviarlo — lo
		// hace handleProxy. Sin él no hay reintento posible, y fingirlo es peor
		// que fallar.
		// SOLO se reintenta un fallo de DIAL: no había nadie escuchando cuando se
		// intentó conectar. Un timeout de cabeceras es otra cosa —el invitado
		// aceptó la conexión y está trabajando—, y reenviar la petición
		// RE-EJECUTARÍA un tools/call que quizá ya tuvo efecto. La distinción es
		// la misma que en el agregador: "no conecté" se reintenta, "tardó" no.
		var opErr *net.OpError
		esDial := errors.As(err, &opErr) && opErr.Op == "dial"
		// Se sondea SIEMPRE que el fallo sea de dial, no solo cuando toca
		// reintentar: la respuesta distingue dos situaciones muy distintas —el
		// invitado esta ahi y no acepto esa conexion, o el invitado YA NO EXISTE.
		vivo := esDial && waitReadyAddr(r.Context(), e.Addr(g.puertoDe(e)), 3*time.Second) == nil

		if vivo && !retried(r) && r.GetBody != nil {
			body, berr := r.GetBody()
			if berr == nil {
				log.Printf("proxy %s: %v (one retry)", service, err)
				r2 := r.Clone(markRetried(r.Context()))
				r2.Body = body
				e.proxy.ServeHTTP(w, r2)
				return
			}
		}

		// No se pudo conectar Y el invitado tampoco responde ahora: esta
		// instancia ya no esta. Pasa de verdad — el recolector de disco del
		// daemon retira instancias dormidas para hacer sitio, y el gateway se
		// quedaba con la entrada apuntando a una IP muerta PARA SIEMPRE: todas
		// las peticiones siguientes daban 502 sin que nada lo arreglara. Se
		// olvida aqui para que la proxima peticion levante una nueva.
		if esDial && !vivo {
			log.Printf("proxy %s: its instance is gone; forgetting it so the next call creates another", service)
			g.olvidarInstancia(service, e.machineID)
		}
		// Y se DEGRADA la salud. Antes el exito se anotaba al conseguir la
		// instancia, no al servir: un servicio caido devolvia 502 una y otra vez
		// mientras cada intento REAFIRMABA que estaba sano.
		if g.OnProxyError != nil {
			g.OnProxyError(service, err)
		}

		log.Printf("proxy %s: %v", service, err)
		api.HTTPError(w, fmt.Sprintf("tool %q did not respond: %v", service, err), http.StatusBadGateway)
	}

	// Quien llama la registra (primaria o réplica) y la desmarca con el mismo
	// candado; hasta entonces sigue marcada y ningún otro acquire la toca.
	registrada = true
	if tnt.maxInstances > 0 {
		e.cuotaTenant = tnt.name
		cuotaEntregada = true
	}
	return e, nil
}

// gwMaxSessions calcula cuántas sesiones caben en una instancia según su memoria.
// Réplica de deriveMaxSessions del puente (cmd/kling-bridge/sessions.go): 64 MiB
// por sesión, 192 reservados, tope 32, mínimo 1. Sirve para saber CUÁNDO escalar
// sin preguntárselo al invitado; si por drift se equivoca, el 400 del puente lo
// corrige (handleProxy crea otra réplica). Si cambia la fórmula del puente, hay
// que cambiar esta —el 400 lo salva, pero mejor no depender de él—.
func gwMaxSessions(memMiB int) int {
	const sessionMiB, reservedMiB, cap = 64, 192, 32
	if memMiB <= 0 {
		return 1
	}
	usable := memMiB - reservedMiB
	if usable < sessionMiB {
		return 1
	}
	if n := usable / sessionMiB; n <= cap {
		return n
	}
	return cap
}

// entriesLocked devuelve las instancias vivas de un servicio que pueden recibir
// sesiones nuevas: la primaria y las réplicas de scale-out. Las aisladas NO: son
// de una sola sesión, y colar otra en ellas es justo la fuga de estado que
// existen para evitar. Se llama con g.mu tomado.
func (g *Scheduler) entriesLocked(service string) []*entry {
	var es []*entry
	if e := g.services[service]; e != nil {
		es = append(es, e)
	}
	for _, e := range g.extra[service] {
		if e.aislada == "" {
			es = append(es, e)
		}
	}
	return es
}

// entryByMachineLocked encuentra la instancia (primaria o réplica) de un servicio
// por su machineID. Es lo que permite que una sesión pegajosa a una RÉPLICA
// vuelva a ella y no se confunda con la primaria. Se llama con g.mu tomado.
func (g *Scheduler) entryByMachineLocked(service, machineID string) *entry {
	if e := g.services[service]; e != nil && e.machineID == machineID {
		return e
	}
	// g.extra entero, aisladas incluidas: aquí se busca UNA máquina concreta,
	// no un hueco para una sesión nueva.
	for _, e := range g.extra[service] {
		if e.machineID == machineID {
			return e
		}
	}
	return nil
}

// sessionCountLocked cuenta cuántas sesiones vivas hay enrutadas a una instancia,
// derivándolo del mapa de rutas (fuente autoritativa, sin contador que se
// desincronice). Se llama con g.mu tomado.
func (g *Scheduler) sessionCountLocked(machineID string) int {
	n := 0
	for _, rt := range g.routes {
		if rt.machineID == machineID {
			n++
		}
	}
	return n
}

// olvidarInstancia retira una instancia que ya no existe, tomando el cerrojo.
// Es removeEntryLocked para quien no lo tiene.
func (g *Scheduler) olvidarInstancia(service, machineID string) {
	g.mu.Lock()
	g.removeEntryLocked(service, machineID)
	g.mu.Unlock()
	g.avisarOlvidos()
}

// transporteInvitado es el transporte del proxy de una instancia. Las
// conexiones en reposo se cierran solas a los 30 s (sin plazo se quedaban
// abiertas hacia invitados congelados o destruidos) y caben 16 por instancia:
// varias sesiones a la vez no reabren conexión en cada petición, que es lo que
// pasaba con el tope por defecto de 2.
func transporteInvitado() *http.Transport {
	return &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
		ResponseHeaderTimeout: 5 * time.Minute,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConnsPerHost:   16,
	}
}

// cerrarConexiones suelta las conexiones en reposo del proxy de la instancia:
// sale del mapa (muerta, congelada o retirada) y su invitado ya no las va a
// atender. Si vuelve (reponerEntryLocked), el proxy abre otras. Solo cierra
// sockets ociosos, así que vale con g.mu tomado.
func (e *entry) cerrarConexiones() {
	if e.proxy == nil {
		return
	}
	if t, ok := e.proxy.Transport.(*http.Transport); ok {
		t.CloseIdleConnections()
	}
}

// removeEntryLocked quita una instancia del servicio, sea la primaria o una
// réplica. Se llama con g.mu tomado.
func (g *Scheduler) removeEntryLocked(service, machineID string) {
	delete(g.sinRenovar, machineID)
	if e := g.services[service]; e != nil && e.machineID == machineID {
		delete(g.services, service)
		e.cerrarConexiones()
		e.cortarStreamsLocked()
		g.encolarOlvidoLocked(service, e)
		return
	}
	es := g.extra[service]
	for i, e := range es {
		if e.machineID == machineID {
			e.cerrarConexiones()
			e.cortarStreamsLocked()
			g.encolarOlvidoLocked(service, e)
			g.extra[service] = append(es[:i], es[i+1:]...)
			if len(g.extra[service]) == 0 {
				delete(g.extra, service)
			}
			return
		}
	}
}

// scaleOut crea una RÉPLICA nueva del servicio para absorber sesiones que no caben
// en las instancias existentes. Es lo que hace usable una herramienta en paralelo:
// cada réplica atiende hasta su maxSessions, y el ruteo pegajoso manda cada sesión
// a la suya. NO toma el candado por-servicio de ensure: queremos que varias
// réplicas puedan nacer a la vez para sesiones concurrentes.
func (g *Scheduler) scaleOut(ctx context.Context, service string, tnt *tenant) (*entry, error) {
	return g.scaleOutUniendo(ctx, service, tnt, false)
}

// scaleOutUniendo es scaleOut; con unirse, la sesión se apunta antes a una
// réplica que ya esté naciendo con hueco y espera a que nazca, en vez de crear
// otra. Mirar las nacientes y registrar la nueva van bajo el MISMO candado:
// con dos pasos, dos sesiones de una ráfaga podían no ver ninguna naciente y
// crear una cada una.
func (g *Scheduler) scaleOutUniendo(ctx context.Context, service string, tnt *tenant, unirse bool) (*entry, error) {
	// Bucle con tope y no recursión: cada vuelta es una naciente que falló por
	// algo ajeno a esta sesión; tras maxReintentosNaciente, crea la suya.
	for intento := 0; ; intento++ {
		e, otra, err := g.scaleOutIntento(ctx, service, tnt, unirse && intento < maxReintentosNaciente)
		if !otra {
			return e, err
		}
	}
}

// scaleOutIntento es una vuelta de scaleOutUniendo; otra dice que la naciente a
// la que se apuntó falló por algo ajeno y hay que volver a empezar.
func (g *Scheduler) scaleOutIntento(ctx context.Context, service string, tnt *tenant, unirse bool) (*entry, bool, error) {
	// El tope se comprueba y la plaza se RESERVA con el mismo candado. Antes se
	// contaban las instancias en pickInstance, se soltaba el candado y se
	// creaba: N peticiones concurrentes leían todas "hay menos que el tope" y
	// cada una creaba la suya (max_replicas 2 y 8 réplicas bajo un conjunto de
	// CI). Las que están naciendo cuentan como si ya existieran.
	tope := g.topeReplicas(service) // fuera de g.mu: MaxReplicasFor es del producto
	enVuelo := g.maxInflightPropio(service)
	g.mu.Lock()
	if unirse {
		if n := g.unirseANacienteLocked(service); n != nil {
			g.mu.Unlock()
			e, err := g.esperarNaciente(ctx, n)
			if err != nil && ctx.Err() == nil && n.ajenaPara(tnt) {
				return nil, true, nil
			}
			return e, false, err
		}
	}
	actuales := len(g.entriesLocked(service)) + len(g.nacientes[service])
	if tope > 0 && actuales >= tope {
		g.mu.Unlock()
		return nil, false, fmt.Errorf("%w: service %q has %d instance(s) awake or starting (max %d)",
			ErrMaxReplicas, service, actuales, tope)
	}
	if g.nacientes == nil {
		g.nacientes = map[string][]*naciente{}
	}
	capacidad := g.capacidadNacienteLocked(service)
	if enVuelo > 0 {
		// Repartida por trabajo, en la réplica nueva caben enVuelo peticiones,
		// no las sesiones que diga su memoria.
		capacidad = enVuelo
	}
	n := &naciente{capacidad: capacidad, pendientes: 1, listo: make(chan struct{}),
		inquilino: nombreInquilino(tnt)}
	g.nacientes[service] = append(g.nacientes[service], n)
	g.mu.Unlock()

	build := g.buildEntry
	if g.buildFn != nil {
		build = g.buildFn
	}
	// Si build entra en pánico, la naciente se quita y se cierra igual: si no,
	// seguiría contando para el tope y sus apuntadas esperarían para siempre.
	terminada := false
	defer func() {
		if !terminada {
			g.mu.Lock()
			g.quitarNacienteLocked(service, n)
			n.err = errNacienteRota
			close(n.listo)
			g.mu.Unlock()
		}
	}()
	e, err := build(ctx, service, tnt, true)
	terminada = true
	g.mu.Lock()
	// La plaza reservada pasa a ser la instancia registrada (o se libera si no
	// nació) en el mismo paso, para que nadie la vea contada dos veces ni cero.
	g.quitarNacienteLocked(service, n)
	n.e, n.err = e, err
	n.cancelada = err != nil && ctx.Err() != nil
	close(n.listo)
	if err != nil {
		g.mu.Unlock()
		return nil, false, err
	}
	g.extra[service] = append(g.extra[service], e)
	delete(g.adquiriendo, e.machineID)
	g.soltarCuotaLocked(e)
	if enVuelo > 0 {
		e.porTrabajo = true
	}
	// Nace para la sesión que la pidió y para las que se le apuntaron mientras
	// arrancaba (ver pickInstance): un hueco reservado por cada una.
	for i := 0; i < n.pendientes; i++ {
		e.reservarLocked()
	}
	total := 1 + len(g.extra[service])
	g.mu.Unlock()
	log.Printf("%s: scale-out — new replica %s (%d instances of the service)", service, short(e.machineID), total)
	return e, false, nil
}

// quitarNacienteLocked saca n de las nacientes del servicio. Con g.mu tomado.
func (g *Scheduler) quitarNacienteLocked(service string, n *naciente) {
	l := g.nacientes[service]
	for i, x := range l {
		if x == n {
			l = append(l[:i:i], l[i+1:]...)
			break
		}
	}
	if len(l) == 0 {
		delete(g.nacientes, service)
	} else {
		g.nacientes[service] = l
	}
}

// acquire busca una máquina utilizable para el servicio, por orden de coste.
// acquire busca/crea una máquina para el servicio. Con fresh=true SIEMPRE crea una
// instancia nueva del snapshot dorado, sin reutilizar una que ya esté en marcha:
// es lo que necesita el scale-out, porque reutilizar la instancia llena sería
// volver a chocar con su tope de sesiones. Con fresh=false (la primaria) reutiliza
// por orden de coste.
//
// Devuelve también CÓMO la consiguió ("adopt", "thaw" o "restore"), que es lo
// que distingue un arranque en frío de un thaw en las métricas. La máquina
// elegida queda marcada en g.adquiriendo hasta que quien llama la registra.
func (g *Scheduler) acquire(ctx context.Context, service string, fresh bool, tr *WakeTrace) (*api.Machine, string, error) {
	if tr == nil {
		tr = &WakeTrace{}
	}
	t0 := time.Now()
	machines, err := g.client.List(ctx)
	tr.List += time.Since(t0)
	if err != nil {
		return nil, "", err
	}

	match := func(m *api.Machine) bool {
		// Las del fondo y las efímeras YA TIENEN DUEÑO, y ese dueño las destruye
		// al terminar. Adoptarlas aquí como instancia persistente crea una
		// máquina con dos dueños: una acción efímera la borra debajo de las
		// sesiones que el gateway había fijado a ella, y esas sesiones mueren
		// sin que nada apunte a la causa.
		if m.Labels["pool"] == "true" || m.Labels["ephemeral"] == "true" {
			return false
		}
		// Un repuesto es del planificador que lo creó y se reclama por
		// tomarRepuesto, nunca adoptándolo (repuesto.go).
		if m.Labels[LabelSpare] == "true" {
			return false
		}
		// Y las de una sesión aislada son de esa sesión: adoptar o descongelar
		// una para otra le entregaría el disco y la memoria de la anterior.
		if m.Labels[LabelIsolated] == "true" {
			return false
		}
		// Con etiquetas propias, solo lo que lleva todas es nuestro.
		for k, v := range g.MachineLabels {
			if m.Labels[k] != v {
				return false
			}
		}
		return m.Service() == service || m.From == service
	}

	// La elección y la marca van juntas bajo g.mu (sin E/S: la lista ya se
	// leyó): así dos acquire concurrentes nunca eligen la misma máquina, y
	// ninguno adopta una que ya es instancia de este servicio.
	// descartadas son las que este acquire ya eligió y no le sirvieron.
	descartadas := map[string]bool{}
	// ajenas son máquinas con secretos en claro (HasSecrets) que este
	// planificador no tiene como instancia ni como pausada suya: las dejó un
	// proceso anterior, o salieron del mapa tras un fallo. No se sabe qué
	// generación de secretos llevan, así que no se adoptan ni se reanudan: se
	// borran aparte, sin retrasar esta petición, y se restaura otra.
	var ajenas []string
	defer func() {
		if len(ajenas) > 0 {
			go g.borrarApartadas(context.WithoutCancel(ctx), service, ajenas, "with secrets of an unknown generation")
		}
	}()
	pick := func(state api.State) *api.Machine {
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, m := range machines {
			if !match(m) || m.State != state || descartadas[m.ID] || g.adquiriendo[m.ID] || g.entryByMachineLocked(service, m.ID) != nil {
				continue
			}
			if _, suya := g.pausadas[m.ID]; m.HasSecrets && !(state == api.StatePaused && suya) {
				if m.Transition == "" {
					if g.adquiriendo == nil {
						g.adquiriendo = map[string]bool{}
					}
					g.adquiriendo[m.ID] = true
					ajenas = append(ajenas, m.ID)
				}
				continue
			}
			// A medio congelar, parar o borrar (por el TTL del daemon, un
			// `kling freeze`, otro gateway): sigue figurando con su estado
			// de antes, pero en segundos dejará de estar. Adoptarla era
			// enrutar sesiones a un invitado que se está pausando.
			if m.Transition != "" {
				continue
			}
			if state == api.StateRunning && !m.Reachable() {
				continue
			}
			if g.adquiriendo == nil {
				g.adquiriendo = map[string]bool{}
			}
			g.adquiriendo[m.ID] = true
			return m
		}
		return nil
	}

	// 1) alguna ya en marcha. Con fresh (scale-out) NO: una réplica nueva
	// tiene que ser otra máquina, y lo que corre ya es instancia de alguien.
	// Puede traer el reloj del TTL a punto de vencer (la dejó otro gateway, o
	// este antes de reiniciarse): se renueva al adoptarla.
	//
	// Si el daemon rechaza la renovación (ya no existe, o no está en marcha:
	// la lista era vieja), no se adopta y se prueba la siguiente. Si falla por
	// otra cosa se adopta igual, y el segador la reintenta (g.sinRenovar).
	for !fresh {
		m := pick(api.StateRunning)
		if m == nil {
			break
		}
		t := time.Now()
		err := g.renovarTTL(ctx, m.ID)
		tr.Renew += time.Since(t)
		if renovacionRechazada(err) {
			g.mu.Lock()
			delete(g.adquiriendo, m.ID)
			g.mu.Unlock()
			descartadas[m.ID] = true
			continue
		}
		if g.OnAdopt != nil {
			g.OnAdopt(ctx, service, m)
		}
		return m, "adopt", nil
	}
	politica := g.idleFor(service)
	// 2) alguna pausada: ~1 ms, solo reanudarla (ver pausa.go).
	//
	// Sale del registro de pausadas solo si el thaw sale bien: si falla, sigue
	// pausada en el daemon, y fuera del registro nadie la congelaría (RAM sin
	// dueño). Mientras dura el thaw la aparta g.adquiriendo.
	//
	// Un thaw que falla por la máquina (volcado dañado, el daemon no la puede
	// reanudar) la descarta y se sigue con la siguiente, y al final con el
	// dorado: devolver el error tal cual hacía que el siguiente acquire la
	// eligiera otra vez y el servicio quedaba en 502 hasta que alguien la
	// borrara (B-06).
	for {
		m := pick(api.StatePaused)
		if m == nil {
			break
		}
		t := time.Now()
		th, err := g.client.Thaw(ctx, m.ID)
		tr.Wake += time.Since(t)
		if th != nil {
			tr.Daemon = th.Wake
		}
		g.mu.Lock()
		if err == nil {
			delete(g.pausadas, m.ID)
		} else {
			delete(g.adquiriendo, m.ID)
		}
		g.mu.Unlock()
		if err != nil {
			if thawDescartable(ctx, err) {
				log.Printf("%s: could not resume %s, trying another: %v", service, short(m.ID), err)
				descartadas[m.ID] = true
				continue
			}
			return nil, "", err
		}
		// El TTL se renueva después y en segundo plano: una pausada cuenta como
		// viva para el vigilante del daemon, que la congelaría si vence, no la
		// perdería; y no hay por qué esperar esa vuelta (0,2 ms de 2 medidos).
		go g.renovarTTL(context.WithoutCancel(ctx), m.ID)
		return th, "resume", nil
	}
	// 2b) un repuesto (repuesto.go): ya restaurado, tocado y sondeado. Sirve
	// también al scale-out: es una máquina nueva que nadie usa. Va antes del
	// thaw porque no cuesta nada y comparte la memoria del dorado.
	if mc := g.tomarRepuesto(ctx, service); mc != nil {
		return mc, "spare", nil
	}
	// 3) alguna congelada: ~30 ms. Salvo con IdlePause o IdleRemove: una
	// réplica descongelada no comparte la memoria del dorado (R8-01), así
	// que se restaura y las congeladas que queden (de otra política, de otro
	// gateway) se borran aparte, sin retrasar esta petición.
	if sinCongelar(politica) {
		var congeladas []string
		for m := pick(api.StateWarm); m != nil; m = pick(api.StateWarm) {
			congeladas = append(congeladas, m.ID)
		}
		if len(congeladas) > 0 {
			go g.borrarCongeladas(context.WithoutCancel(ctx), service, congeladas)
		}
	}
	// También para el scale-out: una réplica que
	// el segador congeló vuelve mucho más barata que una restauración nueva,
	// y sin esto cada ráfaga dejaba otra máquina congelada en disco para
	// siempre (cada una con su fichero de memoria entero en macOS). El TTL se
	// renueva ANTES de despertarla: una vuelta del vigilante del daemon entre
	// el thaw y la renovación la volvería a congelar, y una congelada también
	// se puede renovar.
	for !sinCongelar(politica) {
		m := pick(api.StateWarm)
		if m == nil {
			break
		}
		t := time.Now()
		g.renovarTTL(ctx, m.ID)
		tr.Renew += time.Since(t)
		log.Printf("%s: thawing %s", service, m.Name)
		t = time.Now()
		th, err := g.client.Thaw(ctx, m.ID)
		tr.Wake += time.Since(t)
		if th != nil {
			tr.Daemon = th.Wake
		}
		if err != nil {
			g.mu.Lock()
			delete(g.adquiriendo, m.ID)
			g.mu.Unlock()
			if thawDescartable(ctx, err) {
				log.Printf("%s: could not thaw %s, trying another: %v", service, short(m.ID), err)
				descartadas[m.ID] = true
				continue
			}
			return nil, "", err
		}
		return th, "thaw", nil
	}
	// 4) instanciar del snapshot dorado
	t := time.Now()
	mc, err := g.runFresh(ctx, service)
	tr.Wake += time.Since(t)
	if err != nil {
		return nil, "", err
	}
	g.mu.Lock()
	if g.adquiriendo == nil {
		g.adquiriendo = map[string]bool{}
	}
	g.adquiriendo[mc.ID] = true
	g.mu.Unlock()
	return mc, "restore", nil
}

// thawDescartable dice si un thaw fallido es culpa de la máquina y merece
// probar con otra: el daemon contestó con un error que no es de capacidad
// (probar otra pediría la misma memoria o el mismo hueco) y el ctx sigue
// vivo. Un fallo de transporte no cuenta: el thaw pudo llegar a hacerse, y
// restaurar otra dejaría dos.
func thawDescartable(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if api.IsInsufficientMemory(err) || api.IsMachineLimit(err) {
		return false
	}
	var se *api.StatusError
	return errors.As(err, &se)
}

// port es el puerto del invitado al que se habla (ver Port).
func (g *Scheduler) port() int {
	if g.Port > 0 {
		return g.Port
	}
	return GuestPort
}

// runFresh crea una instancia NUEVA del servicio desde su snapshot dorado. Cada
// llamada da una microVM distinta (su propio machineID), que es lo que permite
// tener varias réplicas del mismo servicio a la vez.
func (g *Scheduler) runFresh(ctx context.Context, service string) (*api.Machine, error) {
	return g.runFreshWith(ctx, service, nil)
}

// runFreshWith es runFresh con etiquetas de más para la máquina nueva (la
// marca de sesión aislada).
func (g *Scheduler) runFreshWith(ctx context.Context, service string, extra map[string]string) (*api.Machine, error) {
	snap, err := g.snapshotFor(ctx, service)
	if err != nil {
		return nil, err
	}
	log.Printf("%s: instantiating from snapshot %s", service, snap.Name)
	var name string
	if g.NamePrefix != "" {
		name = g.NamePrefix + service + "-" + NewSessionKey()[:6]
	}
	// C9-09: un servicio que nunca congela (IdleRemove, IdlePause) pide
	// OnTTL remove. El daemon carga entonces la copia sin seguimiento de
	// páginas sucias (una salida de EPT menos por primera escritura a cada
	// página), y el TTL de seguridad la borra en vez de congelarla. Las de una
	// sesión aislada guardan la sesión: siguen como siempre.
	var onTTL string
	if extra[LabelIsolated] != "true" && sinCongelar(g.idleFor(service)) {
		onTTL = api.OnTTLRemove
	}
	return g.client.Run(ctx, api.RunRequest{
		Name:  name,
		From:  snap.Name,
		OnTTL: onTTL,
		// La política de salida viaja con el snapshot. Sin esto, un servicio
		// importado con -egress internet despierta sin red y cada llamada suya
		// al exterior falla con un "fetch failed" que no señala a ninguna parte.
		Egress: snap.Egress,
		// El techo de CPU también viaja con el snapshot: sin esto la restauración
		// caía al defaultCPUPct=50 del daemon y un servicio importado con más CPU
		// arrancaba estrangulado. 0 (snapshots viejos) deja que el daemon decida.
		CPUPct: snap.CPUPct,
		Labels: api.MergeLabels(api.MergeLabels(g.MachineLabels, extra),
			map[string]string{api.LabelService: service}),
		TTLSeconds: g.ttlSeconds(), // red de seguridad si el planificador muere
	})
}

// ttlSeconds es el TTL de las instancias del planificador: MachineTTL si se
// fijó, 2×idle si no, y 0 (ninguno) con MachineTTL negativo.
func (g *Scheduler) ttlSeconds() int {
	switch {
	case g.MachineTTL > 0:
		return int(g.MachineTTL.Seconds())
	case g.MachineTTL < 0:
		return 0
	}
	return int(g.idle.Seconds()) * 2
}

// renovarTTL reinicia en el daemon el reloj del TTL de una instancia que el
// planificador está usando.
//
// Quien congela por inactividad es el segador; el TTL (2×idle) es solo la red de
// seguridad por si el gateway muere. Pero el daemon lo cuenta desde que creó la
// máquina, y ni despertarla ni el tráfico HTTP que atiende lo reinician
// —despertar no debe alargar la vida de un sandbox—. Sin renovarlo, una
// instancia creada hace más de 2×idle, congelada por el segador y despertada por
// una petición, volvía a congelarse en la siguiente vuelta del vigilante del
// daemon (~10 s) con la petición a medias; y una que atendía sin parar se
// congelaba al cumplir 2×idle. Renovándolo al despertarla y en cada vuelta del
// segador (ver reapOnce), el TTL pasa a ser un arrendamiento: dura mientras el
// gateway viva, y si muere, vence.
//
// Contra un daemon sin la capacidad "renew" no hace nada: queda lo de antes.
//
// Un fallo no se da por renovado: la máquina queda en g.sinRenovar y el segador
// la vuelve a renovar en su vuelta siguiente. Devuelve el error para quien
// tenga que decidir algo con él (ver renovacionRechazada); nil si no había
// nada que renovar.
func (g *Scheduler) renovarTTL(ctx context.Context, id string) error {
	// Sin TTL (MachineTTL negativo) no hay reloj que renovar: renovar con 0
	// solo le costaría al daemon una llamada por instancia en cada vuelta.
	if g.client == nil || g.ttlSeconds() == 0 {
		return nil
	}
	// Si el daemon no contesta ni a /info, la renovación tampoco se hizo: es
	// un fallo como cualquier otro (a g.sinRenovar), no un "no hay nada que
	// renovar". Tratarlo como lo segundo dejaba sin latido a la instancia
	// hasta que tocara por umbral, y al adoptarla, sin renovar.
	sabe, err := g.sabeRenovar(ctx)
	if err == nil && !sabe {
		return nil
	}
	if err == nil {
		_, err = g.client.Renew(ctx, id, g.ttlSeconds())
	}
	g.mu.Lock()
	if err != nil {
		if g.sinRenovar == nil {
			g.sinRenovar = map[string]bool{}
		}
		g.sinRenovar[id] = true
	} else {
		delete(g.sinRenovar, id)
	}
	g.mu.Unlock()
	if err != nil {
		log.Printf("renew ttl %s: %v", short(id), err)
	}
	return err
}

// renovacionRechazada dice si el daemon rechazó la renovación por la máquina
// misma —no existe (404) o no está en marcha (409)— y no por un fallo suyo.
// Eso no se arregla insistiendo: la instancia no es adoptable ni vale la
// pena seguir latiendo por ella.
func renovacionRechazada(err error) bool {
	var se *api.StatusError
	return errors.As(err, &se) && (se.Code == http.StatusNotFound || se.Code == http.StatusConflict)
}

// mantenerTTL renueva el TTL de una máquina que no es del planificador —una del
// fondo o una efímera, que destruye quien la usa— mientras dure una llamada
// sobre ella.
//
// El segador solo late por las instancias de g.services y g.extra (ver
// reapOnce), y el tráfico HTTP no toca el reloj del daemon. Así, una del fondo
// sacada cerca de su edad máxima (TTL 2×idle+2m, retirada a los 2×idle) o una
// efímera del camino lento (TTL fijo) se congelaban debajo de una acción larga,
// y el cliente veía la llamada colgada sin causa aparente.
//
// La primera renovación es SÍNCRONA: a una del fondo le puede quedar menos de
// una vuelta del vigilante del daemon, y renovar en segundo plano dejaría esa
// carrera abierta. Después late cada TTL/3 hasta release, que lo corta y espera
// a que pare —quien llama destruye la máquina justo después—. Renueva con
// ttl_seconds 0: reinicia el reloj sin cambiar el plazo, así que si el gateway
// muere a media llamada la red de seguridad vence igual que antes.
//
// Un sandbox no se alarga por aquí: el daemon rechaza la renovación (tiene su
// propia ruta, con su tope), y ante un rechazo el latido para. Contra un daemon
// sin la capacidad "renew" no hace nada, como renovarTTL.
func (g *Scheduler) mantenerTTL(ctx context.Context, id string) (release func()) {
	nada := func() {}
	if g.client == nil {
		return nada
	}
	// Sin saber si renueva (/info falló) se intenta igual: un daemon sin la
	// capacidad contesta 404 y se queda en nada, como si se supiera.
	if sabe, err := g.sabeRenovar(ctx); err == nil && !sabe {
		return nada
	}
	mc, err := g.client.Renew(ctx, id, 0)
	if err != nil {
		log.Printf("renew ttl %s: %v", short(id), err)
		return nada
	}
	if mc.TTLSeconds <= 0 {
		return nada // sin TTL no hay nada que se pueda vencer
	}
	cada := time.Duration(mc.TTLSeconds) * time.Second / 3

	lctx, cancel := context.WithCancel(ctx)
	parado := make(chan struct{})
	go func() {
		defer close(parado)
		t := time.NewTicker(cada)
		defer t.Stop()
		for {
			select {
			case <-lctx.Done():
				return
			case <-t.C:
			}
			if _, err := g.client.Renew(lctx, id, 0); err != nil {
				if lctx.Err() != nil {
					return
				}
				log.Printf("renew ttl %s: %v", short(id), err)
				// Un 4xx no se arregla insistiendo: la máquina ya no existe o
				// es un sandbox. Un fallo del daemon sí puede ser pasajero.
				var se *api.StatusError
				if errors.As(err, &se) && se.Code < 500 {
					return
				}
			}
		}
	}()
	return func() {
		cancel()
		<-parado
	}
}

// sabeRenovar pregunta UNA vez al daemon si anuncia la capacidad "renew". Si no
// contesta, no se apunta nada, devuelve el error y se vuelve a preguntar la
// próxima vez: un fallo pasajero no es "no sabe".
func (g *Scheduler) sabeRenovar(ctx context.Context) (bool, error) {
	switch g.renewCap.Load() {
	case 1:
		return true, nil
	case 2:
		return false, nil
	}
	info, err := g.client.Info(ctx)
	if err != nil {
		return false, err
	}
	if info.Has("renew") {
		g.renewCap.Store(1)
		return true, nil
	}
	if g.renewCap.CompareAndSwap(0, 2) {
		log.Printf("the daemon can't renew machine TTLs (no \"renew\" capability): an instance may be frozen by its TTL while in use; upgrade kindling")
	}
	return false, nil
}

func (g *Scheduler) snapshotFor(ctx context.Context, service string) (*api.Snapshot, error) {
	snaps, err := g.client.Snapshots(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range snaps {
		if s.Service() == service || s.Name == service {
			return s, nil
		}
	}
	return nil, fmt.Errorf("%w for service %q", errNoSnapshot, service)
}

// errNoSnapshot: el servicio no tiene snapshot del que restaurar. El texto es
// el de siempre ("no snapshot for service ..."), que el gateway reconoce.
var errNoSnapshot = errors.New("no snapshot")

// alive comprueba que una instancia concreta sigue viva. Usa Get(id), no
// List(): List recorre el disco de TODAS las máquinas del daemon para
// calcular su ocupación, y ensure() lo llamaba aquí en cada thaw de una
// instancia con caché caducada, bajo el candado del servicio — con 200+
// máquinas y docenas de servicios era el tráfico dominante del socket del
// daemon (G-02).
//
// sabido dice si la respuesta es fiable: un 404 (ya no existe) o un estado
// distinto de running son una muerte; cualquier otro error (transporte, el
// daemon reiniciándose, el ctx cancelado) no dice nada de la máquina y da
// sabido=false (B-01).
func (g *Scheduler) alive(ctx context.Context, id string) (viva, sabido bool) {
	m, err := g.client.Get(ctx, id)
	if err != nil {
		return false, api.IsNotFound(err)
	}
	return m.State == api.StateRunning, true
}

// Reap congela las instancias que llevan demasiado tiempo sin recibir peticiones.
//
// Congelar y no eliminar es lo que hace que la siguiente petición cueste 30 ms en
// vez de 2,6 segundos: la herramienta sigue ahí, solo que dormida.
func (g *Scheduler) Reap(ctx context.Context) {
	t := time.NewTicker(g.idle / 3)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// El segador toca cinco subsistemas por vuelta. Un panico en
			// cualquiera de ellos mataria el gateway entero, y con el se
			// caerian TODOS los servicios a la vez — incluidos los que no
			// tienen nada que ver con el que fallo.
			panico.Contener("gateway.Reap", func() {
				g.reapOnce(ctx)
				if g.OnTick != nil {
					g.OnTick(ctx)
				}
				g.pool.evictStale(ctx, g.idle*2)
				g.PrewarmAll(ctx)
				g.KeepWarmAll(ctx)
			})
		}
	}
}

// prewarmMarginMiB es el colchón que el prewarm NO toca de la memoria disponible
// del anfitrión: parte para el propio host y parte para el tráfico real —una
// instancia de servicio despertándose fuera del fondo—. Precalentar hasta el
// último MiB dejaría sin aire justo a las peticiones que estamos intentando
// acelerar.
const prewarmMarginMiB = 512

// PrewarmAll rellena el fondo, pero con cabeza: primero los servicios que más se
// usan y solo mientras haya presupuesto de memoria.
//
// Antes rellenaba TODOS los snapshots por igual. Con la RAM justa eso significaba
// precalentar lo que nadie llama y que el servicio popular acabara pagando el 507.
// Ahora se ordena por popularidad (EMA de llegadas) y se para al agotar el
// presupuesto: los menos populares se quedan sin fondo hasta que se libere memoria.
func (g *Scheduler) PrewarmAll(ctx context.Context) {
	if g.pool.size == 0 || !g.Ephemeral {
		return
	}
	snaps, err := g.client.Snapshots(ctx)
	if err != nil {
		return
	}

	// Se pliega la popularidad al principio de cada pasada: esta cadencia es la
	// ventana de la media móvil, y de paso deja el historial persistido.
	g.pop.fold()

	type cand struct {
		svc, snap string
		mem       int
	}
	var cands []cand
	for _, s := range snaps {
		// Un servicio con estado usa UNA instancia persistente: pre-calentar
		// varias sería crear grafos paralelos que nadie reconcilia.
		if g.Skip != nil && g.Skip(s) {
			continue
		}
		svc := s.Name
		if n := s.Service(); n != "" {
			svc = n
		}
		cands = append(cands, cand{svc: svc, snap: s.Name, mem: s.MemMiB})
	}

	// Orden por popularidad (desc). Estable a propósito: sin historial todos
	// puntúan 0 y se conserva el orden del catálogo —el comportamiento de siempre—,
	// así un gateway recién arrancado no regresa a peor, solo deja de malgastar
	// memoria en lo que nadie usa en cuanto hay datos.
	sort.SliceStable(cands, func(i, j int) bool {
		return g.pop.score(cands[i].svc) > g.pop.score(cands[j].svc)
	})

	// Presupuesto de memoria. Se consulta la memoria disponible del anfitrión (la
	// misma que mira el guard del daemon) menos el margen, y cada copia cuesta su
	// huella medida (ver prewarmBudget); el 507 limpio de reserveMemory sigue
	// siendo la última red si aun así nos pasamos.
	budget, coste := g.prewarmBudget(ctx)
	ready := g.pool.stats()

	// Con historial, una puntuación 0 es "nadie lo llama": no se le da fondo.
	// Antes sí, y en efímero eso era churn para siempre: su copia caducaba por
	// edad (evictStale, 2 × idle) y la pasada siguiente la recreaba —restore e
	// initialize cíclicos— por cada servicio ocioso. Al primer uso vuelve a
	// puntuar y la reposición tras la llamada lo rellena; sin historial
	// (gateway recién nacido) se sigue rellenando todo, como siempre.
	conHistorial := g.pop.conHistorial()

	for _, c := range cands {
		if conHistorial && g.pop.score(c.svc) <= 0 {
			// El orden es por puntuación descendente: de aquí en adelante, todo 0.
			break
		}
		faltan := g.pool.size - ready[c.svc]
		if faltan <= 0 {
			continue
		}
		if mem := coste(c.snap, c.mem); mem > 0 {
			if budget < mem {
				// No cabe ni una instancia más: se acabó el presupuesto y el resto
				// —menos popular, por el orden— se queda sin fondo hasta que se
				// libere memoria.
				break
			}
			if mem*faltan > budget {
				faltan = budget / mem
			}
			budget -= mem * faltan
		}
		g.pool.fillN(ctx, c.svc, c.snap, faltan)
	}
}

// KeepWarmAll mantiene caliente la primaria de los servicios más populares en modo
// PERSISTENTE, para que la primera sesión no pague el arranque en frío. Es la
// hermana persistente de PrewarmAll: aquel llena el fondo EFÍMERO (instancias de un
// solo uso, consumidas por callEphemeral), y encima se apaga si !Ephemeral; este
// puebla g.services normales vía ensure(), que es de donde tiran las sesiones
// persistentes. Sin esto, el primer initialize de un servicio dormido entra en
// buildEntry→acquire→runFresh y se come los ~16 s de arranque en frío (Mac); con
// esto, la instancia ya existe (reutilización directa) o el segador la dejó WARM y
// solo se paga un thaw (~25 ms).
//
// Apagado por defecto (KeepWarm == 0): en un host con la RAM justa mantener
// calientes servicios que nadie llama fuerza desalojos. Es una palanca para hosts
// donde el cuello es el arranque, no la memoria.
//
// Deja que el segador la congele por ociosa: no se ancla. La siguiente pasada la
// re-asegura (reutiliza la RUNNING, o descongela la WARM), nunca vuelve a runFresh.
// Así la RAM sigue siendo honesta en hosts justos y aun así se elimina el arranque
// en frío del camino crítico.
func (g *Scheduler) KeepWarmAll(ctx context.Context) {
	if g.KeepWarm <= 0 {
		return
	}
	snaps, err := g.client.Snapshots(ctx)
	if err != nil {
		return
	}

	// La popularidad solo avanza si alguien la pliega una vez por pasada. En modo
	// persistente PrewarmAll sale antes de plegarla (el gate !Ephemeral), así que lo
	// hace este; si además corriera el efímero, PrewarmAll ya la plegó y no se
	// re-pliega para no adelantar dos veces la ventana de la media móvil.
	if !g.Ephemeral {
		g.pop.fold()
	}

	type cand struct {
		svc, snap string
		mem       int
	}
	var cands []cand
	for _, s := range snaps {
		// Un servicio con estado usa UNA instancia persistente; ya la mantiene
		// caliente su propio uso, no se fuerza aquí.
		if g.Skip != nil && g.Skip(s) {
			continue
		}
		svc := s.Name
		if n := s.Service(); n != "" {
			svc = n
		}
		cands = append(cands, cand{svc: svc, snap: s.Name, mem: s.MemMiB})
	}
	sort.SliceStable(cands, func(i, j int) bool {
		return g.pop.score(cands[i].svc) > g.pop.score(cands[j].svc)
	})

	budget, coste := g.prewarmBudget(ctx)
	warmed := 0
	for _, c := range cands {
		if warmed >= g.KeepWarm {
			break
		}
		// ¿Ya está caliente la primaria? No cuesta nada y cuenta para el cupo.
		g.mu.Lock()
		_, yaCaliente := g.services[c.svc]
		g.mu.Unlock()
		if yaCaliente {
			warmed++
			continue
		}
		// ¿Ya hay un ensure de este servicio en vuelo, lanzado por una pasada
		// anterior? Sin esto, cada vuelta del segador (idle/3) mientras el
		// servicio arranca en frío (hasta ~16 s bajo KVM anidado) apilaba otra
		// goroutine bloqueada en el mismo ensureLock, todas cargando el ctx del
		// segador para nada (G-05). ensure ya es idempotente bajo su candado —lo
		// que se evita es la ACUMULACIÓN de goroutines esperando en fila, no una
		// duplicación de instancias.
		if !g.keepwarmEnVuelo(c.svc) {
			warmed++
			continue
		}
		// Presupuesto: no despertar una primaria nueva si no cabe. Con la misma
		// estimación que PrewarmAll (huella medida, o mem_mib); el 507 del daemon
		// sigue siendo la última red.
		if mem := coste(c.snap, c.mem); mem > 0 {
			if budget < mem {
				g.keepwarmListo(c.svc)
				break
			}
			budget -= mem
		}
		// ensure() hace todo el trabajo pesado: candado por servicio, buildEntry y
		// registro en g.services. En una goroutine para no bloquear el segador ~16 s
		// por cada servicio en frío; la compuerta de arranque del daemon serializa los
		// encendidos de verdad, así que disparar varias a la vez es seguro. Contexto de
		// fondo sin tenant: es una acción del sistema, el primer usuario real la
		// adopta como dueña (ver ensure).
		warmed++
		go func(svc string) {
			// Como en el pool: la liberación va fuera de Contener, o un pánico
			// dejaría el servicio reservado para siempre y nadie volvería a
			// mantenerlo caliente. Y sin Contener, un pánico en ensure mataría
			// el gateway entero: esta goroutine ya no está dentro del Contener
			// del segador que la lanzó.
			defer g.keepwarmListo(svc)
			panico.Contener("gateway.keepwarm", func() {
				if _, err := g.ensure(ctx, svc); err != nil {
					log.Printf("keepwarm %s: %v", svc, err)
					return
				}
				log.Printf("%s: primary kept warm", svc)
			})
		}(c.svc)
	}
}

// keepwarmEnVuelo reserva, para KeepWarmAll, el "en vuelo" de un servicio:
// devuelve true si lo consigue (nadie lo tenía reservado), en cuyo caso quien
// llama debe liberarlo con keepwarmListo cuando el ensure termine. false si
// una pasada anterior ya tiene uno en marcha: no se apila otro (G-05).
func (g *Scheduler) keepwarmEnVuelo(service string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.keepwarming[service] {
		return false
	}
	if g.keepwarming == nil {
		g.keepwarming = map[string]bool{}
	}
	g.keepwarming[service] = true
	return true
}

// keepwarmListo libera la reserva de keepwarmEnVuelo.
func (g *Scheduler) keepwarmListo(service string) {
	g.mu.Lock()
	delete(g.keepwarming, service)
	g.mu.Unlock()
}

// prewarmPresupuestoDef es el presupuesto del prewarm cuando el daemon no da
// su memoria: antes era "sin límite", y un fallo de /procstats dejaba al fondo
// rellenarlo todo con el 507 como única red. Caben dos copias de 512 MiB.
const prewarmPresupuestoDef = 1024

// prewarmBudget es cuánta memoria del anfitrión se puede dedicar a precalentar,
// en MiB, y cuánto cuesta cada copia de un snapshot (coste). Si el daemon no da
// su memoria (error, o un daemon sin ella) el presupuesto es el fijo
// prewarmPresupuestoDef.
//
// El coste es la huella real (PSS en Linux, phys_footprint en macOS) media de
// las copias de ese snapshot que corren ahora, sin pasar de mem_mib; sin
// ninguna medida, mem_mib entero. Antes era siempre mem_mib, que en Linux es
// muy conservador —un MCP de 512 MiB ocioso ronda los 100-150 de PSS, y las
// copias de un mismo dorado comparten páginas—: el fondo se quedaba corto con
// RAM de sobra. Es la misma medida con la que reparte el nivel pausada
// (presupuestoDeHost).
func (g *Scheduler) prewarmBudget(ctx context.Context) (budget int, coste func(snap string, memMiB int) int) {
	porMem := func(_ string, memMiB int) int { return memMiB }
	ps, err := g.client.ProcStats(ctx)
	if err != nil || ps.AvailableMiB <= 0 {
		return prewarmPresupuestoDef, porMem
	}
	b := int(ps.AvailableMiB) - prewarmMarginMiB
	if b < 0 {
		b = 0
	}
	type acum struct{ suma, n int64 }
	huella := map[string]*acum{}
	for _, m := range ps.Machines {
		if m.From == "" || m.State != api.StateRunning || m.PSSMiB <= 0 {
			continue
		}
		a := huella[m.From]
		if a == nil {
			a = &acum{}
			huella[m.From] = a
		}
		a.suma += m.PSSMiB
		a.n++
	}
	return b, func(snap string, memMiB int) int {
		a := huella[snap]
		if a == nil {
			return memMiB
		}
		// Redondeo hacia arriba: mejor pasarse un MiB que meter una copia de más.
		media := int((a.suma + a.n - 1) / a.n)
		if memMiB > 0 && media > memMiB {
			return memMiB
		}
		return media
	}
}

// Drain destruye las instancias pre-calentadas y las máquinas de las sesiones
// aisladas. Se llama al parar el gateway.
func (g *Scheduler) Drain(ctx context.Context) {
	g.pop.fold() // deja el historial de popularidad en disco antes de irse
	g.pool.drain(ctx)
	g.DrainSpares(ctx)
	g.soltarAisladas(ctx)
}

// apartada es una víctima del segador mientras se duerme: su entrada, por si
// hay que reponerla, y el candado que se le tomó (nil si es una réplica).
type apartada struct {
	service string
	e       *entry
	l       *sync.Mutex
}

func (g *Scheduler) reapOnce(ctx context.Context) {
	// Lo que este pase saque del mapa (TTL vencido, dormidas, aisladas
	// caducadas) se avisa a OnForget al acabar, con g.mu suelto.
	defer g.avisarOlvidos()
	type victim = dormida
	var victims []victim

	g.mu.Lock()
	// Primero las sesiones aisladas caducadas: su máquina se DESTRUYE, así que
	// no tiene sentido elegirla además para congelar.
	caducadas := g.caducarAisladasLocked()
	// Con trabajo en vuelo NO se congela, por vieja que parezca: lastUse solo dice
	// cuándo llegó algo, no si sigue corriendo. Aplica igual a la primaria y a las
	// réplicas de scale-out; una réplica con sesiones activas mantiene su lastUse
	// fresco (ver route), así que solo se congelan las que de verdad quedaron
	// ociosas. Se recogen todas y se quitan después, para no mutar mientras se
	// recorre g.extra.
	for svc, e := range g.services {
		if e.inflight == 0 && time.Since(e.lastUse) > g.idle {
			victims = append(victims, victim{service: svc, id: e.machineID, memMiB: e.memMiB, aislada: e.aislada})
		}
	}
	for svc, es := range g.extra {
		for _, e := range es {
			if e.inflight == 0 && time.Since(e.lastUse) > g.idle {
				victims = append(victims, victim{service: svc, id: e.machineID, memMiB: e.memMiB, aislada: e.aislada})
			}
		}
	}
	// Las sesiones de una instancia que se congela dejan de ser enrutables: su
	// proceso servidor muere con ella.
	//
	// Salvo las aisladas: su máquina es suya y se congela CON su proceso, así
	// que la sesión sobrevive al thaw. Las caduca SessionTTL, no idle.
	for sid, rt := range g.routes {
		if _, aislada := g.aisladas[sid]; aislada {
			continue
		}
		// lastUse es cuándo LLEGÓ la última petición: una llamada de cinco
		// minutos la deja vieja mientras sigue corriendo, y borrar la ruta
		// daba 404 a la siguiente de esa sesión. Su instancia con trabajo en
		// vuelo no se congela (arriba), así que su sesión sigue valiendo.
		if e := g.entryByMachineLocked(rt.service, rt.machineID); e != nil && e.inflight > 0 {
			continue
		}
		if time.Since(rt.lastUse) > g.idle {
			delete(g.routes, sid)
		}
	}
	barrer := g.tocaBarrerLocked()
	// Latido del TTL de las que siguen despiertas (ver renovarTTL). El segador
	// pasa cada idle/3 y el TTL es 2×idle: renovando lo que lleva más de idle/2
	// sin renovar, entre dos renovaciones nunca pasa más de ~idle, y no se
	// molesta al daemon en cada vuelta por cada instancia. Con un MachineTTL
	// más corto que 2×idle el umbral baja a TTL/3; aun así el segador no pasa
	// más a menudo que cada idle/3, así que un TTL por debajo de ~idle no se
	// sostiene. Sin TTL no hay latido (ver renovarTTL).
	umbral := g.idle / 2
	if ttl := time.Duration(g.ttlSeconds()) * time.Second; ttl > 0 && ttl/3 < umbral {
		umbral = ttl / 3
	}
	// La que falló en su última renovación (g.sinRenovar) se reintenta ya,
	// sin esperar al umbral. renewedAt se apunta cuando la renovación sale
	// bien, no antes: apuntarla al elegir daba por hecha una que fallaba.
	type porRenovar struct {
		service string
		e       *entry
	}
	var renovar []porRenovar
	// Las elegidas para dormir no se renuevan: se congelan a continuación. Si
	// al final no se pueden apartar, la siguiente vuelta las renueva (el
	// umbral deja margen de sobra para saltarse una).
	victima := make(map[string]bool, len(victims))
	for _, v := range victims {
		victima[v.id] = true
	}
	marcar := func(svc string, e *entry) {
		if victima[e.machineID] {
			return
		}
		if g.ttlSeconds() > 0 && (g.sinRenovar[e.machineID] || time.Since(e.renewedAt) >= umbral) {
			renovar = append(renovar, porRenovar{svc, e})
		}
	}
	for svc, e := range g.services {
		marcar(svc, e)
	}
	for svc, es := range g.extra {
		for _, e := range es {
			marcar(svc, e)
		}
	}
	g.mu.Unlock()

	// El latido va ANTES de dormir y de enfriar las pausadas: congelar varias
	// tarda segundos (cada freeze vuelca la memoria), y una instancia con el
	// TTL al límite podía vencer en el daemon mientras esperaba su turno.
	for _, r := range renovar {
		err := g.renovarTTL(ctx, r.e.machineID)
		g.mu.Lock()
		switch {
		case err == nil:
			r.e.renewedAt = time.Now()
		case renovacionRechazada(err):
			// Ya no existe o no está en marcha (el daemon la congeló o la
			// borró por debajo): se descarta, y el siguiente ensure la
			// reconstruye o la descongela. Solo si sigue siendo esa entrada.
			if g.entryByMachineLocked(r.service, r.e.machineID) == r.e {
				log.Printf("%s: dropping instance %s, its TTL can't be renewed: %v", r.service, short(r.e.machineID), err)
				g.removeEntryLocked(r.service, r.e.machineID)
			}
		}
		g.mu.Unlock()
	}
	// Cada víctima se aparta como tomarPausada aparta una pausada: con el
	// candado de quien la despertaría (el del servicio si es la primaria, el
	// de su sesión si es de una aislada) y marcada en g.adquiriendo hasta que
	// dormir acabe con ella. Sin las dos cosas, un acquire concurrente no la
	// encontraba en el mapa, la veía "running" sin Transition en su List(), la
	// adoptaba y le ataba sesiones, y el freeze llegaba por debajo: 502 en la
	// primera petición. El candado hace esperar a ensure e isolatedSession
	// hasta que acabe el freeze (y entonces la descongelan); la marca aparta
	// al resto. TryLock, como evictLRU: si está ocupado alguien la está usando
	// ahora mismo, y se deja para la siguiente vuelta.
	//
	// Se aparta de una en una, justo antes de dormirla, y no todas de golpe:
	// con todas tomadas, una petición a la última esperaba detrás de los
	// freezes de las demás (B-02). Por eso se vuelve a comprobar que siga
	// ociosa: entre la selección y su turno pudo llegarle trabajo.
	apartadas := map[string]apartada{}
	soltarApartada := func(id string, reponer bool) {
		a, ok := apartadas[id]
		if !ok {
			return
		}
		delete(apartadas, id)
		g.mu.Lock()
		delete(g.adquiriendo, id)
		// Si no se pudo dormir sigue despierta: se repone, como en evictLRU.
		// Fuera del mapa el gateway la cree inexistente y el siguiente acquire
		// la adoptaría desde List() sin su tenant ni su lastUse.
		if reponer {
			g.reponerEntryLocked(a.service, a.e)
		}
		g.mu.Unlock()
		if a.l != nil {
			a.l.Unlock()
		}
	}
	// Un pánico en OnSleep o al dormir lo recoge panico.Contener en Reap, pero
	// lo apartado sin acabar quedaba con su candado y su marca para siempre:
	// el servicio no volvía a despertar (B-02). Se repone y se suelta.
	defer func() {
		for id := range apartadas {
			soltarApartada(id, true)
		}
	}()
	apartar := func(v dormida) bool {
		g.mu.Lock()
		e := g.entryByMachineLocked(v.service, v.id)
		if e == nil || g.adquiriendo[v.id] || e.inflight > 0 || time.Since(e.lastUse) <= g.idle {
			g.mu.Unlock()
			return false
		}
		var l *sync.Mutex
		switch {
		case e.aislada != "":
			if l = g.probarAislada(e.aislada); l == nil {
				g.mu.Unlock()
				return false
			}
		case g.services[v.service] == e:
			if l = g.ensureLock(v.service); !l.TryLock() {
				g.mu.Unlock()
				return false
			}
		}
		if g.adquiriendo == nil {
			g.adquiriendo = map[string]bool{}
		}
		g.adquiriendo[v.id] = true
		apartadas[v.id] = apartada{service: v.service, e: e, l: l}
		// La dirección se resuelve antes de quitarla del mapa: después ya no
		// queda la entrada de la que sacarla.
		addr := e.Addr(g.puertoDe(e))
		g.removeEntryLocked(v.service, v.id)
		g.mu.Unlock()
		// Antes de dormirla, con el invitado aún corriendo: así el cierre de
		// sus conexiones ociosas llega a él y el volcado no guarda conexiones
		// a medias que al despertar el host ya no reconoce.
		if g.OnSleep != nil {
			g.OnSleep(v.service, addr)
		}
		return true
	}
	g.dormirApartando(ctx, victims, apartar, func(v dormida, ok bool) {
		soltarApartada(v.id, !ok)
	})
	g.enfriarPausadas(ctx)
	for _, a := range caducadas {
		g.destruirAislada(ctx, a, "expired")
	}
	if barrer {
		g.barrerAisladas(ctx)
		if g.pool != nil {
			g.pool.barrerHuerfanas(ctx)
		}
	}
	// Los repuestos: latido de su TTL con el mismo umbral y reposición de los
	// que falten (los que se reclamaron y no se pudieron reponer, o los que
	// el desalojo por memoria quitó).
	g.mantenerRepuestos(ctx, umbral)
}

// ensureLock devuelve el candado de aprovisionamiento de un servicio.
func (g *Scheduler) ensureLock(service string) *sync.Mutex {
	v, _ := g.ensureMu.LoadOrStore(service, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// lockEnsure toma el candado de aprovisionamiento del servicio y comprueba,
// ya tomado, que sigue siendo el del mapa: ensure lo quita al ver que el
// servicio no tiene snapshot, y quien esperaba en el viejo no debe seguir con
// él mientras otro toma el nuevo.
func (g *Scheduler) lockEnsure(service string) *sync.Mutex {
	for {
		l := g.ensureLock(service)
		l.Lock()
		if v, ok := g.ensureMu.Load(service); ok && v == l {
			return l
		}
		l.Unlock()
	}
}

// evictLRU congela la instancia ociosa más antigua para liberar memoria.
//
// Devuelve el servicio sacrificado, o "" si no había ninguno que sacrificar —en
// cuyo caso quien llama debe rendirse de verdad, porque no hay nada que hacer.
//
// Nunca toca la instancia del servicio que pide sitio (sería absurdo), ni una
// con peticiones en vuelo: congelar debajo de una llamada en curso convierte un
// "espera un poco" en un fallo para alguien que ya estaba siendo atendido.
//
// FAIRNESS (reparto justo, NO seguridad): quien pide sitio sacrifica PRIMERO lo
// SUYO. Se busca víctima entre las instancias del mismo tenant que pide, y solo
// si no hay ninguna se recurre a las de otro. Así la presión de un tenant no
// desaloja el trabajo de otro mientras aún le quede algo propio ocioso que ceder.
// No aísla nada —todo comparte daemon y bridge— pero evita el accidente de que un
// cliente activo eche a los demás de la memoria.
// evictedPool es lo que devuelve evictLRU cuando lo que liberó fue una instancia
// del fondo de precalentadas y no un servicio. No es un nombre de servicio, y
// por eso no puede confundirse con uno: los nombres válidos no llevan espacios.
const evictedPool = "(warm pool)"

func (g *Scheduler) evictLRU(ctx context.Context, salvo, tenant string) string {
	// Antes que nada despierto, lo pausado: retiene RAM sin atender a nadie, y
	// congelarlo solo cuesta que su próximo despertar sea un thaw.
	// Se aparta con el candado de quien la despertaría (ver tomarPausada).
	if id, p, soltar := g.tomarPausadaMasVieja(); soltar != nil {
		congelada := g.congelarPausada(ctx, id, p)
		// Si el freeze falló, soltar la repone en vez de perderla del
		// registro reteniendo RAM sin dueño (G-04); se sigue con el camino
		// normal de desalojo por si hay algo despierto que sacrificar.
		soltar(congelada)
		if congelada {
			return p.service
		}
	}
	// pick elige la instancia ociosa más antigua, filtrando por tenant: con
	// mismo=true solo mira las del tenant que pide; con mismo=false, solo las de
	// los demás.
	// descartadas son las que ya se probaron y no se pudieron congelar. Sin
	// esto, evictLRU se rendia con la PRIMERA victima ocupada y devolvia un 507
	// al cliente habiendo RAM perfectamente liberable en otra instancia.
	descartadas := map[string]bool{}

	pick := func(mismo bool) (string, string) {
		var elegido, id string
		var masAntiguo time.Time
		consid := func(svc string, e *entry) {
			// Las aisladas de salvo SÍ valen: son de otras sesiones del mismo
			// servicio, y congelar la más vieja es justo lo que hace sitio a
			// una sesión nueva sin tocar a nadie activo.
			// Una reserva vigente es una sesión cuyo initialize va en camino
			// (aún sin Begin): congelarla en ese hueco le daba un invitado
			// pausado, como ya evitaba el segador (B-05).
			if (svc == salvo && e.aislada == "") || e.inflight > 0 || descartadas[e.machineID] || e.reservasLocked() > 0 {
				return
			}
			if mismo != (e.tenant == tenant) {
				return
			}
			if elegido == "" || e.lastUse.Before(masAntiguo) {
				elegido, masAntiguo, id = svc, e.lastUse, e.machineID
			}
		}
		// Candidatas: la primaria y las réplicas de scale-out de cada servicio. Una
		// réplica ociosa es tan sacrificable como cualquier otra instancia.
		for svc, e := range g.services {
			consid(svc, e)
		}
		for svc, es := range g.extra {
			for _, e := range es {
				consid(svc, e)
			}
		}
		return elegido, id
	}

	freeze := func(id string) error { return g.congelarConPlazo(ctx, id) }
	if g.freezeFn != nil {
		freeze = g.freezeFn
	}

	// Hasta tres victimas. Antes se probaba UNA: si estaba ocupada en su propio
	// ensure, evictLRU devolvia "" y el llamador respondia 507 aunque hubiera
	// otras instancias ociosas de sobra.
	const intentos = 3
	for i := 0; i < intentos; i++ {
		g.mu.Lock()
		// Primero lo propio; si no hay, lo ajeno.
		elegido, id := pick(true)
		if elegido == "" {
			elegido, id = pick(false)
		}
		if elegido == "" {
			g.mu.Unlock()
			return "" // ya no queda ninguna candidata
		}
		descartadas[id] = true
		victima := g.entryByMachineLocked(elegido, id)
		if victima == nil || g.adquiriendo[id] {
			g.mu.Unlock()
			continue
		}

		// Se aparta como en el segador (B-05): primero el candado de quien la
		// despertaría y la marca en adquiriendo, y solo entonces se saca del
		// mapa. Sacarla antes dejaba un hueco en que un ensure no la
		// encontraba, creaba otra máquina y dejaba la original sin dueño; y
		// sin la marca, un acquire la veía "running" en List(), la adoptaba y
		// el freeze llegaba por debajo.
		//
		// TryLock y no Lock: quien llama a evictLRU ya tiene tomado el candado
		// de SU servicio, y un Lock aquí podría cruzarse con él.
		var vlock *sync.Mutex
		if victima.aislada != "" {
			// La de una sesión aislada se despierta bajo SU candado, no el
			// del servicio (ver isolatedSession).
			vlock = g.probarAislada(victima.aislada)
		} else if l := g.ensureLock(elegido); l.TryLock() {
			vlock = l
		}
		if vlock == nil {
			g.mu.Unlock()
			continue // esa esta ocupada; se prueba otra
		}
		if g.adquiriendo == nil {
			g.adquiriendo = map[string]bool{}
		}
		g.adquiriendo[id] = true
		addr := victima.Addr(g.puertoDe(victima))
		g.removeEntryLocked(elegido, id)
		g.mu.Unlock()
		g.avisarOlvidos()

		if g.OnSleep != nil {
			g.OnSleep(elegido, addr)
		}
		// Una aislada guarda la sesión en su máquina: se congela siempre.
		dormirla := freeze
		if victima.marcada || (victima.aislada == "" && sinCongelar(g.idleFor(elegido))) {
			dormirla = func(id string) error { return g.borrarConPlazo(ctx, id) }
		}
		err := dormirla(id)
		g.mu.Lock()
		delete(g.adquiriendo, id)
		// Si NO se congeló, dejarla fuera es peor que no haberla tocado: el
		// gateway cree que no existe, y el siguiente ensure la adopta desde
		// List() cuando ya no toca.
		if err != nil {
			g.reponerEntryLocked(elegido, victima)
		}
		g.mu.Unlock()
		vlock.Unlock()
		if err != nil {
			log.Printf("could not freeze %s to make room: %v", elegido, err)
			continue
		}
		return elegido
	}

	// Segundo escalón: el fondo de precalentadas. Son máquinas restauradas que
	// no atienden a nadie, así que su RAM es la más barata de recuperar, pero
	// hasta ahora nadie la pedía: evictOne existía, con sus tests, y no se
	// llamaba desde ningún sitio. El resultado era un 507 al cliente teniendo
	// memoria perfectamente liberable dormida en el fondo.
	//
	// Va después de las instancias de servicio y no antes a propósito: retirar
	// una precalentada le cuesta un arranque en frío a la SIGUIENTE petición de
	// ese servicio, mientras que congelar una instancia ociosa solo le cuesta un
	// thaw de milisegundos a la suya.
	if g.pool != nil && g.pool.evictOne(ctx) {
		return evictedPool
	}
	// Tercero: los repuestos de OTROS servicios. Son lo mismo que una
	// precalentada (RAM sin nadie dentro), pero su servicio los pidió por
	// algo: van al final. El segador los repone cuando vuelva a caber.
	if g.evictRepuesto(ctx, salvo) {
		return evictedPool
	}
	return ""
}

// reponerEntryLocked devuelve al mapa una instancia que se saco para congelar y
// al final no se congelo. Se llama con g.mu tomado.
func (g *Scheduler) reponerEntryLocked(service string, e *entry) {
	// Una aislada nunca puede acabar de primaria: recibiría sesiones ajenas.
	if g.services[service] == nil && e.aislada == "" {
		g.services[service] = e
		return
	}
	for _, x := range g.extra[service] {
		if x.machineID == e.machineID {
			return // ya volvio por otro camino
		}
	}
	g.extra[service] = append(g.extra[service], e)
}

func short(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
