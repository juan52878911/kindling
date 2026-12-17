// Package daemon expone el gestor de microVMs por HTTP sobre un socket Unix.
package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/pprof"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/juan52878911/kindling/internal/events"
	"github.com/juan52878911/kindling/internal/guesthttp"
	"github.com/juan52878911/kindling/internal/machine"
	"github.com/juan52878911/kindling/internal/publicar"
	"github.com/juan52878911/kindling/pkg/api"
)

// Version es la versión del daemon que devuelve GET /info. La fija el binario
// al arrancar (cmd/kling: daemon.Version = main.Version); antes era una
// constante "0.1.0" que nunca se actualizaba, así que /info mentía y nadie
// podía comprobar compatibilidad contra ella.
var Version = "dev"

// Capabilities son las capacidades del API que este daemon sirve. Una extensión
// (p. ej. kindling-mcp) las consulta en GET /info antes de usar una ruta, en vez
// de deducirlas de la versión. Solo se añaden nombres; nunca se reutilizan.
var Capabilities = []string{"annotations", "store", "builders", "image-files", "exec", "sandboxes", "shell", "resize", "image-blobs", "guest-resync", "shares-copy", "shares-live", "renew", "pause", "fork", "credaudit", "db-attach", "graphs", "authz", "cow-grow", "ready", api.CapabilityMachineEnv, api.CapabilityMachineCmd, api.CapabilityGraphHealth, api.CapabilityVolumeWait, api.CapabilityStart, api.CapabilityDisk, api.CapabilityRegistryAuth, api.CapabilityOCIBlobs, "volume-clone", api.CapabilityPool, api.CapabilityEgressBlocked, api.CapabilityErrorCodes, api.CapabilityHostPorts, api.CapabilityImageSnapshots, api.CapabilityNested, "pprof", api.CapabilityProcesses, api.CapabilitySessions, api.CapabilityEgressSet, "files-dirs"}

// guestProgressTimeout es el plazo de INACTIVIDAD al leer el CUERPO de una
// respuesta del invitado: se renueva con cada Read que devuelve datos, así
// que una respuesta larga pero que progresa (el streaming de /exec, una
// descarga real) no expira, y un invitado que calla a medio cuerpo —o que
// gotea 1 byte cada minuto solo para mantener viva una goroutine, un FD y
// hasta GuestMaxBodyCap de búfer del daemon— sí (D-01).
//
// Deliberadamente NO toca la espera de las CABECERAS: eso sigue siendo
// plazoCabeceras en guestClient, generoso a propósito porque una
// herramienta dentro del invitado (un escaneo de semgrep, por ejemplo) puede
// tardar lo suyo en tener algo que contestar. Es la lectura del cuerpo, una
// vez que ya se sabe que hay alguien al otro lado, la que no debe poder
// colgarse para siempre.
//
// Variable y no const solo para que los tests puedan acortarla; nada más la
// cambia en el proceso real.
var guestProgressTimeout = 60 * time.Second

// guestProxyIdleTimeout es el plazo de inactividad del cuerpo en POST
// /machines/{ref}/guest. No puede ser guestProgressTimeout: un servidor MCP
// Streamable HTTP contesta con cabeceras de text/event-stream enseguida y manda
// el evento con el resultado cuando la herramienta acaba, y una respuesta de
// chat/completions sin streaming (internal/von) puede tardar minutos en un modelo en
// CPU. Se le da el mismo margen que a las cabeceras (plazoCabeceras de
// guestClient): lo que sí sigue acotado es el goteo infinito.
var guestProxyIdleTimeout = 5 * time.Minute

// guestRequestMaxBody es el tope de la petición a /guest, que lleva dentro el
// cuerpo entero que se reenvía al invitado (una llamada JSON-RPC con un fichero
// o una imagen en base64, un prompt largo). Va a la escala de la respuesta que
// se admite (GuestMaxBodyCap), no al MiB de los demás handlers JSON; el doble
// porque el cuerpo viaja como cadena JSON escapada.
const guestRequestMaxBody = 2 * api.GuestMaxBodyCap

// progressBody envuelve el cuerpo de una respuesta del invitado (resp.Body) y
// corta la lectura si un solo Read no vuelve en su plazo. Cerrar el cuerpo
// desde el lado del daemon hace que el Read bloqueado en la conexión real
// también se destrabe con un error, así que la goroutine que lo espera no se
// queda huérfana.
type progressBody struct {
	body  io.ReadCloser
	plazo time.Duration
	// buf es donde lee la goroutine; se copia a b solo si vuelve a tiempo.
	// Leer directamente en b dejaba que un Read tardío, tras el plazo,
	// escribiera en un buffer que el llamador ya había reutilizado. Solo hay
	// una goroutine a la vez: tras un plazo vencido, err queda fijado y no se
	// lanza ninguna más, así que buf no se comparte nunca.
	buf []byte
	err error
}

// wrapGuestBody es cómo se usa progressBody: se llama justo tras
// guestClient.Do, sobre resp.Body, antes de pasarlo a quien vaya a leerlo
// (LeerCuerpo, io.Copy). Usa guestProgressTimeout como plazo de inactividad.
func wrapGuestBody(body io.ReadCloser) io.ReadCloser {
	return wrapGuestBodyCon(body, guestProgressTimeout)
}

// wrapGuestBodyCon es wrapGuestBody con un plazo de inactividad propio. Lo usa
// el flujo de /exec/stream, donde un comando puede pasar legítimamente mucho
// más de guestProgressTimeout sin escribir nada (`sleep 120`, una compilación,
// `npm ci`): allí el plazo sale del timeout del propio comando.
func wrapGuestBodyCon(body io.ReadCloser, d time.Duration) io.ReadCloser {
	return &progressBody{body: body, plazo: d}
}

func (p *progressBody) Read(b []byte) (int, error) {
	if p.err != nil {
		return 0, p.err
	}
	if len(b) == 0 {
		return 0, nil
	}
	if cap(p.buf) < len(b) {
		p.buf = make([]byte, len(b))
	}
	buf := p.buf[:len(b)]
	type resultado struct {
		n   int
		err error
	}
	ch := make(chan resultado, 1)
	go func() { n, err := p.body.Read(buf); ch <- resultado{n, err} }()
	select {
	case r := <-ch:
		return copy(b, buf[:r.n]), r.err
	case <-time.After(p.plazo):
		_ = p.body.Close() // destraba el Read de la goroutine de arriba
		p.err = fmt.Errorf("the guest agent stopped answering (no data for %s)", p.plazo)
		return 0, p.err
	}
}

func (p *progressBody) Close() error { return p.body.Close() }

// guestClient reenvía peticiones al servidor dentro de la microVM. Es un
// singleton a nivel de paquete para que http.Client reúse sus conexiones
// entre llamadas al mismo invitado — recrearlo en cada request() obligaba a
// hacer un handshake TCP nuevo con cada tools/call.
// Timeout global NO: acota la petición entera, y al otro lado hay una microVM
// que puede estar descongelándose y una herramienta que puede tardar lo suyo
// —un escaneo de semgrep sobre un repo, por ejemplo—. Se acota la espera a las
// CABECERAS, que es lo que separa "está trabajando" de "no hay nadie"; una vez
// que llegan, wrapGuestBody acota por su cuenta el progreso del CUERPO.
//
// Sale de guesthttp.New: no sigue las redirecciones del invitado.
var guestClient = guesthttp.New(guestTransports, 0)

// guestTransports da un transporte por dirección de invitado, para poder
// soltar las conexiones de UNO cuando su red se desmonta (forgetIP) sin tocar
// las de los demás: con uno compartido, cada stop, rm o sandbox retirado
// cerraba las ociosas hacia TODAS las máquinas, y en un host con muchas altas
// y bajas cada exec volvía a abrir conexión.
var guestTransports = &transportesInvitado{}

// maxTransportesInvitado acota el mapa. En Linux cada transporte se olvida al
// desmontar la red de su máquina; en macOS la dirección es un reenvío de
// 127.0.0.1 con un puerto nuevo por VMM que nadie olvida (al morir kling-vz
// el reenvío se cierra y sus conexiones con él). Pasado el tope se empieza de
// cero: cuesta una conexión nueva por invitado, nada más.
const maxTransportesInvitado = 1024

type transportesInvitado struct {
	mu    sync.Mutex
	porID map[string]*http.Transport // host:puerto -> transporte
}

func (g *transportesInvitado) de(host string) *http.Transport {
	g.mu.Lock()
	defer g.mu.Unlock()
	if t := g.porID[host]; t != nil {
		return t
	}
	if g.porID == nil || len(g.porID) >= maxTransportesInvitado {
		for _, t := range g.porID {
			t.CloseIdleConnections()
		}
		g.porID = map[string]*http.Transport{}
	}
	// Sin ResponseHeaderTimeout: lo pone RoundTrip por petición (plazoCabeceras).
	t := &http.Transport{
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
	}
	g.porID[host] = t
	return t
}

// plazoCabeceras es cuánto se esperan las cabeceras del invitado si la petición
// no dice otra cosa (conPlazoCabeceras). Es por petición y no el
// ResponseHeaderTimeout del transporte porque /exec/stream necesita más: el
// agente no manda las cabeceras hasta la primera salida del comando, y un
// comando callado con -timeout de más de 5 min acababa en "net/http: timeout
// awaiting response headers" aunque estuviera trabajando. Variable y no const
// solo para que los tests puedan acortarla.
var plazoCabeceras = 5 * time.Minute

type clavePlazoCabeceras struct{}

// conPlazoCabeceras hace que las peticiones al invitado hechas con ctx esperen
// sus cabeceras hasta d en vez de plazoCabeceras.
func conPlazoCabeceras(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, clavePlazoCabeceras{}, d)
}

// errPlazoCabeceras: el invitado no mandó las cabeceras a tiempo.
var errPlazoCabeceras = errors.New("timeout awaiting response headers from the guest")

func (g *transportesInvitado) RoundTrip(req *http.Request) (*http.Response, error) {
	d := plazoCabeceras
	if v, ok := req.Context().Value(clavePlazoCabeceras{}).(time.Duration); ok && v > 0 {
		d = v
	}
	// El plazo solo cubre hasta las cabeceras: se cancela un contexto propio si
	// vence antes, y si no se para el reloj y el cuerpo sigue con el de quien
	// llama (cancel se suelta al cerrarlo).
	ctx, cancel := context.WithCancel(req.Context())
	var vencido atomic.Bool
	reloj := time.AfterFunc(d, func() { vencido.Store(true); cancel() })
	resp, err := g.de(req.URL.Host).RoundTrip(req.WithContext(ctx))
	parado := reloj.Stop()
	if err != nil {
		cancel()
		if vencido.Load() {
			err = fmt.Errorf("%w (%s)", errPlazoCabeceras, d)
		}
		return nil, err
	}
	if !parado {
		// Venció justo al llegar las cabeceras: el cuerpo ya está cancelado.
		resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("%w (%s)", errPlazoCabeceras, d)
	}
	// Un 101 (shell, carpetas vivas) trae un cuerpo en el que también se
	// escribe: quien lo recibe lo toma como io.ReadWriteCloser, y envolverlo
	// en un ReadCloser rompía kling shell ("could not be taken over").
	if rwc, ok := resp.Body.(io.ReadWriteCloser); ok {
		resp.Body = &cuerpoRWConCancel{ReadWriteCloser: rwc, cancel: cancel}
		return resp, nil
	}
	resp.Body = &cuerpoConCancel{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// cuerpoConCancel suelta el contexto de RoundTrip al cerrar el cuerpo.
type cuerpoConCancel struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cuerpoConCancel) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// cuerpoRWConCancel es cuerpoConCancel para la conexión de un 101.
type cuerpoRWConCancel struct {
	io.ReadWriteCloser
	cancel context.CancelFunc
}

func (c *cuerpoRWConCancel) Close() error {
	err := c.ReadWriteCloser.Close()
	c.cancel()
	return err
}

// CloseIdleConnections cierra las ociosas de todos (http.Client lo reenvía).
func (g *transportesInvitado) CloseIdleConnections() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, t := range g.porID {
		t.CloseIdleConnections()
	}
}

// forgetIP cierra las ociosas hacia ip (en cualquier puerto) y olvida sus
// transportes. Las peticiones en curso siguen en el suyo hasta acabar.
func (g *transportesInvitado) forgetIP(ip string) {
	if ip == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for host, t := range g.porID {
		h, _, err := net.SplitHostPort(host)
		if err != nil {
			h = host
		}
		if h == ip {
			t.CloseIdleConnections()
			delete(g.porID, host)
		}
	}
}

type Server struct {
	socket     string
	bus        *events.Bus
	mgr        *machine.Manager
	root       string
	fcBin      string
	socketUser string // a quién se cede el socket (vacío = a quien invocó sudo)

	store *store
	lock  *os.File // cerrojo de la raíz (ver bloquearRaiz); abierto mientras viva

	// fcVersion es la primera línea de `firecracker --version`, calculada una
	// vez al arrancar (D-02): GET /info la recalculaba en cada llamada con un
	// exec de más, y nada la cambia dentro de la vida del proceso —un binario
	// distinto en disco necesita un daemon nuevo para tenerse en cuenta.
	fcVersion string

	// authz es la política de autorización (authz.go). nil = sin política:
	// quien alcanza el socket manda sobre todo, como siempre.
	authz *Politica
	// identificar lee quién está al otro lado de una conexión. nil =
	// credencialesPar (SO_PEERCRED / LOCAL_PEERCRED); los tests ponen uno falso.
	identificar func(net.Conn) (Llamante, error)

	// constructor es el usuario sin privilegios de los constructores
	// aislados (builders_sinroot.go); nil = corren con el uid del daemon.
	// muConstructor los pone en fila: ver barrerProcesos.
	constructor   *usuarioConstructor
	muConstructor sync.Mutex
	// limitesCache da los topes de sus cachés (builders_cache.go); nil = los
	// de por defecto.
	limitesCache func() LimitesCacheConstruccion
	// muCacheOCI: los constructores (mientras corren) y GET/PUT /oci/blobs
	// la toman en lectura; el barrido de <root>/cache/oci, en escritura y
	// solo si no hay nadie (TryLock). Así no borra lo que alguien usa.
	muCacheOCI sync.RWMutex

	// construyendo es un cerrojo por nombre de imagen: dos construcciones
	// del mismo nombre van en fila (bloquearNombreImagen). Bajo muConstruyendo.
	muConstruyendo sync.Mutex
	construyendo   map[string]*cerrojoImagen
	// muRegistros guarda registries.json (registries.go).
	muRegistros sync.Mutex

	// pub publica los puertos de las máquinas (publicar.go); idleFreeze es
	// daemon.idle_freeze (nil o 0 = nunca).
	pub    *publicar.Publicador
	pubUna sync.Once
	// eventosDe cuenta los GET /events abiertos de cada inquilino (bajo
	// eventosMu): ver handleEvents.
	eventosMu  sync.Mutex
	eventosDe  map[string]int
	idleFreeze func() time.Duration
	// dueñoEventosUna instala dueñoDeEvento en el bus la primera vez que un
	// inquilino abre /events.
	dueñoEventosUna sync.Once

	// muestra es la última muestra de /metrics y cuándo se tomó (bajo
	// muestraMu): ver muestraMetrics. muestraEnCurso se cierra al acabar la
	// que se está tomando (nil = ninguna). muestrear es de dónde sale (nil =
	// mgr.ProcStats; los tests ponen una que cuenta).
	muestraMu      sync.Mutex
	muestra        api.ProcStats
	muestraEn      time.Time
	muestraEnCurso chan struct{}
	muestrear      func() api.ProcStats

	// agentesVistos es, por máquina, la firma de la vida de VMM en la que su
	// agente ya contestó (bajo agentesMu): ver agenteVisto.
	agentesMu     sync.Mutex
	agentesVistos map[string]string
	// tuneles cuenta los túneles TCP (tunel.go) abiertos por máquina.
	tuneles    tunelesAbiertos
	topesTunel topesTunel
	thaw       func(ctx context.Context, id string) (*api.Machine, error) // solo tests

	// vueloGuest son los bytes de /guest en vuelo (vueloGuestPeq, los de las
	// llamadas pequeñas), y sesionesGuest los exec, shell y ficheros abiertos
	// por inquilino (vuelo.go).
	vueloGuest    cupo
	vueloGuestPeq cupo
	sesionesGuest cupo
	// sondearAgente es cómo se espera al agente (nil = waitAgent; los tests
	// ponen uno que cuenta).
	sondearAgente func(context.Context, *api.Machine) error
}

// SetAuthz fija la política de autorización (nil = ninguna). Se llama antes de
// Listen: la política no cambia con el daemon en marcha. Sus cuotas las
// aplica el manager, que es quien puede contarlas sin carreras
// (internal/machine/cuota_inquilino.go).
func (s *Server) SetAuthz(p *Politica) {
	s.authz = p
	if p != nil && p.tieneCuotas() {
		s.mgr.SetCuotas(p.cuotaDe)
	} else {
		s.mgr.SetCuotas(nil)
	}
}

// SetShareConfig fija de dónde lee el daemon su configuración de carpetas
// compartidas (daemon.share_roots, daemon.share_copy_max_mib y la cuota de las
// rw, daemon.share_max_mib/share_max_files/share_min_free_mib). Se consulta en
// cada petición: cambiarla no pide reiniciar.
func (s *Server) SetShareConfig(f func() machine.ShareConfig) { s.mgr.SetShareConfig(f) }

// SetNetMiBps fija de dónde sale daemon.net_mibps, el caudal de red por
// defecto de cada microVM. Se lee en cada arranque en frío.
func (s *Server) SetNetMiBps(f func() int) { s.mgr.SetNetMiBps(f) }

// SetCoW fija el modo de copia de discos (daemon.cow). Se lee una vez, al
// arrancar: cambiarlo pide reiniciar el daemon. Ver docs/cow.md.
func (s *Server) SetCoW(c machine.CoWConfig) { s.mgr.SetCoW(c) }

// SetBattery fija el modo batería (ver internal/machine/bateria.go).
func (s *Server) SetBattery(c machine.BatteryConfig) { s.mgr.SetBattery(c) }

// SetMemPressure fija la reacción a la presión de memoria del host (ver
// internal/machine/presion_memoria.go).
func (s *Server) SetMemPressure(c machine.MemPressureConfig) { s.mgr.SetMemPressure(c) }

// SetIdleReclaim fija el reclamo de la RAM de las máquinas ociosas (ver
// internal/machine/reclamo_ociosas.go).
func (s *Server) SetIdleReclaim(c machine.IdleReclaimConfig) { s.mgr.SetIdleReclaim(c) }

func New(socket, root, fcBin, socketUser, runAs string) (*Server, error) {
	lock, err := bloquearRaiz(root)
	if err != nil {
		return nil, err
	}
	// Antes de cargar nada: una raíz de v0.4 no se abre a medias.
	if err := comprobarLinksV04(root); err != nil {
		lock.Close()
		return nil, err
	}
	// Antes del manager: al cargar reconcilia las máquinas vivas y levanta
	// sus proxies de credenciales, que toman ya el directorio de derrame.
	prepararRaizPlataforma(root)
	bus := events.New()
	mgr, err := machine.NewManager(root, fcBin, runAs, bus)
	if err != nil {
		lock.Close()
		return nil, err
	}

	st := &store{dir: filepath.Join(root, "store")}
	fcVersion := firecrackerVersion(fcBin)
	// Lo que se graba en cada dorado y contra lo que se comparan los que hay:
	// un dorado de otro VMM sale obsoleto en vez de fallar al despertar.
	mgr.FijarOrigen(Version, fcVersion)
	// Una máquina parada o borrada deja su IP a la siguiente (kling start
	// conserva la suya): lo que guardara guestClient contra ella es un TCP
	// muerto, y el primer exec del VMM nuevo se comía un RST. Solo las de esa
	// IP: las de las demás máquinas siguen valiendo.
	mgr.OnGuestGone(guestTransports.forgetIP)
	srv := &Server{socket: socket, bus: bus, mgr: mgr, root: root, fcBin: fcBin, socketUser: socketUser, store: st, lock: lock,
		fcVersion: fcVersion}
	// Los healthchecks de las aristas depends se ejecutan con el exec de aquí.
	mgr.FijarSondaExec(srv.sondaSalud)
	return srv, nil
}

// firecrackerVersion ejecuta `firecracker --version` una vez. Si el binario
// no está (daemon con AVISO de host, ver comprobarHost) o no contesta lo que
// se espera, devuelve "": GET /info sencillamente omite el campo, igual que
// antes.
func firecrackerVersion(bin string) string {
	out, err := exec.Command(bin, "--version").Output()
	if err != nil {
		return ""
	}
	line, _, _ := bytes.Cut(out, []byte{'\n'})
	return string(line)
}

// rutas es la tabla del API: cada ruta con su acción de autorización (ver
// authz.go). Es el ÚNICO sitio donde se registra una ruta, así que ninguna se
// queda sin decidir quién puede usarla.
func (s *Server) rutas() []ruta {
	return []ruta{
		{"GET /info", AccionInfo, nil, s.handleInfo},
		{"GET /machines", AccionListar, nil, s.handleList},
		{"POST /machines", AccionCrear, revisarRun, s.conPublicacion(s.handleRun)},
		{"GET /machines/{ref}", AccionMaquina, nil, s.handleGet},
		{"POST /machines/{ref}/freeze", AccionMaquina, nil, s.handleFreeze},
		{"POST /machines/{ref}/thaw", AccionMaquina, nil, s.handleThaw},
		{"POST /machines/{ref}/pause", AccionMaquina, nil, s.handlePause},
		{"POST /machines/{ref}/squeeze", AccionMaquina, nil, s.handleSqueeze},
		{"POST /machines/{ref}/resize", AccionMaquina, nil, s.handleResize},
		{"POST /machines/{ref}/mmds", AccionMaquina, nil, s.handleMMDS},
		{"POST /machines/{ref}/credentials", AccionMaquina, revisarCredenciales, s.handleCredentials},
		{"DELETE /machines/{ref}/credentials/{env}", AccionMaquina, nil, s.handleRemoveCredential},
		{"POST /machines/{ref}/stop", AccionMaquina, nil, s.handleStop},
		{"POST /machines/{ref}/start", AccionMaquina, nil, s.handleStart},
		{"DELETE /machines/{ref}", AccionMaquina, nil, s.handleRemove},
		{"PUT /machines/{ref}/labels", AccionMaquina, revisarEtiquetas, s.handleLabels},
		// Solo admin (el gateway): un inquilino podría reclamar una máquina sin
		// dueño que no es suya (las del admin no llevan kling.owner).
		{"POST /sandboxes/claim", AccionAdmin, nil, s.handleClaim},
		{"POST /machines/{ref}/commit", AccionMaquina, revisarCommit, s.handleCommit},
		{"POST /images", AccionAdmin, nil, s.handleBuildImage},
		{"GET /images", AccionImagenes, nil, s.handleImages},
		{"DELETE /images/{name}", AccionAdmin, nil, s.handleRemoveImage},
		{"GET /image-snapshots", AccionAdmin, nil, s.handleImageSnapshots},
		{"DELETE /image-snapshots", AccionAdmin, nil, s.handlePruneImageSnapshots},
		{"GET /volumes", AccionAdmin, nil, s.handleVolumes},
		{"POST /volumes", AccionAdmin, nil, s.handleCreateVolume},
		{"DELETE /volumes/{name}", AccionAdmin, nil, s.handleRemoveVolume},
		{"POST /volumes/{name}/populate", AccionAdmin, nil, s.handlePopulateVolume},
		{"POST /volumes/{name}/clone", AccionAdmin, nil, s.handleCloneVolume},
		{"GET /volumes/{name}/snapshots", AccionAdmin, nil, s.handleVolumeSnapshots},
		{"POST /volumes/{name}/snapshots", AccionAdmin, nil, s.handleSnapshotVolume},
		{"POST /volumes/{name}/restore", AccionAdmin, nil, s.handleRestoreVolume},
		{"DELETE /volumes/{name}/snapshots/{snap}", AccionAdmin, nil, s.handleRemoveVolumeSnapshot},
		{"GET /registries", AccionAdmin, nil, s.handleRegistries},
		{"POST /registries", AccionAdmin, nil, s.handleRegistryLogin},
		{"DELETE /registries/{host}", AccionAdmin, nil, s.handleRegistryLogout},
		{"GET /images/{name}/recipe", AccionAdmin, nil, s.handleImageRecipe},
		{"GET /images/{name}/files", AccionAdmin, nil, s.handleGetImageFile},
		{"PUT /images/{name}/files", AccionAdmin, nil, s.handlePutImageFile},
		{"GET /images/{name}/blob", AccionAdmin, nil, s.handleGetImageBlob},
		{"PUT /images/{name}/blob", AccionAdmin, nil, s.handlePutImageBlob},
		{"GET /oci/blobs/{digest}", AccionAdmin, nil, s.handleGetOCIBlob},
		{"PUT /oci/blobs/{digest}", AccionAdmin, nil, s.handlePutOCIBlob},
		{"GET /snapshots", AccionListar, nil, s.handleSnapshots},
		{"GET /snapshots/{name}", AccionSnapLeer, nil, s.handleSnapshot},
		{"PUT /snapshots/{name}/annotations/{key}", AccionSnapEscribir, nil, s.handleSetAnnotation},
		{"PUT /snapshots/{name}/credentials", AccionSnapEscribir, revisarCredenciales, s.handleSnapshotCredentials},
		{"GET /snapshots/{name}/pool", AccionSnapLeer, nil, s.handleGetPool},
		{"PUT /snapshots/{name}/pool", AccionSnapEscribir, nil, s.handleSetPool},
		{"POST /snapshots/{name}/warm", AccionSnapEscribir, nil, s.handleWarmSnapshot},
		{"DELETE /snapshots/{name}/annotations/{key}", AccionSnapEscribir, nil, s.handleRemoveAnnotation},
		{"GET /store/{ns}", AccionAdmin, nil, s.handleStoreKeys},
		{"GET /store/{ns}/{key}", AccionAdmin, nil, s.handleStoreGet},
		{"PUT /store/{ns}/{key}", AccionAdmin, nil, s.handleStorePut},
		{"DELETE /store/{ns}/{key}", AccionAdmin, nil, s.handleStoreDelete},
		{"DELETE /snapshots/{name}", AccionSnapEscribir, nil, s.handleRemoveSnapshot},
		{"GET /machines/{ref}/logs", AccionMaquina, nil, s.handleLogs},
		{"GET /machines/{ref}/credaudit", AccionMaquina, nil, s.handleCredAudit},
		{"GET /machines/{ref}/egress", AccionMaquina, nil, s.handleEgress},
		{"PATCH /machines/{ref}/egress", AccionMaquina, nil, s.handleSetEgress},
		{"POST /machines/{ref}/guest", AccionMaquina, nil, s.handleGuest},
		{"POST /machines/{ref}/renew", AccionMaquina, nil, s.handleRenew},
		{"GET /machines/{ref}/ready", AccionMaquina, nil, s.handleReady},
		{"POST /machines/{ref}/hooks", AccionMaquina, nil, s.handleHooks},
		{"POST /machines/{ref}/exec", AccionMaquina, nil, s.handleExec},
		{"POST /machines/{ref}/shell", AccionMaquina, nil, s.handleShell},
		{"GET /machines/{ref}/tcp", AccionMaquina, nil, s.handleTCP},
		{"POST /machines/{ref}/processes", AccionMaquina, nil, s.handleProcesos},
		{"GET /machines/{ref}/processes", AccionMaquina, nil, s.handleProcesos},
		{"GET /machines/{ref}/processes/{pid}", AccionMaquina, nil, s.handleProcesos},
		{"DELETE /machines/{ref}/processes/{pid}", AccionMaquina, nil, s.handleProcesos},
		{"GET /machines/{ref}/processes/{pid}/output", AccionMaquina, nil, s.handleProcesos},
		{"POST /machines/{ref}/processes/{pid}/signal", AccionMaquina, nil, s.handleProcesos},
		{"POST /machines/{ref}/sessions", AccionMaquina, nil, s.handleProcesos},
		{"GET /machines/{ref}/sessions", AccionMaquina, nil, s.handleProcesos},
		{"GET /machines/{ref}/sessions/{id}", AccionMaquina, nil, s.handleProcesos},
		{"DELETE /machines/{ref}/sessions/{id}", AccionMaquina, nil, s.handleProcesos},
		{"GET /machines/{ref}/files", AccionMaquina, nil, s.handleFiles},
		{"PUT /machines/{ref}/files", AccionMaquina, nil, s.handleFiles},
		{"DELETE /machines/{ref}/files", AccionMaquina, nil, s.handleFiles},
		{"POST /shares/uploads", AccionAdmin, nil, s.handleShareUpload},
		{"POST /sandboxes", AccionCrear, revisarSandbox, s.handleCreateSandbox},
		{"GET /sandboxes", AccionListar, nil, s.handleListSandboxes},
		{"GET /sandboxes/{ref}", AccionMaquina, nil, s.handleGetSandbox},
		{"POST /sandboxes/{ref}/renew", AccionMaquina, nil, s.handleRenewSandbox},
		{"POST /sandboxes/{ref}/fork", AccionMaquina, revisarFork, s.handleForkSandbox},
		{"DELETE /sandboxes/{ref}", AccionMaquina, nil, s.handleRemoveSandbox},
		{"POST /graphs", AccionCrear, revisarGrafo, s.handleGraphUp},
		{"GET /graphs", AccionListar, nil, s.handleGraphs},
		{"GET /graphs/{ref}", AccionGrafo, nil, s.handleGraph},
		{"POST /graphs/{ref}/freeze", AccionGrafo, nil, s.handleGraphFreeze},
		{"POST /graphs/{ref}/thaw", AccionGrafo, nil, s.handleGraphThaw},
		{"POST /graphs/{ref}/snapshot", AccionGrafo, nil, s.handleGraphSnapshot},
		{"POST /graphs/{ref}/fork", AccionGrafo, nil, s.handleGraphFork},
		{"DELETE /graphs/{ref}", AccionGrafo, nil, s.handleGraphRemove},
		{"GET /events", AccionListar, nil, s.handleEvents},
		// Cualquier rol válido; las series por máquina, solo el admin (ver handleMetrics).
		{"GET /metrics", AccionListar, nil, s.handleMetrics},
		{"GET /procstats", AccionAdmin, nil, s.handleProcStats},
		// Perfiles de Go del daemon, solo para el admin: ver handlePprof.
		{"GET /debug/pprof/", AccionAdmin, nil, s.handlePprof},
		{"POST /cow/store/grow", AccionAdmin, nil, s.handleGrowCoWStore},
		{"POST /machines/{ref}/publish", AccionMaquina, nil, s.handlePublish},
		{"DELETE /machines/{ref}/publish", AccionMaquina, nil, s.handleUnpublish},
		{"GET /publish", AccionListar, nil, s.handlePublications},
	}
}

// handlePprof sirve /debug/pprof del propio daemon (goroutines, heap, CPU,
// traza), para medir lo que gasta: goroutines vivas durante un kling cp,
// asignaciones de un vigilante. Una sola ruta que reparte como el mux de
// net/http/pprof; solo el admin, que ya puede todo lo demás, porque un
// volcado de goroutines enseña rutas y argumentos de todas las máquinas y
// /debug/pprof/profile deja a quien llama elegir cuántos segundos perfilar.
func (s *Server) handlePprof(w http.ResponseWriter, r *http.Request) {
	switch strings.TrimPrefix(r.URL.Path, "/debug/pprof/") {
	case "cmdline":
		pprof.Cmdline(w, r)
	case "profile":
		pprof.Profile(w, r)
	case "symbol":
		pprof.Symbol(w, r)
	case "trace":
		pprof.Trace(w, r)
	default:
		pprof.Index(w, r)
	}
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	for _, rt := range s.rutas() {
		// Dentro de autorizar: despertar una máquina es cosa de quien puede.
		if despertar, ok := usoDeMaquina[rt.patron]; ok {
			rt.h = s.conUso(rt.h, despertar)
		}
		mux.HandleFunc(rt.patron, s.autorizar(rt))
	}
	return conVersionAPI(sinBarrasEscapadas(sinRutaEnJSON(mux)))
}

// sinRutaEnJSON contesta en JSON ({"message", "code"}, como cualquier otro
// error) el 404 de una ruta que no existe y el 405 de un método que no le va.
// El mux los escribía en texto plano ("404 page not found"), y quien leía el
// cuerpo como api.Error se quedaba sin mensaje ni código. El código HTTP no
// cambia: es lo que un cliente mira para saber que el daemon es anterior a
// una ruta (api.IsUnsupported).
func sinRutaEnJSON(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, patron := mux.Handler(r); patron != "" {
			mux.ServeHTTP(w, r)
			return
		}
		cap := &capturaMux{cab: http.Header{}}
		mux.ServeHTTP(cap, r)
		switch cap.code {
		case http.StatusNotFound:
			fail(w, cap.code, fmt.Errorf("no route %s %s in this daemon (version %s)", r.Method, r.URL.Path, Version))
		case http.StatusMethodNotAllowed:
			w.Header().Set("Allow", cap.cab.Get("Allow"))
			fail(w, cap.code, fmt.Errorf("method %s is not allowed on %s (allowed: %s)", r.Method, r.URL.Path, cap.cab.Get("Allow")))
		default:
			// Una redirección del mux (una ruta sin limpiar): tal cual.
			for k, v := range cap.cab {
				w.Header()[k] = v
			}
			w.WriteHeader(cap.code)
			_, _ = w.Write(cap.cuerpo.Bytes())
		}
	})
}

// capturaMux guarda lo que el mux escribe por su cuenta (sinRutaEnJSON).
type capturaMux struct {
	cab    http.Header
	code   int
	cuerpo bytes.Buffer
}

func (c *capturaMux) Header() http.Header { return c.cab }
func (c *capturaMux) WriteHeader(code int) {
	if c.code == 0 {
		c.code = code
	}
}
func (c *capturaMux) Write(b []byte) (int, error) {
	if c.code == 0 {
		c.code = http.StatusOK
	}
	return c.cuerpo.Write(b)
}

// usoDeMaquina son las rutas que cuentan como usar la máquina para el modo
// batería (machine.Usar): mientras haya una en curso, o hasta un rato después,
// no se pausa ni se le baja la QoS. El valor dice si además la despiertan si
// el modo batería la pausó: las que hablan con el invitado. Exec, shell y
// ficheros ya la despiertan solos (ExecTarget), pero no la llamada al
// invitado. Las de consulta (GET /machines/{ref}, ready) no cuentan: un panel
// que pregunta cada pocos segundos no debe mantenerla despierta.
var usoDeMaquina = map[string]bool{
	"POST /machines/{ref}/exec":                   true,
	"POST /machines/{ref}/shell":                  true,
	"GET /machines/{ref}/tcp":                     true,
	"POST /machines/{ref}/processes":              true,
	"GET /machines/{ref}/processes/{pid}/output":  true,
	"POST /machines/{ref}/processes/{pid}/signal": true,
	"POST /machines/{ref}/sessions":               true,
	"GET /machines/{ref}/files":                   true,
	"PUT /machines/{ref}/files":                   true,
	"DELETE /machines/{ref}/files":                true,
	"POST /machines/{ref}/guest":                  true,
	"POST /machines/{ref}/hooks":                  true,
	"GET /machines/{ref}/logs":                    false,
}

// conUso envuelve h con machine.Usar (ver usoDeMaquina).
func (s *Server) conUso(h http.HandlerFunc, despertar bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		defer s.mgr.Usar(r.Context(), r.PathValue("ref"), despertar)()
		h(w, r)
	}
}

// conVersionAPI pone en cada respuesta el API y la versión del daemon: el
// cliente (pkg/api) los compara sin tener que preguntar /info en cada orden
// (ver api.APIVersion).
func conVersionAPI(h http.Handler) http.Handler {
	apiVer := strconv.Itoa(api.APIVersion)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(api.HeaderAPI, apiVer)
		w.Header().Set(api.HeaderVersion, Version)
		h.ServeHTTP(w, r)
	})
}

// sinBarrasEscapadas rechaza las rutas con una barra escapada (%2F). El mux
// desescapa cada segmento ANTES de casarlo con el patrón, así que
// DELETE /volumes/..%2Fimages%2Fmin llegaba al handler con el nombre
// "../images/min" y borraba la imagen base, y lo mismo con cualquier {name} o
// {ref} que acabe en una ruta del disco. Ningún nombre legítimo (máquina,
// imagen, volumen, snapshot) lleva una barra, así que se corta aquí la clase
// entera; los nombres se validan además donde se construye la ruta.
func sinBarrasEscapadas(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// La contrabarra se mira también ya desescapada: %5C es como Go la
		// escapa por defecto, así que con %5C (mayúscula) RawPath queda vacío
		// y mirar solo RawPath no la veía.
		if raw := r.URL.RawPath; strings.ContainsRune(r.URL.Path, '\\') || raw != "" && (strings.Contains(raw, "%2F") || strings.Contains(raw, "%2f") ||
			strings.Contains(raw, "%5C") || strings.Contains(raw, "%5c")) {
			fail(w, http.StatusBadRequest, errors.New("escaped slashes are not allowed in the path: no name contains one"))
			return
		}
		h.ServeHTTP(w, r)
	})
}

// Listen sirve hasta que se cancele el contexto.
func (s *Server) Listen(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Dir(s.socket), 0o755); err != nil {
		return err
	}
	// Un socket huérfano de una ejecución anterior impediría escuchar.
	if err := os.Remove(s.socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// El limite de sun_path son 104 bytes en macOS y 108 en Linux, y pasarse da
	// "bind: invalid argument", que no menciona ni la longitud ni el socket.
	if n := len(s.socket); n >= 104 {
		return fmt.Errorf("socket path is %d bytes and a unix socket allows about 104: %s", n, s.socket)
	}
	// 0660, y el daemon necesita root por KVM, pero el CLI entra como usuario
	// normal (por SSH, `kling dial-stdio`): el socket se cede a ese usuario y a
	// su grupo en lugar de obligar a que todo el CLI vaya con sudo. Sin seguir
	// enlaces: ver escucharSocket.
	uid, gid, ceder := s.socketOwner()
	ln, err := escucharSocket(s.socket, ceder, uid, gid)
	if err != nil {
		return err
	}
	// Quién es el socket, para borrarlo al salir solo si sigue siendo este.
	mio, err := os.Lstat(s.socket)
	if err != nil {
		log.Printf("warning: can't stat the new socket %s (it won't be removed on exit): %v", s.socket, err)
	}

	// Vigilancia de vida: una microVM puede morir sola (pánico del invitado, OOM
	// del host). Decir "running" sobre algo muerto haría que el gateway enrutara
	// peticiones a la nada.
	s.mgr.Watch(ctx, 10*time.Second)
	s.arrancarPublicador(ctx)

	srv := &http.Server{
		Handler:     s.routes(),
		ConnContext: s.conContexto,
		// Sin timeouts, un cliente que abre la conexión y nunca termina
		// el header mantiene una goroutine y un FD indefinidamente. El
		// daemon controla root: este es el tipo de superficie que no
		// debe existir.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}
	// El apagado se ORDENA desde una goroutine pero se COMPLETA en el camino
	// principal. Es la diferencia entre limpiar y creer que se limpió:
	// srv.Shutdown hace que Serve retorne de inmediato, así que todo lo que se
	// ponga detrás del Shutdown dentro de esta goroutine corre contra la salida
	// del proceso y normalmente la pierde.
	shutdownDone := make(chan struct{})
	go func() {
		<-ctx.Done()
		sc, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sc)
		close(shutdownDone)
	}()

	// Los externos que hacen falta para arrancar una microVM. Solo se comprobaba la
	// red (`ip`, `iptables`), asi que el daemon se quedaba escuchando y aceptando
	// peticiones sin `firecracker`, sin `setpriv` y sin `mkfs.ext4`. `setpriv` era el
	// peor: no lo cubria ninguna comprobacion y fallaba por microVM en pleno arranque.
	//
	// Sigue siendo AVISO y no error: el daemon vale para inspeccionar estado aunque no
	// pueda arrancar nada. Pero ahora los nombra TODOS de golpe.
	s.comprobarHost()
	if aviso := avisoDisco(s.mgr.Telemetria().DiscoLibreMiB, machine.MinFreeDiskMiB(), s.root); aviso != "" {
		log.Print(aviso)
	}

	if s.mgr.PrivWarning != "" {
		log.Printf("SECURITY WARNING: %s", s.mgr.PrivWarning)
	}
	if s.mgr.CgroupWarning != "" {
		log.Printf("WARNING: no CPU limit per microVM: %s", s.mgr.CgroupWarning)
	}
	if s.mgr.JailerWarning != "" {
		log.Printf("SECURITY WARNING: %s", s.mgr.JailerWarning)
	}
	if s.mgr.JailerBlocked != "" {
		log.Printf("WARNING: %s", s.mgr.JailerBlocked)
	}
	if s.authz != nil {
		log.Printf("authz policy %s: operations are authorized per caller (docs/authz.md)", s.authz.Ruta)
	} else {
		log.Printf("no authz policy (%s): whoever reaches the socket controls everything", RutaAuthzPorDefecto)
	}
	log.Printf("kling daemon %s listening on %s (root=%s)", Version, s.socket, s.root)
	if err := srv.Serve(s.escuchaConTope(ln)); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}

	// Serve retorna en cuanto se cierran los listeners, pero Shutdown sigue
	// drenando las peticiones en vuelo. Esperarlo antes de tocar nada garantiza
	// que ninguna petición cambie el estado después de la limpieza.
	<-shutdownDone
	// Con las peticiones ya drenadas, esta es la última escritura del estado.
	// Shutdown se rinde a los 5 s, y una petición lenta (un freeze de varios
	// GiB) o una operación del vigilante puede seguir en marcha: Close espera
	// a las operaciones de ciclo de vida en curso antes de cerrar la escritura
	// (con plazo), y la que acabe aún más tarde escribe su propia foto. Perder
	// la última transición hace que el arranque siguiente reconstruya algo
	// que no es.
	s.mgr.Close()
	quitarSocketSiEsMio(s.socket, mio)
	return nil
}

// avisoDisco es el aviso de arranque por poco disco bajo raiz (libre y
// minimo en MiB; libre < 0 = no se pudo medir): por debajo del mínimo no se
// admite ninguna máquina, y cerca de él (menos del doble) cada congelación
// puede ser la que lo cruce. Sin aviso, "".
func avisoDisco(libre, minimo int64, raiz string) string {
	switch {
	case minimo <= 0:
		return ""
	case libre < 0:
		return fmt.Sprintf("WARNING: couldn't measure the free disk under %s: the disk admission checks are off", raiz)
	case libre < minimo:
		return fmt.Sprintf("WARNING: only %d MiB of disk left under %s, below the %d MiB minimum: no machine "+
			"will be admitted until there is more (KLING_MIN_FREE_DISK_MIB)", libre, raiz, minimo)
	case libre < 2*minimo:
		return fmt.Sprintf("WARNING: only %d MiB of disk left under %s, close to the %d MiB minimum below which "+
			"no machine is admitted (KLING_MIN_FREE_DISK_MIB)", libre, raiz, minimo)
	}
	return ""
}

// socketOwner resuelve a quién ceder el socket: al usuario indicado por
// configuración o, si no lo hay, a quien haya invocado sudo.
func (s *Server) socketOwner() (uid, gid int, ok bool) {
	if !cederSocket {
		return 0, 0, false // macOS: el daemon ya es el usuario; no hay a quién cederlo
	}
	if s.socketUser != "" {
		u, err := user.Lookup(s.socketUser)
		if err != nil {
			log.Printf("warning: unknown user %q: %v", s.socketUser, err)
			return 0, 0, false
		}
		uid, _ = strconv.Atoi(u.Uid)
		gid, _ = strconv.Atoi(u.Gid)
		return uid, gid, uid != 0
	}
	u, err1 := strconv.Atoi(os.Getenv("SUDO_UID"))
	g, err2 := strconv.Atoi(os.Getenv("SUDO_GID"))
	if err1 != nil || err2 != nil || u == 0 {
		return 0, 0, false
	}
	return u, g, true
}

// ── handlers ──────────────────────────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// fail escribe el error con su código.
//
// Si el error YA trae un código propio, ese manda: es información que el manager
// puso a propósito para que quien llama pueda reaccionar —el gateway hace sitio
// cuando ve un 507— y aplastarla con un 500 genérico la perdería justo donde
// hace falta.
func fail(w http.ResponseWriter, code int, err error) {
	failCon(w, code, err, err.Error())
}

// failCon es fail con otro mensaje: el code del cuerpo sigue saliendo de err.
func failCon(w http.ResponseWriter, code int, err error, msg string) {
	var se *api.StatusError
	if errors.As(err, &se) && se.Code != 0 {
		code = se.Code
	}
	if code == http.StatusTooManyRequests && errors.Is(err, errInvitadoOcupado) {
		w.Header().Set("Retry-After", guestBusyRetryAfter)
	}
	writeJSON(w, code, api.Error{Message: msg, Code: codigoDeError(code, err)})
}

// trazaDe devuelve " traceparent=<valor>" si la petición trae un traceparent
// W3C bien formado (lo pone el gateway cuando exporta trazas), para poder casar
// una línea del log con su traza; vacío si no. Solo se acepta la forma
// 00-<32 hex>-<16 hex>-<2 hex>: lo demás no entra al log (inyección de líneas).
func trazaDe(r *http.Request) string {
	v := r.Header.Get("Traceparent")
	if len(v) != 55 || v[2] != '-' || v[35] != '-' || v[52] != '-' {
		return ""
	}
	for i := 0; i < len(v); i++ {
		switch c := v[i]; {
		case i == 2 || i == 35 || i == 52:
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f':
		default:
			return ""
		}
	}
	return " traceparent=" + v
}

// failInterno es fail para errores que pueden llevar datos internos del host:
// rutas bajo s.root (un *os.PathError) u otras cadenas que se pasan en
// internos (la IP del invitado). El admin los ve tal cual; a un inquilino le
// llega publico, y el detalle va al log del daemon.
func (s *Server) failInterno(w http.ResponseWriter, r *http.Request, code int, err error, publico string, internos ...string) {
	if _, filtrar := inquilinoDe(r); !filtrar || !s.llevaDatosInternos(err, internos) {
		fail(w, code, err)
		return
	}
	log.Printf("%s %s: %v%s", r.Method, r.URL.Path, err, trazaDe(r))
	failCon(w, code, err, publico+" (the daemon log has the details)")
}

func (s *Server) llevaDatosInternos(err error, internos []string) bool {
	var pe *os.PathError
	var le *os.LinkError
	if errors.As(err, &pe) || errors.As(err, &le) {
		return true
	}
	msg := err.Error()
	if s.root != "" && strings.Contains(msg, s.root) {
		return true
	}
	for _, x := range internos {
		if x != "" && strings.Contains(msg, x) {
			return true
		}
	}
	return false
}

// failGuest es failInterno para POST /machines/{ref}/guest: addr es la
// dirección interna del invitado. Al inquilino se le deja la causa de red sin
// direcciones ("connect: connection refused", "i/o timeout"), que es lo que
// necesita para saber si el servicio no escucha o no contesta.
func (s *Server) failGuest(w http.ResponseWriter, r *http.Request, code int, err error, addr string, port int, name string) {
	causa := "it failed"
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		causa = op.Err.Error()
	}
	host, _, _ := net.SplitHostPort(addr)
	s.failInterno(w, r, code, err, fmt.Sprintf("calling port %d of %s: %s", port, name, causa), addr, host)
}

// codigoDeError es el code estable del cuerpo de error (api.ErrorCode,
// capacidad "error-codes"): el específico si se reconoce la causa y casa con
// su código HTTP documentado, y si no el genérico del código HTTP. Lo que
// reconoce aquí por el texto (tope, cuota, disco) lo escribe el propio daemon
// con las marcas de pkg/api; el cliente ya no tiene que mirarlo.
func codigoDeError(status int, err error) api.ErrorCode {
	switch status {
	case http.StatusConflict:
		switch {
		case errors.Is(err, machine.ErrNameTaken):
			return api.CodeNameTaken
		case errors.Is(err, machine.ErrDoradoObsoleto):
			return api.CodeStaleGolden
		case api.IsMachineLimit(err):
			return api.CodeMachineLimit
		}
	case api.StatusTenantQuota:
		if errors.Is(err, errInvitadoOcupado) {
			return api.CodeGuestBusy
		}
		if api.IsTenantQuota(err) {
			return api.CodeTenantQuota
		}
	case api.StatusDiskFull:
		// El daemon solo contesta 503 por disco: el del host (admision.go),
		// el de una copia de volumen o el tope de la caché OCI.
		return api.CodeDiskFull
	}
	return api.CodeForStatus(status)
}

// jsonMaxBody es el tope de los handlers que decodifican JSON directo del
// cuerpo (D-05). El socket ya equivale a root en este host, así que el riesgo
// es bajo, pero varios handlers no tenían NINGÚN tope mientras otros (MMDS,
// resize, ficheros) sí lo llevan: la inconsistencia es la que se corrige.
const jsonMaxBody = 1 << 20 // 1 MiB

// decodeJSON decodifica el cuerpo de r como JSON en v, acotado a jsonMaxBody.
// Pasarse el tope no trunca en silencio: http.MaxBytesReader hace que el
// Decode falle con un *http.MaxBytesError, que jsonBodyStatus traduce a 413.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	return decodeJSONCon(w, r, v, jsonMaxBody)
}

// decodeJSONCon es decodeJSON con un tope propio.
func decodeJSONCon(w http.ResponseWriter, r *http.Request, v any, max int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, max)
	return json.NewDecoder(r.Body).Decode(v)
}

// decodeJSONEstricto es decodeJSONCon que rechaza los campos que este daemon
// no conoce. Es para POST /graphs: un grafo es una descripción entera de lo
// que se quiere, y un campo nuevo del cliente (health llegó en v0.19) que un
// daemon viejo ignorara se perdería en silencio —el grafo nacería distinto de
// lo pedido y nadie lo diría—. Mejor un 400 que diga qué actualizar.
func decodeJSONEstricto(w http.ResponseWriter, r *http.Request, v any, max int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, max)
	return decodificarEstricto(r.Body, v)
}

// decodificarEstricto decodifica rd en v sin admitir campos desconocidos, y
// explica el error de uno desconocido. Lo usa también la revisión de authz,
// que decodifica el cuerpo antes que el handler y lo recodificaría sin él.
func decodificarEstricto(rd io.Reader, v any) error {
	dec := json.NewDecoder(rd)
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err != nil && strings.HasPrefix(err.Error(), "json: unknown field ") {
		return fmt.Errorf("%s: this daemon (%s) does not know that field and would drop it; "+
			"update kling on the daemon's host, or leave the field out", strings.TrimPrefix(err.Error(), "json: "), Version)
	}
	return err
}

// jsonBodyStatus traduce un error de decodeJSON (o de api.LeerCuerpo) a su
// código HTTP: 413 si fue el tope de tamaño el que lo cortó, 400 para cualquier otro (JSON inválido,
// campo con el tipo que no toca, etc).
func jsonBodyStatus(err error) int {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) || errors.Is(err, api.ErrBodyTooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	_, kvmErr := os.Stat("/dev/kvm")
	info := api.Info{
		Version:       Version,
		API:           api.APIVersion,
		Root:          s.root,
		KVM:           kvmErr == nil,
		Machines:      s.contarMaquinas(r),
		Capabilities:  Capabilities,
		Backend:       s.mgr.Backend(),
		BackendReason: s.mgr.BackendMotivo(),
		Arch:          runtime.GOARCH,
		ShareRoots:    s.mgr.ShareRoots(),
		CoW:           s.mgr.CoWInfo(),
		Authz:         s.infoAuthz(r),
		Clone:         s.mgr.CloneInfo(),
	}
	if cifrado, conocido := machine.CifradoEnReposo(s.root); conocido {
		info.EncryptedAtRest = &cifrado
	}
	// Los ajustes del host no son de ningún inquilino, ni sus fondos.
	_, filtra := inquilinoDe(r)
	s.infoKernel(&info, !filtra)
	if !filtra {
		info.Tuning = s.ajustes()
		info.PoolProblems = s.mgr.ProblemasFondos()
		info.Stuck = s.mgr.Atascadas()
		info.ImageSnapshots = s.mgr.InfoSnapshotsImagen()
		// El mismo statfs que la admisión (Bavail): lo que puede crecer.
		var st syscall.Statfs_t
		if syscall.Statfs(s.root, &st) == nil {
			info.DiskFreeBytes = int64(st.Bavail) * int64(st.Bsize)
		}
	}
	if s.fcVersion != "" {
		info.Firecrack = s.fcVersion
	}
	// Quien no tiene rol solo recibe lo que `kling doctor` necesita para
	// explicarle por qué se le niega todo (versión, capacidades, su authz):
	// nada de rutas ni del almacén del host.
	if rol, ok := rolDe(r); ok && !rol.Valido() {
		info = api.Info{Version: Version, API: api.APIVersion, Capabilities: Capabilities, Backend: info.Backend, Authz: info.Authz}
	}
	writeJSON(w, http.StatusOK, info)
}

// ajustes son los del manager más los que viven en el daemon: de dónde salen
// los constructores y con qué usuario corren los que lo admiten.
func (s *Server) ajustes() map[string]string {
	a := s.mgr.Ajustes()
	a["KLING_BUILDERS_DIR"] = ajusteBuildersDir()
	a["builder_user"] = "daemon"
	if s.constructor != nil {
		a["builder_user"] = s.constructor.Nombre
	}
	s.ajustesCache(a)
	return a
}

// ajusteBuildersDir es lo que se dice de KLING_BUILDERS_DIR. Sin la variable,
// los constructores sin root son el propio binario del daemon
// (resolverConstructor), y decir solo el directorio por defecto hacía creer
// que se usaban los instalados ahí.
func ajusteBuildersDir() string {
	if d := os.Getenv("KLING_BUILDERS_DIR"); d != "" {
		return d
	}
	return "unset (oci, debian, android: the daemon's own binary; others: " + buildersDirPorDefecto + ")"
}

// contarMaquinas es cuántas máquinas ve quien pregunta.
func (s *Server) contarMaquinas(r *http.Request) int {
	if _, filtra := inquilinoDe(r); filtra {
		return len(filtrarMaquinas(r, s.mgr.List()))
	}
	return s.mgr.Count()
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, filtrarMaquinas(r, s.mgr.List()))
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	mc, ok := s.mgr.Get(r.PathValue("ref"))
	if !ok {
		fail(w, http.StatusNotFound, errors.New("that machine doesn't exist"))
		return
	}
	writeJSON(w, http.StatusOK, mc)
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var req api.RunRequest
	if err := decodeJSON(w, r, &req); err != nil {
		fail(w, jsonBodyStatus(err), err)
		return
	}
	decodeMS := time.Since(start).Milliseconds()
	// kling.graph y kling.graph.* las pone solo el daemon (grafos).
	if err := api.ValidateNoGraphLabels(req.Labels); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if err := validarTopesRun(req.Labels, req.AllowDomains); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	mc, err := s.mgr.Run(r.Context(), req)
	if err != nil {
		fail(w, runStatus(err), err)
		return
	}
	// Un log barato por creación (A4): el daemon solo puede medir, sin abrir
	// el manager, cuánto costó decodificar el cuerpo y cuánto la llamada a
	// Run() entera. BootMS, si lo hay, es el desglose de esa llamada para el
	// arranque en frío (runFrom, al restaurar un snapshot, no lo rellena).
	total := time.Since(start).Milliseconds()
	if mc.BootMS > 0 {
		log.Printf("created %s in %d ms (decode %d ms, boot %d ms)", mc.Name, total, decodeMS, mc.BootMS)
	} else {
		log.Printf("created %s in %d ms (decode %d ms)", mc.Name, total, decodeMS)
	}
	writeJSON(w, http.StatusCreated, mc)
}

// runStatus traduce los errores de arrancar una máquina a códigos HTTP: 4xx
// lo que está mal en la petición (M13: un -image que no existe, un on_ttl
// inválido, disk_mib fuera de rango, mem_max por debajo de mem salían como
// 500), 500 lo que falla en el host.
func runStatus(err error) int {
	if c, ok := statusPeticion(err); ok {
		return c
	}
	switch {
	case errors.Is(err, machine.ErrExecNotInSnapshot):
		return http.StatusConflict
	case errors.Is(err, machine.ErrNameTaken):
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

// statusPeticion es el código de los errores con centinela comunes a crear
// una máquina y a operar sobre una que existe.
func statusPeticion(err error) (int, bool) {
	switch {
	case errors.Is(err, machine.ErrRunRequest), errors.Is(err, machine.ErrInvalidName),
		errors.Is(err, machine.ErrShareRequest), errors.Is(err, machine.ErrEnvRequest), errors.Is(err, machine.ErrCmdRequest):
		return http.StatusBadRequest, true
	case errors.Is(err, machine.ErrNoImage), errors.Is(err, machine.ErrNoSnapshot):
		return http.StatusNotFound, true
	case errors.Is(err, machine.ErrDoradoObsoleto):
		return http.StatusConflict, true
	}
	return 0, false
}

// cicloStatus traduce los errores de las operaciones sobre una máquina que ya
// existe (freeze, pause, thaw, stop, rm...): 404 si no existe, 409 si su
// estado no admite la operación, 400 si la petición trae algo mal (centinelas,
// ver statusPeticion). Lo demás es del host y sale como 500 (M13: un EIO o un
// kernel que falta se contestaban 400, como si los hubiera pedido mal el
// cliente). Un api.StatusError del manager (507, 503...) manda sobre todo esto
// (ver fail).
func cicloStatus(err error) int {
	if c, ok := statusPeticion(err); ok {
		return c
	}
	switch {
	case errors.Is(err, machine.ErrNoMachine):
		return http.StatusNotFound
	case errors.Is(err, machine.ErrWrongState):
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

func (s *Server) handleFreeze(w http.ResponseWriter, r *http.Request) {
	mc, err := s.mgr.Freeze(r.Context(), r.PathValue("ref"))
	if err != nil {
		fail(w, cicloStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, mc)
}

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	mc, err := s.mgr.Pause(r.Context(), r.PathValue("ref"))
	if err != nil {
		fail(w, cicloStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, mc)
}

func (s *Server) handleThaw(w http.ResponseWriter, r *http.Request) {
	mc, err := s.mgr.Thaw(r.Context(), r.PathValue("ref"))
	if err != nil {
		fail(w, cicloStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, mc)
}

func (s *Server) handleResize(w http.ResponseWriter, r *http.Request) {
	var req api.ResizeRequest
	if err := decodeJSONCon(w, r, &req, 4<<10); err != nil {
		fail(w, jsonBodyStatus(err), err)
		return
	}
	mc, err := s.mgr.Resize(r.Context(), r.PathValue("ref"), req.MemMiB)
	if err != nil {
		// 400 lo de la petición (sin mem_max_mib, fuera de rango), 404 y 409
		// como el ciclo de vida, 500 lo del host (el globo que no se mueve).
		code := cicloStatus(err)
		if errors.Is(err, machine.ErrNotRunning) {
			code = http.StatusConflict
		}
		fail(w, code, err)
		return
	}
	writeJSON(w, http.StatusOK, mc)
}

func (s *Server) handleSqueeze(w http.ResponseWriter, r *http.Request) {
	force := r.URL.Query().Get("force") == "1" || r.URL.Query().Get("force") == "true"
	res, err := s.mgr.SqueezeWith(r.Context(), r.PathValue("ref"), force)
	if err != nil {
		code := cicloStatus(err)
		if errors.Is(err, machine.ErrSqueezeShared) {
			code = http.StatusConflict
		}
		fail(w, code, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleMMDS inyecta el store MMDS (un secreto de sesión) en una microVM viva. El
// cuerpo es el documento JSON del store tal cual; se pasa opaco al manager, que lo
// entrega a Firecracker. No se interpreta aquí: el esquema lo entiende el bridge.
func (s *Server) handleMMDS(w http.ResponseWriter, r *http.Request) {
	var data json.RawMessage
	if err := decodeJSONCon(w, r, &data, api.MaxMMDSBytes); err != nil {
		fail(w, jsonBodyStatus(err), err)
		return
	}
	mc, err := s.mgr.PutMMDS(r.Context(), r.PathValue("ref"), data)
	if err != nil {
		fail(w, cicloStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, mc)
}

func (s *Server) handleCredentials(w http.ResponseWriter, r *http.Request) {
	var req api.CredentialsRequest
	if err := decodeJSONCon(w, r, &req, 256<<10); err != nil {
		fail(w, jsonBodyStatus(err), err)
		return
	}
	mc, err := s.mgr.SetCredentials(r.Context(), r.PathValue("ref"), req.Credentials)
	if err != nil {
		fail(w, cicloStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, mc)
}

// handleRemoveCredential quita una credencial de una máquina por su variable.
// ?upstream_machine=<id> exige que vaya a esa máquina (kling db detach).
func (s *Server) handleRemoveCredential(w http.ResponseWriter, r *http.Request) {
	mc, err := s.mgr.RemoveCredential(r.Context(), r.PathValue("ref"), r.PathValue("env"), r.URL.Query().Get("upstream_machine"))
	if err != nil {
		code := cicloStatus(err)
		if errors.Is(err, machine.ErrNoCredential) {
			code = http.StatusNotFound
		}
		fail(w, code, err)
		return
	}
	writeJSON(w, http.StatusOK, mc)
}

func (s *Server) handleSnapshotCredentials(w http.ResponseWriter, r *http.Request) {
	var req api.CredentialsRequest
	if err := decodeJSONCon(w, r, &req, 256<<10); err != nil {
		fail(w, jsonBodyStatus(err), err)
		return
	}
	snap, err := s.mgr.SetSnapshotCredentials(r.PathValue("name"), req.Credentials, req.Clear)
	if err != nil {
		fail(w, snapshotStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

// handleGetPool devuelve el estado del fondo precalentado de una plantilla.
func (s *Server) handleGetPool(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if _, err := s.mgr.Snapshot(name); err != nil {
		fail(w, snapshotStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, s.mgr.InfoFondo(name))
}

// handleSetPool fija el tamaño del fondo precalentado de una plantilla.
func (s *Server) handleSetPool(w http.ResponseWriter, r *http.Request) {
	var req api.PoolRequest
	if err := decodeJSON(w, r, &req); err != nil {
		fail(w, jsonBodyStatus(err), err)
		return
	}
	info, err := s.mgr.SetFondo(r.PathValue("name"), req.Size)
	if err != nil {
		fail(w, snapshotStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	mc, err := s.mgr.Stop(r.PathValue("ref"))
	if err != nil {
		fail(w, cicloStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, mc)
}

// handleStart arranca otra vez una máquina parada. El cuerpo (StartRequest)
// es opcional: sin entorno no hace falta mandarlo.
func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	var req api.StartRequest
	if err := decodeJSON(w, r, &req); err != nil && !errors.Is(err, io.EOF) {
		fail(w, jsonBodyStatus(err), err)
		return
	}
	mc, err := s.mgr.Start(r.Context(), r.PathValue("ref"), req.Env)
	if err != nil {
		fail(w, cicloStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, mc)
}

func (s *Server) handleRemove(w http.ResponseWriter, r *http.Request) {
	if err := s.mgr.Remove(r.PathValue("ref")); err != nil {
		fail(w, cicloStatus(err), err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	tail := 200
	// Un tail que no se puede parsear no debe caer callado al defecto: eso
	// esconde un error de quien llama (una `-tail` mal pasada) detrás de una
	// respuesta 200 que no es la que se pidió.
	if v := r.URL.Query().Get("tail"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			fail(w, http.StatusBadRequest, fmt.Errorf("invalid tail %q: must be a non-negative integer", v))
			return
		}
		tail = n
	}
	// offset (con rotation) sigue desde un cursor anterior: los bytes nuevos tal
	// cual, sin releer la cola entera (kling logs -f). Las cabeceras dan el
	// cursor siguiente también sin offset, para empezar desde un tail.
	var out string
	var cur machine.LogCursor
	var err error
	if v := r.URL.Query().Get("offset"); v != "" {
		n, perr := strconv.ParseInt(v, 10, 64)
		if perr != nil || n < 0 {
			fail(w, http.StatusBadRequest, fmt.Errorf("invalid offset %q: must be a non-negative integer", v))
			return
		}
		var b []byte
		b, cur, err = s.mgr.LogsDesde(r.PathValue("ref"), machine.LogCursor{Offset: n, Rotacion: r.URL.Query().Get("rotation")})
		out = string(b)
	} else {
		out, cur, err = s.mgr.LogsCola(r.PathValue("ref"), tail)
	}
	if err != nil {
		// 404 si no hay máquina o aún no tiene consola; leerla mal es del host.
		code := http.StatusInternalServerError
		if errors.Is(err, machine.ErrNoMachine) || errors.Is(err, os.ErrNotExist) {
			code = http.StatusNotFound
		}
		s.failInterno(w, r, code, err, "reading the console log of "+r.PathValue("ref"))
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set(api.LogOffsetHeader, strconv.FormatInt(cur.Offset, 10))
	w.Header().Set(api.LogRotationHeader, cur.Rotacion)
	_, _ = w.Write([]byte(out))
}

// handleCredAudit sirve el registro de auditoría del proxy de credenciales de
// una máquina como NDJSON (una api.CredAuditRecord por línea). Funciona con la
// máquina corriendo, congelada o parada: es un fichero de su directorio.
func (s *Server) handleCredAudit(w http.ResponseWriter, r *http.Request) {
	q, err := parseCredAuditQuery(r.URL.Query(), time.Now())
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	recs, err := s.mgr.CredAudit(r.PathValue("ref"), q)
	if err != nil {
		s.failInterno(w, r, http.StatusInternalServerError, err, "reading the credential audit log of "+r.PathValue("ref"))
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	enc := json.NewEncoder(w)
	for _, rec := range recs {
		_ = enc.Encode(rec)
	}
}

// parseCredAuditQuery lee tail (defecto 200, 0 = todo), denied (booleano) y
// since (RFC 3339 o una duración hacia atrás desde now, "10m"). Como en
// handleLogs, un valor que no se entiende es un 400, no el defecto callado.
func parseCredAuditQuery(v url.Values, now time.Time) (api.CredAuditQuery, error) {
	q := api.CredAuditQuery{Tail: 200}
	if t := v.Get("tail"); t != "" {
		n, err := strconv.Atoi(t)
		if err != nil || n < 0 {
			return q, fmt.Errorf("invalid tail %q: must be a non-negative integer", t)
		}
		q.Tail = n
	}
	if d := v.Get("denied"); d != "" {
		b, err := strconv.ParseBool(d)
		if err != nil {
			return q, fmt.Errorf("invalid denied %q: must be 1, 0, true or false", d)
		}
		q.Denied = b
	}
	if since := v.Get("since"); since != "" {
		if ts, err := time.Parse(time.RFC3339, since); err == nil {
			q.Since = ts
		} else if d, err := time.ParseDuration(since); err == nil && d > 0 {
			q.Since = now.Add(-d)
		} else {
			return q, fmt.Errorf("invalid since %q: must be an RFC 3339 time or a positive duration like 10m", since)
		}
	}
	return q, nil
}

func (s *Server) handleLabels(w http.ResponseWriter, r *http.Request) {
	var labels map[string]string
	if err := decodeJSON(w, r, &labels); err != nil {
		fail(w, jsonBodyStatus(err), err)
		return
	}
	if err := api.ValidateLabels(labels); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if err := s.mgr.SetLabels(r.PathValue("ref"), labels); err != nil {
		// 404 si no existe, 400 unas etiquetas que no valen (las de grafo).
		fail(w, cicloStatus(err), err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCommit(w http.ResponseWriter, r *http.Request) {
	var req api.CommitRequest
	if err := decodeJSON(w, r, &req); err != nil {
		fail(w, jsonBodyStatus(err), err)
		return
	}
	if req.ReadyTimeoutSeconds < 0 || req.ReadyTimeoutSeconds > api.ReadyMaxWaitSeconds {
		fail(w, http.StatusBadRequest, fmt.Errorf("ready_timeout_seconds must be between 0 and %d", api.ReadyMaxWaitSeconds))
		return
	}
	snap, err := s.mgr.CommitWith(r.Context(), r.PathValue("ref"), req.Name, machine.CommitOptions{
		Replace: req.Replace, SkipReady: req.SkipReady,
		ReadyWait: time.Duration(req.ReadyTimeoutSeconds) * time.Second,
	})
	if err != nil {
		// 400 si la petición no vale, 404 si no existe, 409 si la máquina no se
		// puede volcar ahora, 500 si falla el host.
		code := http.StatusInternalServerError
		switch {
		case errors.Is(err, machine.ErrInvalidName) || errors.Is(err, machine.ErrRunRequest):
			code = http.StatusBadRequest
		case errors.Is(err, machine.ErrNoMachine):
			code = http.StatusNotFound
		case errors.Is(err, machine.ErrSharesCommit) || errors.Is(err, machine.ErrNotReady) || errors.Is(err, machine.ErrCommitConflict):
			code = http.StatusConflict
		}
		fail(w, code, err)
		return
	}
	writeJSON(w, http.StatusCreated, snap)
}

func (s *Server) handleSnapshots(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.filtrarSnapshots(r, s.mgr.Snapshots()))
}

// removeImageStatus: 400 si el nombre no vale, 404 si no existe, 409 si algo
// depende de ella y 500 si falló el propio borrado en disco.
func removeImageStatus(err error) int {
	switch {
	case errors.Is(err, machine.ErrInvalidName):
		return http.StatusBadRequest
	case errors.Is(err, machine.ErrNoImage):
		return http.StatusNotFound
	case errors.Is(err, machine.ErrImageInUse):
		return http.StatusConflict
	}
	return http.StatusInternalServerError
}

func (s *Server) handleRemoveImage(w http.ResponseWriter, r *http.Request) {
	if err := s.mgr.RemoveImage(r.PathValue("name")); err != nil {
		fail(w, removeImageStatus(err), err)
		return
	}
	// De paso, los temporales de sidecar que dejó un daemon muerto a medias.
	barrerSidecarsHuerfanos(filepath.Join(s.root, "images"))
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRemoveSnapshot(w http.ResponseWriter, r *http.Request) {
	if err := s.mgr.RemoveSnapshot(r.PathValue("name")); err != nil {
		fail(w, snapshotStatus(err), err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleEvents emite NDJSON: un evento por línea, vaciando el buffer en cada uno
// para que el CLI los vea llegar en tiempo real.
//
// Cada suscripción es una conexión y un canal abiertos: hay un tope en total
// (maxSuscriptoresEventos) y otro por inquilino (maxEventosInquilino), y
// cada escritura tiene plazo (eventosEscritura), para que quien abre muchas o
// deja de leer no agote los descriptores del daemon.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, http.StatusInternalServerError, errors.New("streaming not supported"))
		return
	}
	t, filtra := inquilinoDe(r)
	var filtro events.Filtro
	switch {
	case filtra:
		soltar, ok := s.tomarEventos(t, maxEventosInquilino)
		if !ok {
			fail(w, http.StatusTooManyRequests, fmt.Errorf("too many event streams open for this tenant (limit %d)", maxEventosInquilino))
			return
		}
		defer soltar()
		// Solo lo de sus máquinas entra en su búfer (ver SubscribeFiltrado).
		// eventoVisible sigue mirando cada uno al escribirlo.
		s.dueñoEventosUna.Do(func() { s.bus.SetDueño(s.dueñoDeEvento) })
		filtro = func(ev api.Event, dueño string) bool { return ev.ID != "" && t != "" && dueño == t }
	case s.authz != nil:
		// Con política, los que no son inquilinos (admin) no pueden quedarse
		// con todos los flujos: los últimos eventosParaInquilinos son de ellos.
		soltar, ok := s.tomarEventos(claveEventosAdmin, maxSuscriptoresEventos-eventosParaInquilinos)
		if !ok {
			fail(w, http.StatusTooManyRequests, fmt.Errorf("too many event streams open by admins (limit %d)", maxSuscriptoresEventos-eventosParaInquilinos))
			return
		}
		defer soltar()
	}
	ch, unsub, ok := s.bus.SubscribeFiltrado(maxSuscriptoresEventos, filtro)
	if !ok {
		fail(w, http.StatusTooManyRequests, fmt.Errorf("too many event streams open (limit %d)", maxSuscriptoresEventos))
		return
	}
	defer unsub()

	rc := http.NewResponseController(w)
	plazo := func() { _ = rc.SetWriteDeadline(time.Now().Add(eventosEscritura)) }
	w.Header().Set("Content-Type", "application/x-ndjson")
	plazo()
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	enc := json.NewEncoder(w)
	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if ev.Type == api.EvDropped {
				// El aviso de descartes no es de ninguna máquina. A un
				// inquilino se le dice que perdió eventos, pero no cuántos: el
				// recuento incluye los de las máquinas de los demás.
				if _, filtra := inquilinoDe(r); filtra {
					ev.Dropped, ev.Message = 0, "events dropped: this subscriber did not read them in time"
				}
			} else if !s.eventoVisible(r, ev) {
				continue
			}
			plazo()
			if enc.Encode(ev) != nil || rc.Flush() != nil {
				return
			}
		case <-ping.C:
			// Línea vacía como latido: detecta clientes muertos al otro lado del SSH.
			plazo()
			if _, err := w.Write([]byte("\n")); err != nil || rc.Flush() != nil {
				return
			}
		}
	}
}

// Topes de GET /events (handleEvents). eventosEscritura es variable para los
// tests.
const (
	maxSuscriptoresEventos = 256
	maxEventosInquilino    = 16
	// eventosParaInquilinos son los flujos que, con política, los admin no
	// pueden ocupar.
	eventosParaInquilinos = 64
)

// claveEventosAdmin es la cuenta de los flujos de admin en eventosDe: no
// puede ser un inquilino (los nombres de inquilino no llevan NUL).
const claveEventosAdmin = "\x00admin"

var eventosEscritura = time.Minute

// tomarEventos aparta uno de los max flujos de eventos de clave (un
// inquilino, o claveEventosAdmin); false si ya los tiene todos.
func (s *Server) tomarEventos(t string, max int) (func(), bool) {
	s.eventosMu.Lock()
	defer s.eventosMu.Unlock()
	if s.eventosDe == nil {
		s.eventosDe = map[string]int{}
	}
	if s.eventosDe[t] >= max {
		return nil, false
	}
	s.eventosDe[t]++
	return func() {
		s.eventosMu.Lock()
		defer s.eventosMu.Unlock()
		if s.eventosDe[t]--; s.eventosDe[t] <= 0 {
			delete(s.eventosDe, t)
		}
	}, true
}

// handleGuest habla con el servidor que corre dentro de una microVM y devuelve
// su respuesta tal cual.
//
// Existe porque las IP de los invitados solo son alcanzables desde el host: un
// CLI conectado por SSH no tiene ruta hasta ellas, y sondearlas directamente se
// queda colgado hasta agotar el plazo. El daemon sí está en la red buena.
func (s *Server) handleGuest(w http.ResponseWriter, r *http.Request) {
	// Los cuerpos de ida y vuelta cuentan contra el presupuesto de /guest
	// según se leen (vuelo.go): la petición, antes de llegar al invitado, así
	// que lo que no cabe no ha llegado a ejecutarse.
	clave, _ := inquilinoDe(r)
	res := s.reservaGuest(clave)
	defer res.soltar()
	cuerpo, err := res.lectorCerrable(r.Body, min(r.ContentLength, guestRequestMaxBody+1))
	if err != nil {
		failSinSitio(w, err)
		return
	}
	r.Body = cuerpo
	var req api.GuestRequest
	if err := decodeJSONCon(w, r, &req, guestRequestMaxBody); err != nil {
		if errors.Is(err, errGuestSinSitio) {
			failSinSitio(w, err)
			return
		}
		fail(w, jsonBodyStatus(err), err)
		return
	}
	res.peticionLeida()
	mc, ok := s.mgr.Get(r.PathValue("ref"))
	if !ok {
		fail(w, http.StatusNotFound, errors.New("that machine doesn't exist"))
		return
	}
	if mc.State != api.StateRunning || !mc.Reachable() {
		fail(w, http.StatusConflict, fmt.Errorf("the machine is %s, not accepting calls", mc.State))
		return
	}

	port := req.Port
	if port == 0 {
		port = api.GuestPort
	}
	// Solo el puerto del agente, salvo que la máquina declare otros. Antes el
	// proxy llegaba a cualquier puerto del invitado, y con él cualquiera con
	// acceso al socket alcanzaba servicios internos de la microVM que nadie
	// había decidido exponer. Los puertos extra se declaran con la etiqueta
	// kling.ports (lista separada por comas), que un snapshot hereda.
	if !puertoPermitido(mc, port) {
		fail(w, http.StatusForbidden, fmt.Errorf("port %d is not exposed by %s: only %d, or those listed in its %s label",
			port, mc.Name, api.GuestPort, api.LabelPorts))
		return
	}
	addr := mc.Addr(port)
	esperar := func(ctx context.Context, timeout time.Duration) error {
		return s.esperarPuerto(ctx, mc, port, timeout)
	}
	out, code, err := proxyGuestCon(r.Context(), addr, req, esperar, res)
	if err != nil {
		s.failGuest(w, r, code, err, addr, port, mc.Name)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// proxyGuest manda req al servidor que escucha en addr dentro del invitado y
// devuelve su respuesta. Si falla, code es el estado HTTP con el que contestar.
// Está separado del handler para poder probarlo sin una microVM.
//
// esperar es cómo se espera a que el puerto abra (wait_ms, probe_only): la
// dirección no basta en macOS, donde el reenvío acepta siempre (esperarPuerto).
func proxyGuest(ctx context.Context, addr string, req api.GuestRequest,
	esperar func(context.Context, time.Duration) error) (api.GuestResponse, int, error) {
	return proxyGuestCon(ctx, addr, req, esperar, nil)
}

// proxyGuestCon es proxyGuest contando la respuesta en res (nil = sin contar).
// Si no cabe, la llamada YA llegó al invitado: el error lo dice, para que
// nadie la repita creyendo que no se hizo.
func proxyGuestCon(ctx context.Context, addr string, req api.GuestRequest,
	esperar func(context.Context, time.Duration) error, res *reservaGuest) (api.GuestResponse, int, error) {
	// El daemon no añade nada de ningún protocolo: ruta, cabeceras de ida y
	// cuáles devolver las decide quien llama.
	path := req.Path
	respHeaders := req.ResponseHeaders
	if len(respHeaders) == 0 {
		respHeaders = []string{"Content-Type"}
	}
	if path == "" && !req.ProbeOnly {
		return api.GuestResponse{}, http.StatusBadRequest, fmt.Errorf("missing path")
	}
	if path != "" && !strings.HasPrefix(path, "/") {
		return api.GuestResponse{}, http.StatusBadRequest, fmt.Errorf("path must start with '/': %q", path)
	}
	maxBody := req.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = api.GuestMaxBody
	}
	if maxBody > api.GuestMaxBodyCap {
		return api.GuestResponse{}, http.StatusBadRequest,
			fmt.Errorf("max_body_bytes %d is over the %d cap", maxBody, api.GuestMaxBodyCap)
	}
	method := req.Method
	if method == "" {
		method = http.MethodPost
	}

	// Un servidor recién arrancado tarda en escuchar. Esperar aquí, y no en el
	// cliente, mantiene el sondeo en la red que puede verlo.
	if req.WaitMS > 0 {
		if err := esperar(ctx, time.Duration(req.WaitMS)*time.Millisecond); err != nil {
			return api.GuestResponse{}, http.StatusGatewayTimeout, err
		}
	}
	if req.ProbeOnly {
		return api.GuestResponse{Status: http.StatusOK}, 0, nil
	}

	greq, err := http.NewRequestWithContext(ctx, method, "http://"+addr+path, strings.NewReader(req.Body))
	if err != nil {
		return api.GuestResponse{}, http.StatusBadRequest, err
	}
	greq.Header.Set("Content-Type", "application/json")
	for k, v := range req.Headers {
		greq.Header.Set(k, v)
	}

	resp, err := guestClient.Do(greq)
	if err != nil {
		return api.GuestResponse{}, http.StatusBadGateway, err
	}
	defer resp.Body.Close()

	// El límite evita que un invitado que se desmadre agote la memoria del
	// daemon. Se falla en vez de truncar: una respuesta a medias parece buena.
	// wrapGuestBodyCon (D-01) acota, además, el PROGRESO: un cuerpo que gotea
	// un byte cada minuto no debe poder tener esto leyendo para siempre. Con
	// guestProxyIdleTimeout y no guestProgressTimeout: ver su comentario.
	cuerpo, err := res.lector(wrapGuestBodyCon(resp.Body, guestProxyIdleTimeout), min(resp.ContentLength, maxBody+1))
	var body []byte
	if err == nil {
		body, err = api.LeerCuerpo(cuerpo, maxBody)
	}
	if errors.Is(err, errGuestSinSitio) {
		return api.GuestResponse{}, http.StatusBadGateway,
			fmt.Errorf("the guest answered (status %d), but its response does not fit: %w", resp.StatusCode, err)
	}
	if err != nil {
		return api.GuestResponse{}, http.StatusBadGateway, err
	}
	out := api.GuestResponse{Status: resp.StatusCode, Body: string(body), Headers: map[string]string{}}
	for _, h := range respHeaders {
		if v := resp.Header.Get(h); v != "" {
			out.Headers[h] = v
		}
	}
	return out, 0, nil
}

// waitPort espera a que algo escuche en addr, o se rinde al agotar el plazo.
// esperarPuerto espera a que algo escuche en ese puerto del invitado de mc.
//
// En Linux es waitPort sobre su IP. En macOS se pregunta a kling-vz
// (/kling/probe): el reenvío de loopback lo abre el ayudante y acepta la
// conexión escuche el invitado o no, así que waitPort daba por abierto al
// instante un servidor que aún no escuchaba, o que no existía —probe_only
// contestaba 200 y wait_ms no esperaba nada—.
func (s *Server) esperarPuerto(ctx context.Context, mc *api.Machine, port int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	// Entre preguntas, de 10 ms a 50 ms: con 200 ms fijos cada exec tras un
	// arranque en frío llegaba hasta 200 ms tarde al agente que ya escuchaba.
	paso := 10 * time.Millisecond
	// Congelada mientras se espera (idle_freeze, otro freeze): su reenvío ya
	// no lleva a nadie y esperar al plazo solo retrasa el error.
	sigue := func() bool { return s.sigueCorriendo(mc.ID) }
	for {
		if !sigue() {
			return errDejoDeCorrer
		}
		open, ok := s.mgr.ProbeGuestPort(ctx, mc.ID, port)
		if !ok {
			return waitPortMientras(ctx, mc.Addr(port), time.Until(deadline), sigue)
		}
		if open {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("nobody is listening on port %d inside %s", port, mc.Name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(paso):
		}
		paso = min(2*paso, 50*time.Millisecond)
	}
}

func waitPort(ctx context.Context, addr string, timeout time.Duration) error {
	return waitPortMientras(ctx, addr, timeout, nil)
}

// waitPortMientras es waitPort que, además, se rinde con errDejoDeCorrer en
// cuanto sigue (si no es nil) dice que no.
func waitPortMientras(ctx context.Context, addr string, timeout time.Duration, sigue func() bool) error {
	deadline := time.Now().Add(timeout)
	var last error
	// Backoff corto (A4): 200 ms fijos entre sondeos son 200 ms de más en el
	// caso común, un agente que ya escucha para la segunda o tercera vuelta.
	// Arranca en 5 ms y dobla hasta un tope de 50 ms, para no convertir la
	// espera larga (un host cargado, el invitado aún descongelándose) en un
	// busy-loop.
	wait := 5 * time.Millisecond
	const maxWait = 50 * time.Millisecond
	// Cada intento, con su propio plazo corto que crece. El primero sale
	// cuando el invitado aún no tiene red: su SYN se pierde, y el kernel no lo
	// retransmite hasta el RTO inicial de TCP, 1 s. Con un plazo fijo de 1 s,
	// cada arranque en frío esperaba ese segundo entero aunque el agente ya
	// escuchara a los ~290 ms. Cortando el intento, el siguiente manda un SYN
	// nuevo (y el reintento ARP de 50 ms del tap0, en internal/net, evita la
	// otra espera de 1 s). Crece hasta 1 s para que un host muy cargado, donde
	// el SYN-ACK tarda de verdad, no se quede reintentando para siempre.
	intento := 50 * time.Millisecond
	const maxIntento = time.Second
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if sigue != nil && !sigue() {
			return errDejoDeCorrer
		}
		conn, err := net.DialTimeout("tcp", addr, intento)
		if err == nil {
			conn.Close()
			return nil
		}
		last = err
		if intento *= 2; intento > maxIntento {
			intento = maxIntento
		}
		time.Sleep(wait)
		if wait *= 2; wait > maxWait {
			wait = maxWait
		}
	}
	return fmt.Errorf("nobody opened %s: %w", addr, last)
}

// missingBinaries devuelve los externos que el daemon necesita y no encuentra.
//
// `cp` y `chmod` no estan: son coreutils y su ausencia significa que el sistema esta
// roto de una forma que esta lista no arregla. `fallocate` tampoco, que solo compacta
// el fichero de memoria y degrada sin romper nada.
func missingBinaries() []string {
	var missing []string
	for _, b := range []string{"firecracker", "setpriv", "mkfs.ext4"} {
		if _, err := exec.LookPath(b); err != nil {
			missing = append(missing, b)
		}
	}
	return missing
}

// puertoPermitido dice si el proxy puede llegar a ese puerto de la máquina.
func puertoPermitido(mc *api.Machine, port int) bool {
	if port == api.GuestPort {
		return true
	}
	for _, p := range strings.Split(mc.Labels[api.LabelPorts], ",") {
		if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil && n == port {
			return true
		}
	}
	return false
}
