// Package api define el contrato entre el CLI y el daemon.
package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// State es el ciclo de vida de una microVM.
//
// StateWarm es lo que distingue a kindling de un runtime de contenedores: la
// máquina está congelada en un snapshot y despierta en decenas de milisegundos.
// No consume CPU ni RAM mientras está así, solo disco. Desde 0.14 se llama
// "frozen" —es lo que produce `kling freeze`—; hasta 0.13 era "warm". Hasta
// v0.17 ese nombre se seguía leyendo; ya no (docs/actualizar.md §5, PR 11): un
// state.json que lo lleve se rechaza al arrancar (internal/machine).
type State string

const (
	StateCreated State = "created"
	StateRunning State = "running"
	StateWarm    State = "frozen"
	// StatePaused: el VMM sigue vivo con el invitado en pausa (sin volcar
	// nada a disco). Despertarla es solo reanudar: ~1 ms, pero retiene su RAM.
	// Es el nivel "pausada" del planificador (docs/despertar.md).
	StatePaused  State = "paused"
	StateStopped State = "stopped"
	StateFailed  State = "failed"
)

// Valores de Machine.Transition.
const (
	TransitionFreezing = "freezing"
	TransitionStopping = "stopping"
	TransitionRemoving = "removing"
)

// HoldStoreFull es el Hold de una máquina pausada porque el almacén de copia
// al escribir, donde vive su disco, se quedó sin sitio: el daemon la reanuda
// solo cuando vuelve a haberlo (kling cow grow).
const HoldStoreFull = "copy-on-write store full"

// Machine es una microVM gestionada por el daemon.
type Machine struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Image   string `json:"image"`
	State   State  `json:"state"`
	VCPUs   int    `json:"vcpus"`
	MemMiB  int    `json:"mem_mib"`
	PID     int    `json:"pid,omitempty"`
	LastErr string `json:"last_error,omitempty"`
	// MemMaxMiB es el techo al que se puede subir MemMiB en caliente (resize).
	// 0 = sin elasticidad: MemMiB es fija, como siempre.
	MemMaxMiB int `json:"mem_max_mib,omitempty"`
	// DiskMiB es el tamaño lógico de su disco escribible, si no es el de
	// siempre (ver RunRequest.DiskMiB).
	DiskMiB int `json:"disk_mib,omitempty"`
	// OverlayMaxBytes es lo más que puede ocupar su overlay sin almacén
	// copy-on-write (vigilarOverlays): se apunta al crear su disco (o, en
	// una máquina de antes, la primera vez que el vigilante la ve) y no se
	// vuelve a medir en cada arranque o thaw. 0: aún sin apuntar.
	OverlayMaxBytes int64 `json:"overlay_max_bytes,omitempty"`
	// DiffBase, en una copia de un dorado que corre con seguimiento de
	// páginas sucias, es el mem.file del dorado respecto al que se congelará
	// en diferencial (solo lo que cambió). Vacío: el siguiente freeze vuelca
	// la RAM entera.
	DiffBase string `json:"diff_base,omitempty"`
	SnapSize int64  `json:"snapshot_bytes,omitempty"`

	// DiskBytes es la ocupación REAL en disco de esta máquina: bloques asignados,
	// no tamaño lógico. Con overlays dispersos la diferencia es de dos órdenes de
	// magnitud, así que el tamaño lógico no dice nada útil.
	DiskBytes int64 `json:"disk_bytes,omitempty"`

	CreatedAt time.Time  `json:"created_at"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	FrozenAt  *time.Time `json:"frozen_at,omitempty"`
	// VMMStartedAt es cuándo se lanzó (o se readoptó al despertar) el proceso
	// VMM que corre ahora. A diferencia de StartedAt, reanudar una pausada no
	// lo toca: es el mismo proceso. Con el PID identifica esa vida del VMM.
	VMMStartedAt *time.Time `json:"vmm_started_at,omitempty"`

	// FailedAt es cuándo pasó a failed. Es lo que permite recogerla después de
	// un tiempo de gracia: una failed sin fecha no se puede envejecer, y las
	// fallidas se acumulaban para siempre, una por intento de instanciación roto.
	FailedAt *time.Time `json:"failed_at,omitempty"`

	// StoppedAt es cuándo se paró (o cuándo falló su último `kling start`). Lo
	// mismo que FailedAt para las paradas: la recogida automática las mide
	// con él (ver gcFailed).
	StoppedAt *time.Time `json:"stopped_at,omitempty"`

	// From es el snapshot dorado del que se restauró, si lo hubo.
	From string `json:"from,omitempty"`
	// ImageSnapshot es el snapshot por imagen del que se restauró en vez de
	// arrancar en frío (docs/snapshot-imagen.md). Para todo lo demás es una
	// máquina arrancada en frío de Image: From vacío, su entorno y su comando
	// propios, y su disco la única copia de lo que escriba.
	ImageSnapshot string `json:"image_snapshot,omitempty"`

	// IP por la que el host alcanza esta microVM. Dentro, todas las máquinas
	// usan la misma dirección: la diferenciación vive en el host.
	IP       string `json:"ip,omitempty"`
	NetIndex int    `json:"net_index,omitempty"`
	Egress   string `json:"egress,omitempty"`

	// Forwards traduce un puerto del invitado a la dirección del host por la que
	// se alcanza ("8080" -> "127.0.0.1:61234"). Solo lo rellena el backend de
	// macOS: allí todos los invitados comparten IP y no hay ruta hacia ella, así
	// que cada uno se alcanza por puertos que su ayudante abre en loopback. En
	// Linux va vacío e IP basta. No leerlo a mano: usar Addr.
	Forwards map[string]string `json:"forwards,omitempty"`

	// Published son los puertos que el daemon publica en 127.0.0.1 para esta
	// máquina (api.PortPublish). No se guarda con la máquina: lo pone el
	// daemon al responder a POST /machines con Publish.
	Published []PortPublish `json:"published,omitempty"`

	// AllowDomains son los dominios permitidos con egress "allowlist". Viajan con
	// la máquina para que descongelarla rehaga el mismo filtro (ver thaw).
	AllowDomains []string `json:"allow_domains,omitempty"`

	// HostPorts son los puertos del host que se le abrieron al crearla
	// (RunRequest.HostPorts). Viajan con la máquina, como AllowDomains, para
	// que un thaw o un start rehagan el mismo puente; no pasan a sus
	// snapshots ni a sus forks.
	HostPorts []HostPort `json:"host_ports,omitempty"`

	TTLSeconds int `json:"ttl_seconds,omitempty"`
	CPUPct     int `json:"cpu_pct,omitempty"`
	// CPUPctFixed: CPUPct lo pidió quien la arrancó (-cpu-pct), no salió de
	// la receta ni del daemon. Entonces no hay impulso de arranque: manda
	// también mientras arranca. Viaja con la máquina para que un thaw lo sepa.
	CPUPctFixed bool `json:"cpu_pct_fixed,omitempty"`
	// NetMiBps es el caudal de red que pidió quien la arrancó (0 = el del
	// daemon). Viaja con la máquina para que un arranque en frío lo repita.
	NetMiBps int `json:"net_mibps,omitempty"`
	// CPUBoostPct es el techo con el que corre AHORA mientras termina de
	// arrancar (impulso hasta la sonda de listo; ver
	// internal/machine/arranque_cpu.go); 0 = su techo de siempre. Como
	// Transition, solo existe en las respuestas del daemon.
	CPUBoostPct int `json:"cpu_boost_pct,omitempty"`

	// AllowExec: la máquina acepta exec y ficheros (ver RunRequest.AllowExec).
	AllowExec bool `json:"allow_exec,omitempty"`
	// Nested: virtualización anidada (ver RunRequest.Nested). No se congela.
	Nested bool `json:"nested,omitempty"`
	// OnTTL: "remove" si se destruye al vencer el TTL; vacío = se congela.
	OnTTL string `json:"on_ttl,omitempty"`

	// TTLAt es cuándo empezó a contar TTLSeconds.
	//
	// Es un reloj aparte de StartedAt a propósito: StartedAt se reescribe en cada
	// thaw, así que una máquina que se congela y despierta reiniciaba su TTL en
	// cada ciclo y podía no vencer nunca. Lo renueva `renew`, y solo eso.
	TTLAt *time.Time `json:"ttl_at,omitempty"`

	// Volumes son los volúmenes montados, en el orden en que van los discos.
	Volumes []VolumeAttachment `json:"volumes,omitempty"`

	// Shares son las carpetas del host compartidas con la máquina. La posición
	// de una carpeta viva es su tag (ver docs/compartir.md).
	Shares []ShareAttachment `json:"shares,omitempty"`

	// Labels agrupa máquinas. La clave "service" es convencional: identifica de
	// qué servidor MCP es instancia esta microVM, y es por donde agrupan tanto
	// `topo` como el HTML exportado.
	Labels map[string]string `json:"labels,omitempty"`

	// HasSecrets marca que se inyectó un secreto de sesión por MMDS en esta
	// microVM viva. Importa para la CONGELACIÓN: un secreto inyectado vive en la
	// RAM del invitado, y congelar vuelca esa RAM a mem.file —que, si la máquina
	// es o llega a ser un snapshot dorado, se COMPARTE con todas las copias—. Por
	// eso Freeze se niega a congelar una máquina marcada así (ver Freeze).
	HasSecrets bool `json:"has_secrets,omitempty"`

	// EnvKeys son los nombres de las variables del entorno de la máquina
	// (RunRequest.Env); los valores no se guardan en ninguna parte del host.
	// Una copia de un dorado hereda los del dorado: lleva su memoria.
	EnvKeys []string `json:"env_keys,omitempty"`

	// ShareWait es cuántas carpetas vivas espera su agente antes de lanzar el
	// servicio (RunRequest.ShareWait; kling.shares en la línea del kernel).
	ShareWait int `json:"share_wait,omitempty"`

	// Entrypoint y Cmd son los de la máquina (RunRequest.Entrypoint/Cmd), si
	// se dieron: el daemon los guarda para volver a dárselos en un Start.
	Entrypoint []string `json:"entrypoint,omitempty"`
	Cmd        []string `json:"cmd,omitempty"`

	// VolumeWait: arrancó con sus volúmenes sin montar, esperando al host
	// (RunRequest.VolumeWait). Mientras siga así, un commit no los suelta ni
	// se los devuelve (devolvérselos lanzaría el servicio en ella).
	VolumeWait bool `json:"volume_wait,omitempty"`

	// Ready es lo que el daemon sabe de si el invitado terminó de arrancar según
	// su imagen (ReadyYes, ReadyWaiting, ReadyFailed; vacío si la imagen no
	// declara sonda ni ganchos, o nadie ha mirado). Ver ready.go.
	Ready string `json:"ready,omitempty"`

	// HooksPending es el tipo de restauración (api.ResyncInstance, ...) cuyos
	// ganchos el daemon aún debe lanzar porque el /resync falló con un agente
	// que sí los conoce; vacío si no hay ninguna. Se guarda para que un
	// reinicio del daemon no la pierda (ver internal/machine/listo_ganchos.go).
	HooksPending string `json:"hooks_pending,omitempty"`

	// Hold dice por qué el daemon la tiene parada y la despertará él mismo en
	// cuanto se pueda (HoldStoreFull). Vacío en el caso normal.
	Hold string `json:"hold,omitempty"`

	// DiskErrors cuenta las líneas de error de disco que su invitado escribió
	// en la consola (un EIO del host que le llegó como "I/O error, dev vdb",
	// un journal de ext4 abortado...); DiskErrorAt es cuándo se vio la última
	// y DiskError su texto, recortado. Sus datos pueden estar dañados: lo
	// dicen `kling ps` y `kling db doctor`. Las escribe el invitado, así que
	// solo sirven para avisar de SU máquina, nunca para decidir nada más.
	DiskErrors  int        `json:"disk_errors,omitempty"`
	DiskErrorAt *time.Time `json:"disk_error_at,omitempty"`
	DiskError   string     `json:"disk_error,omitempty"`

	// Agent es el agente de invitado que contestó a su /healthz: qué binario,
	// qué versión y qué capacidades anuncia (GuestAgent). nil = no se le ha
	// preguntado todavía, o nadie escucha. Un agente anterior a v0.18 queda
	// como GuestAgent vacío: contestó, pero no dice nada de sí mismo.
	Agent *GuestAgent `json:"agent,omitempty"`

	// VMM es el VMM (y su versión) que la lanzó por última vez ("kling-vz
	// 0.19.0", "firecracker 1.12.0"): con él se sella su volcado y se graba el
	// dorado que se haga de ella, aunque el daemon haya cambiado de backend
	// desde entonces. Vacío = lanzada por un daemon anterior.
	VMM string `json:"vmm,omitempty"`

	// Transition dice que una operación de ciclo de vida que va a sacarla de
	// su estado está en curso ahora mismo (TransitionFreezing, ...). La
	// máquina sigue figurando con su State de antes hasta que termina: un
	// freeze tarda segundos y durante ellos es "running". Quien elige máquinas
	// para usarlas (el planificador del gateway) debe saltarse las que lo
	// traen. Solo existe en las respuestas del daemon: no se guarda en el
	// estado, porque no sobrevive a la operación.
	Transition string `json:"transition,omitempty"`

	// MemShared: su RAM se mapea del mem.file de un dorado, compartido por
	// copia-en-escritura con las demás instancias (Firecracker, run -from o
	// fork). El globo es contraproducente ahí: ver Squeeze. Se apaga al
	// congelar y descongelar (la memoria pasa a ser suya).
	MemShared bool `json:"mem_shared,omitempty"`

	// CredentialDomains son los dominios con credencial inyectada por el proxy de
	// credenciales (POST /machines/{ref}/credentials). Solo los nombres: la clave
	// vive en memoria del daemon y el invitado solo ve un marcador.
	CredentialDomains []string `json:"credential_domains,omitempty"`
	// CredentialAnyDatabase son las variables (Env) de las credenciales
	// Postgres que entran en CUALQUIER base del servidor: sin -database, o de
	// un almacén anterior a que fuese obligatoria. Se ve en `kling inspect`
	// para que nadie lo descubra por la auditoría.
	CredentialAnyDatabase []string `json:"credential_any_database,omitempty"`

	// Milisegundos de la última operación, para ver el coste real de cada fase.
	BootMS   int64 `json:"boot_ms,omitempty"`
	FreezeMS int64 `json:"freeze_ms,omitempty"`
	ThawMS   int64 `json:"thaw_ms,omitempty"`

	// Wake desglosa el último despertar (thaw o reanudación) por fases. ThawMS
	// es solo la carga del snapshot; Wake.TotalMS es lo que de verdad esperó
	// quien pidió el thaw (ver docs/despertar.md).
	Wake *WakePhases `json:"wake,omitempty"`

	// Create desglosa por fases la última creación desde un snapshot (run
	// -from, o una copia de plantilla). Nil en las demás máquinas.
	Create *CreatePhases `json:"create,omitempty"`
}

// CreatePhases es el desglose de una creación desde un snapshot, en
// milisegundos. Cada campo es el tiempo de pared de esa fase; las fases no se
// solapan y TotalMS es lo que esperó quien pidió la creación (desde la entrada
// al daemon hasta tener la copia lista).
type CreatePhases struct {
	// ChecksMS es validar la petición y leer el snapshot.
	ChecksMS float64 `json:"checks_ms"`
	// DiskMS es preparar los discos de la copia (overlay, volúmenes).
	DiskMS float64 `json:"disk_ms"`
	// NetMS es montar la red de la copia.
	NetMS float64 `json:"net_ms"`
	// PersistMS es escribir el estado en disco antes de lanzar el VMM.
	PersistMS float64 `json:"persist_ms"`
	// GateWaitMS es la espera de un hueco en la puerta de arranque.
	GateWaitMS float64 `json:"gate_wait_ms"`
	// VMMMS es lanzar el VMM y esperar a su socket.
	VMMMS float64 `json:"vmm_ms"`
	// LoadMS es LoadSnapshot.
	LoadMS float64 `json:"load_ms"`
	// ResumeMS es reanudar y abrir reenvíos.
	ResumeMS float64 `json:"resume_ms"`
	// ResyncMS es la resincronización de reloj y entropía del invitado.
	ResyncMS float64 `json:"resync_ms"`
	// StartMS es entregar la máquina a su agente (solo snapshots por imagen).
	StartMS float64 `json:"start_ms,omitempty"`
	// FinishMS es el resto hasta devolver la copia.
	FinishMS float64 `json:"finish_ms"`
	TotalMS  float64 `json:"total_ms"`
	// VMM parte VMMMS, LoadMS y ResumeMS por dentro, como los vio el propio
	// VMM (solo macOS). Llega después de devolver la copia: una lectura justo
	// tras crearla puede no traerlo aún.
	VMM *VMMPhases `json:"vmm,omitempty"`
}

// StuckMachine es una máquina atascada a mitad de una operación (Info.Stuck).
type StuckMachine struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	PID        int       `json:"pid,omitempty"`
	Transition string    `json:"transition"`
	Since      time.Time `json:"since,omitempty"`
	Problem    string    `json:"problem"`
}

// WakePhases es el desglose de un despertar en el daemon, en milisegundos.
// Cada campo es el tiempo de pared de esa fase; TotalMS los suma todos más lo
// que quede entre ellos.
type WakePhases struct {
	// Tier es de dónde se despertó: "frozen" (snapshot en disco: VMM nuevo y
	// LoadSnapshot) o "paused" (VMM vivo en pausa: solo Resume).
	Tier string `json:"tier"`
	// WaitMS es la espera del candado de la máquina, de la puerta de arranque y
	// del disco, a que el volcado quede marcado como usado.
	WaitMS float64 `json:"wait_ms"`
	// CheckMS es comprobar que no quede ya un VMM vivo de esta máquina.
	CheckMS float64 `json:"check_ms"`
	// StoreMS es montar el almacén de copia al escribir para construir la
	// memoria de una copia congelada en diferencial (casi siempre ya lo está).
	StoreMS float64 `json:"store_ms,omitempty"`
	// MirrorMS es copiar al almacén el espejo de la memoria del dorado, o
	// esperar al que se copia tras el commit: solo el primer thaw de las
	// copias de un dorado, y solo si ese espejo aún no estaba hecho.
	MirrorMS float64 `json:"mirror_ms,omitempty"`
	// MemoryMS es el resto de construir esa memoria: clonar el espejo (o
	// copiar la base, sin almacén) y escribirle encima el diferencial. En
	// una máquina con el volcado comprimido, descomprimirlo.
	MemoryMS float64 `json:"memory_ms,omitempty"`
	// NetMS es montar (o comprobar) el namespace, el veth, el tap y las reglas.
	NetMS float64 `json:"net_ms"`
	// SpawnMS es lanzar el VMM (firecracker o jailer) y preparar su jaula.
	SpawnMS float64 `json:"spawn_ms"`
	// SocketMS es esperar a que su socket de API conteste.
	SocketMS float64 `json:"socket_ms"`
	// CredsMS es dar sus credenciales al VMM y a su proxy aparte antes de
	// cargar (solo macOS, con credenciales); va fuera de NetMS.
	CredsMS float64 `json:"creds_ms,omitempty"`
	// LoadMS es LoadSnapshot con reanudación (lo que siempre midió ThawMS), o
	// el Resume de una pausada.
	LoadMS float64 `json:"load_ms"`
	// ForwardsMS es abrir los reenvíos de puertos (solo macOS).
	ForwardsMS float64 `json:"forwards_ms,omitempty"`
	// ResyncMS es la resincronización de reloj y entropía del invitado.
	ResyncMS float64 `json:"resync_ms"`
	// CgroupMS es volver a meter el VMM en su cgroup con techo de CPU.
	CgroupMS float64 `json:"cgroup_ms"`
	// FinishMS es apuntar el estado y el resto hasta contestar.
	FinishMS float64 `json:"finish_ms"`
	TotalMS  float64 `json:"total_ms"`
	// VMM parte SpawnMS, SocketMS y LoadMS por dentro, como los vio el propio
	// VMM (solo macOS, y solo al despertar de un snapshot: una pausada no
	// crea VM). Llega después de contestar, como en CreatePhases.VMM.
	VMM *VMMPhases `json:"vmm,omitempty"`
}

// VMMPhases es el desglose que da el VMM de macOS (kling-vz, kling-hv) de la
// última vez que creó su VM, en milisegundos (GET /kling/info, timings). Lo
// que no pasó no sale. Firecracker no lo da.
type VMMPhases struct {
	// Kind es "restore" (desde un snapshot) o "boot" (arranque en frío).
	Kind string `json:"kind"`
	// NetMS es montar su pila de red y reenvíos.
	NetMS float64 `json:"net_ms"`
	// SandboxMS es confinarse (sandbox_init) antes de crear la VM.
	SandboxMS float64 `json:"sandbox_ms"`
	// CreateMS es crear la VM.
	CreateMS float64 `json:"create_ms"`
	// RestoreMS es cargar el estado guardado (solo restore).
	RestoreMS float64 `json:"restore_ms,omitempty"`
	// ResumeMS es reanudarla (solo restore); StartMS, arrancarla (solo boot).
	ResumeMS float64 `json:"resume_ms,omitempty"`
	StartMS  float64 `json:"start_ms,omitempty"`
	TotalMS  float64 `json:"total_ms"`
	// Inside es lo de dentro del VMM (kling-hv: traza.c); kling-vz no lo da.
	Inside *VMMInside `json:"vmm,omitempty"`
}

// VMMInside son las fases que kling-hv mide por dentro, en milisegundos: las
// mismas que su línea de KLING_HV_TRACE=1.
type VMMInside struct {
	Kind string `json:"kind,omitempty"`
	// ProcessMS va de lanzar el proceso a empezar a crear la VM.
	ProcessMS float64 `json:"process_ms,omitempty"`
	// PhasesMS es cada fase de antes de soltar la VM, por nombre.
	PhasesMS map[string]float64 `json:"phases_ms,omitempty"`
	// WaitMS es lo que no cae en ninguna fase.
	WaitMS float64 `json:"wait_ms,omitempty"`
	// SinceReleaseMS es cada hito desde que se soltó la VM, por nombre.
	SinceReleaseMS map[string]float64 `json:"since_release_ms,omitempty"`
	// TotalMS va de crear la VM a que conteste el agente.
	TotalMS float64 `json:"total_ms,omitempty"`
}

// Clone copia p entero, mapas incluidos. nil da nil.
func (p *VMMPhases) Clone() *VMMPhases {
	if p == nil {
		return nil
	}
	out := *p
	if p.Inside != nil {
		in := *p.Inside
		in.PhasesMS = clonarMs(p.Inside.PhasesMS)
		in.SinceReleaseMS = clonarMs(p.Inside.SinceReleaseMS)
		out.Inside = &in
	}
	return &out
}

func clonarMs(m map[string]float64) map[string]float64 {
	if m == nil {
		return nil
	}
	out := make(map[string]float64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// StartRequest es el cuerpo de POST /machines/{ref}/start. Env es el entorno
// de la máquina (KEY=valor, como RunRequest.Env): kindling solo guarda sus
// nombres (Machine.EnvKeys), así que arrancarla otra vez exige volver a darlos.
type StartRequest struct {
	Env []string `json:"env,omitempty"`
}

// RunRequest crea y arranca una microVM.
//
// Si From apunta a un snapshot dorado, la máquina se restaura desde él en vez de
// arrancar en frío, y el resto de campos se heredan del snapshot.
type RunRequest struct {
	Name   string `json:"name,omitempty"`
	Image  string `json:"image,omitempty"`
	From   string `json:"from,omitempty"`
	VCPUs  int    `json:"vcpus,omitempty"`
	MemMiB int    `json:"mem_mib,omitempty"`
	// MemMaxMiB arranca la máquina con este techo y el globo reteniendo la
	// diferencia con MemMiB, para poder subirla o bajarla sin reiniciar
	// (POST /machines/{ref}/resize). 0 = memoria fija.
	MemMaxMiB int `json:"mem_max_mib,omitempty"`
	// DiskMiB es el tamaño lógico del disco escribible de la máquina (su
	// overlay; disperso, así que solo cuesta lo que se escribe). 0 = el de
	// siempre (512). Una imagen de Docker que descarga un modelo o inicializa
	// una base de datos en su propio disco lo necesita; con -from no se
	// aplica: la copia hereda el disco del dorado.
	DiskMiB int `json:"disk_mib,omitempty"`

	// Egress: "none" (por defecto), "internet" o "allowlist". Nunca hay acceso a
	// redes privadas: el código de dentro se considera hostil.
	Egress string `json:"egress,omitempty"`

	// AllowDomains son los dominios permitidos cuando Egress es "allowlist".
	// Todo lo demás se descarta (IP directa, resolver ajeno, dominio no listado).
	// Se ignora en los otros modos.
	AllowDomains []string `json:"allow_domains,omitempty"`

	// HostPorts son puertos TCP del loopback del host que el invitado alcanza
	// en la pasarela (HostBridgeIP, HostBridgeName): un Ollama o un
	// llama-server con Metal en el Mac, en vez de una GPU virtual. Solo macOS
	// (kling-hv, kling-vz). Abren ESOS puertos aunque Egress sea "none", y
	// nada más (CapabilityHostPorts, docs/mac.md).
	HostPorts []HostPort `json:"host_ports,omitempty"`

	// TTLSeconds congela la máquina automáticamente pasado ese tiempo. Es la
	// pieza que hace "serverless" el modelo: una herramienta ociosa deja de
	// costar CPU y RAM sin intervención de nadie.
	TTLSeconds int `json:"ttl_seconds,omitempty"`

	// CPUPct acota el uso de CPU (100 = un core completo). Precedencia: este
	// campo > el del snapshot (con From) > el de la receta de la imagen >
	// CPUPctDefault > el del daemon.
	CPUPct int `json:"cpu_pct,omitempty"`
	// CPUPctDefault es el techo por defecto de quien pide (la configuración
	// del CLI): solo se usa si ni CPUPct, ni el snapshot, ni la imagen dicen
	// nada. Existe para que un valor por defecto del cliente no pise el de la
	// imagen como si fuera un flag.
	CPUPctDefault int `json:"cpu_pct_default,omitempty"`

	// NetMiBps es el caudal de red de la máquina en MiB/s, en cada sentido
	// (el limitador de Firecracker). 0 = el del daemon (daemon.net_mibps, 16
	// por defecto). Las carpetas compartidas viajan por la red: run -share y
	// compose piden más. Con From no se aplica: la copia hereda el del
	// dorado. En macOS no hay limitador y se ignora.
	NetMiBps int `json:"net_mibps,omitempty"`

	// WaitReady: no contestar hasta que el invitado esté listo según su imagen
	// (ver ready.go), o hasta ReadyTimeoutSeconds (por defecto 120). La
	// máquina se devuelve igual si no llega: Machine.Ready dice cómo quedó.
	WaitReady           bool `json:"wait_ready,omitempty"`
	ReadyTimeoutSeconds int  `json:"ready_timeout_seconds,omitempty"`

	// Volumes son los volúmenes a montar, en orden. Es la forma completa.
	Volumes []VolumeAttachment `json:"volumes,omitempty"`

	// Shares son carpetas del host a meter en la máquina: una copia de solo
	// lectura (modo copy, subida antes con POST /shares/uploads) o el directorio
	// vivo (ro, rw). Solo al arrancar en frío: con From se rechaza.
	Shares []ShareSpec `json:"shares,omitempty"`

	// AllowExec enciende la ejecución de comandos y el acceso a ficheros dentro
	// del invitado (POST /machines/{ref}/exec, /files). Es opt-in explícito y se
	// decide al arrancar: viaja en la línea de comandos del kernel, que se congela
	// con la memoria. Con From, el snapshot tiene que haberse hecho de una
	// máquina con AllowExec (si no, 409); y al revés, las máquinas de un snapshot
	// con AllowExec la tienen siempre, se pida o no.
	AllowExec bool `json:"allow_exec,omitempty"`

	// Nested arranca la máquina con virtualización anidada: el invitado
	// arranca en EL2 con un kernel con KVM (images/vmlinux-nested) y puede
	// correr Firecracker dentro. Solo con el backend kling-hv en un Mac que lo
	// admita (M3 o posterior, macOS 15 o posterior; docs/backend-hv.md), sin
	// From. Una máquina así no se congela, ni se hace snapshot o fork de ella.
	Nested bool `json:"nested,omitempty"`

	// OnTTL es qué pasa cuando vence TTLSeconds: "freeze" (por defecto) o
	// "remove".
	OnTTL string `json:"on_ttl,omitempty"`

	// Volume monta un volumen persistente como tercer disco. VolumeMount es
	// dónde aparece dentro del invitado (por defecto /data).
	//
	// Es la respuesta a "quiero que lo que escriba mi herramienta sobreviva":
	// el overlay de cada máquina muere con ella, y un directorio del host
	// montado dentro rompería el aislamiento que justifica usar microVMs.
	Volume      string `json:"volume,omitempty"`
	VolumeMount string `json:"volume_mount,omitempty"`
	// VolumeReadOnly monta el volumen en SOLO LECTURA. Es lo que permite que
	// varias microVMs compartan uno: un ext4 no admite dos escritores, pero sí
	// muchos lectores. Sirve para una biblioteca de paquetes común.
	VolumeReadOnly bool `json:"volume_read_only,omitempty"`

	Labels map[string]string `json:"labels,omitempty"`

	// Env es el entorno de la máquina, KEY=valor (ver machine_env.go): llega
	// al invitado por MMDS y su agente lo pone encima del de la imagen para el
	// servicio, la sonda de listo y exec. Viaja solo en el cuerpo de esta
	// petición: el daemon no lo guarda ni lo enseña (Machine.EnvKeys son los
	// nombres). Solo en frío: con From se rechaza, porque la copia es la
	// memoria del dorado y su servicio ya arrancó con el entorno de aquel.
	Env []string `json:"env,omitempty"`
	// ShareWait: el agente espera a tantas carpetas vivas (con plazo) antes
	// de lanzar el servicio de la imagen, para que no arranque sin su código.
	// 0 = las carpetas vivas de Shares. Sirve para preparar una plantilla sin
	// carpetas cuyo servicio arranque cuando se le den: sus copias (From con
	// el mismo número de carpetas vivas) las reciben tras restaurar. Un agente
	// anterior lo ignora y arranca el servicio en seguida.
	ShareWait int `json:"share_wait,omitempty"`
	// Publish son puertos que el daemon publica en 127.0.0.1 en cuanto la
	// máquina existe (como POST /machines/{ref}/publish). Todos o ninguno:
	// uno ocupado falla la creación antes de arrancar nada. Un daemon sin
	// api.CapabilityPublish lo ignora.
	Publish []PortPublish `json:"publish,omitempty"`
	// Entrypoint y Cmd sustituyen a los de la imagen para el servicio de esta
	// máquina, sin hornear otra imagen: el ENTRYPOINT y el CMD de Docker
	// (`docker run --entrypoint x img args...`). Cmd solo cambia los
	// argumentos y conserva el ENTRYPOINT; Entrypoint cambia el ejecutable y,
	// sin Cmd, deja los argumentos vacíos, como Docker. Llegan por MMDS como el
	// entorno (MachineCmdMMDSKey) y solo en frío: con From se rechazan (el
	// servicio del dorado ya arrancó con el suyo). Un daemon sin
	// CapabilityMachineCmd los ignoraría: el CLI la mira antes de mandarlos.
	Entrypoint []string `json:"entrypoint,omitempty"`
	Cmd        []string `json:"cmd,omitempty"`
	// VolumeWait: la máquina arranca con sus Volumes puestos pero SIN
	// montar, y el servicio de la imagen sin lanzar, hasta que el host se los
	// monta. Es para guardar una plantilla de un servicio con volúmenes sin
	// congelar en su memoria la caché de un disco que después cambia: el
	// commit no los toca (no están montados) y cada copia, al restaurarse, los
	// monta y lanza el servicio con los datos de ahora. Necesita Volumes y no
	// vale con From. Solo el primer arranque: un Start los monta como siempre.
	VolumeWait bool `json:"volume_wait,omitempty"`
	// Fresh arranca en frío aunque haya un snapshot de la imagen con estos
	// parámetros, y no guarda uno (docs/snapshot-imagen.md). Solo con Image.
	Fresh bool `json:"fresh,omitempty"`
}

// CapabilityImageSnapshots es la capacidad de GET /info que dice que el
// daemon restaura `run -image` de un snapshot por imagen cuando puede, y que
// entiende RunRequest.Fresh y GET/DELETE /image-snapshots.
const CapabilityImageSnapshots = "image-snapshots"

// ImageSnapshot es un snapshot por imagen (GET /image-snapshots): una caché
// del daemon, no un dorado del usuario. Lo que lo distingue de otro de la
// misma imagen son los parámetros que cambian el estado del invitado.
type ImageSnapshot struct {
	Name      string    `json:"name"`
	Image     string    `json:"image"`
	VCPUs     int       `json:"vcpus"`
	MemMiB    int       `json:"mem_mib"`
	MemMaxMiB int       `json:"mem_max_mib,omitempty"`
	DiskMiB   int       `json:"disk_mib"`
	AllowExec bool      `json:"allow_exec,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	LastUsed  time.Time `json:"last_used"`
	// DiskBytes es lo que ocupa en disco (memoria volcada, disco y estado).
	DiskBytes int64 `json:"disk_bytes"`
	// Instances son las máquinas vivas restauradas de aquí.
	Instances int `json:"instances"`
	// Stale dice por qué ya no se usará (la imagen o el kernel cambiaron); el
	// daemon lo borra en cuanto nadie lo usa.
	Stale string `json:"stale,omitempty"`
}

// ImageSnapshotsPrune es la respuesta de DELETE /image-snapshots.
type ImageSnapshotsPrune struct {
	Removed    int   `json:"removed"`
	FreedBytes int64 `json:"freed_bytes"`
}

// ImageSnapshotsInfo es el resumen de GET /info: si están activos (y si no,
// por qué), cuántos hay, lo que ocupan y el tope de disco.
type ImageSnapshotsInfo struct {
	Enabled   bool   `json:"enabled"`
	Reason    string `json:"reason,omitempty"`
	Count     int    `json:"count"`
	DiskBytes int64  `json:"disk_bytes"`
	CapBytes  int64  `json:"cap_bytes"`
}

// CapabilityMachineCmd es la capacidad de GET /info que dice que el daemon
// entiende RunRequest.Entrypoint y RunRequest.Cmd.
const CapabilityMachineCmd = "machine-cmd"

// MachineCmdBootParam (kling.cmd=1) le dice al agente que hay un comando de
// la máquina en MMDS y que no arranque el servicio de la imagen sin él.
const MachineCmdBootParam = "kling.cmd"

// MachineCmdMMDSKey es la clave del almacén MMDS que lleva el comando de la
// máquina (MachineCmd). Como el entorno, el daemon la borra cuando el agente
// contesta.
const MachineCmdMMDSKey = "machine_cmd"

// MachineCmd es el comando de una máquina tal como viaja por MMDS. nil en
// un campo es "el de la imagen".
type MachineCmd struct {
	Entrypoint []string `json:"entrypoint,omitempty"`
	Cmd        []string `json:"cmd,omitempty"`
}

// Límites del comando de una máquina: caben con el entorno en el almacén.
const (
	MaxMachineCmdArgs  = 1024
	MaxMachineCmdBytes = 32 << 10
)

// CheckMachineCmd valida un comando de máquina.
func CheckMachineCmd(c MachineCmd) error {
	n, total := 0, 0
	for _, l := range [][]string{c.Entrypoint, c.Cmd} {
		for _, a := range l {
			if strings.ContainsRune(a, 0) {
				return fmt.Errorf("invalid command: an argument has a NUL byte")
			}
			n++
			total += len(a) + 1
		}
	}
	if n > MaxMachineCmdArgs {
		return fmt.Errorf("the command has %d arguments, over the limit of %d", n, MaxMachineCmdArgs)
	}
	if total > MaxMachineCmdBytes {
		return fmt.Errorf("the command is %d bytes, over the limit of %d", total, MaxMachineCmdBytes)
	}
	if len(c.Entrypoint) > 0 && c.Entrypoint[0] == "" {
		return fmt.Errorf("invalid command: the entrypoint's executable is empty")
	}
	return nil
}

// GuestPort es donde escucha el puente dentro de la microVM. Vive aquí, y no en
// el gateway, porque también lo necesita el manager para pedirle al invitado que
// vacíe su volumen antes de morir — y machine no puede importar gateway.
const GuestPort = 8080

// VolumeAttachment es un volumen montado en una microVM: cuál, dónde y cómo.
//
// Se admite más de uno porque los dos usos naturales se estorban: un servicio
// quiere su almacenamiento propio en escritura Y la biblioteca de paquetes
// compartida en lectura, y con un solo disco había que elegir.
//
// El ORDEN importa y es parte del contrato: el orden de esta lista es el orden
// en que se enganchan los discos (/dev/vdc, /dev/vdd, ...) y el orden en que
// viajan los puntos de montaje en la línea de comandos del kernel. Reordenarla
// entre el arranque y la restauración montaría cada volumen en el sitio del
// otro.
type VolumeAttachment struct {
	Name     string `json:"name"`
	Mount    string `json:"mount"`
	ReadOnly bool   `json:"read_only,omitempty"`
	// DriveID es cómo se llama este disco DENTRO del VMM.
	//
	// Queda fijado en el primer arranque en frío y viaja con cada snapshot de la
	// cadena: a una VM restaurada solo se le puede reapuntar un disco por el
	// nombre con el que se congeló. Deducirlo del meta.json rompía la cadena,
	// porque el meta SÍ cambia en cada commit y el nombre del disco no.
	//
	// Vacío en máquinas y snapshots anteriores a este campo; quien restaura
	// aplica entonces la heurística de siempre.
	DriveID string `json:"drive_id,omitempty"`
	// Sync es qué hace un flush del invitado (fsync, sync, el journal de
	// ext4) en este volumen, en macOS (kling-hv y kling-vz):
	//
	//   - "" o VolumeSyncFull: llega al disco físico (F_FULLFSYNC). Lo de
	//     siempre, y lo único que aguanta un corte de luz.
	//   - VolumeSyncBarrier: solo orden (F_BARRIERFSYNC; en kling-vz, el
	//     fsync de macOS). Un corte puede llevarse los últimos segundos
	//     escritos, pero no deja el sistema de ficheros a medias.
	//   - VolumeSyncNone: el flush no hace nada. Si el Mac se cae, el ext4
	//     del volumen puede quedar roto: solo para volúmenes de desarrollo
	//     que se pueden tirar.
	//
	// Solo en volúmenes de escritura. Firecracker lo ignora: sus discos van
	// con la caché de siempre (docs/volumes.md). No va al meta del snapshot:
	// es de la máquina que lo pidió, y una réplica de un dorado vuelve a
	// full salvo que lo pida ella.
	Sync string `json:"sync,omitempty"`
}

// Modos de VolumeAttachment.Sync.
const (
	VolumeSyncFull    = "full"
	VolumeSyncBarrier = "barrier"
	VolumeSyncNone    = "none"
)

// ValidVolumeSync dice si v es un modo de VolumeAttachment.Sync ("" = full).
func ValidVolumeSync(v string) bool {
	return v == "" || v == VolumeSyncFull || v == VolumeSyncBarrier || v == VolumeSyncNone
}

// MaxVolumes acota cuántos puede llevar una microVM.
//
// El límite existe porque cada volumen es un disco más, y los discos se nombran
// por letra: vda es la base, vdb el overlay, y de vdc en adelante los volúmenes.
// Cuatro cubre de sobra los usos reales y mantiene la correspondencia legible.
const MaxVolumes = 4

// VolumeBootParam es el parámetro de la línea de comandos del kernel por el que
// el invitado sabe dónde montar su volumen.
//
// Viaja por ahí y no dentro de la imagen para que el mismo snapshot dorado sirva
// con volúmenes distintos, o sin ninguno.
const VolumeBootParam = "kling.volume"

// LegacyVolumeDriveID es como se llamaba el disco de volumen cuando solo podía
// haber uno. Los snapshots congelados entonces lo llevan grabado dentro y no se
// pueden reescribir, así que restaurarlos exige seguir usando este nombre.
const LegacyVolumeDriveID = "volume"

// LayerBootParam dice al invitado en qué disco está la capa de servicio.
//
// Una imagen por capas son dos discos de solo lectura: la base compartida por
// todos los servicios (vda) y el delta propio de este (un disco extra). El
// device viaja aquí, y no por posición, porque la posición depende de cuántos
// volúmenes lleve la máquina — el mismo motivo por el que el punto de montaje
// del volumen viaja en VolumeBootParam.
//
// Ausente = imagen monolítica: el invitado hace el overlay de siempre sobre /.
const LayerBootParam = "kling.layer"

// ExecBootParam enciende la ejecución de comandos dentro del invitado.
//
// Solo lo pone el anfitrión, y solo en las microVMs de un solo uso que pueblan
// un volumen. Una microVM de servicio no lo lleva nunca: el invitado no puede
// concederse a sí mismo esa capacidad porque la línea de comandos del kernel la
// escribe quien arranca la máquina.
const ExecBootParam = "kling.exec"

// ShareWaitBootParam (kling.shares=N) le dice al agente cuántas carpetas vivas
// esperar antes de lanzar el servicio (RunRequest.ShareWait). Un agente
// anterior no lo conoce: avisa y lo ignora.
const ShareWaitBootParam = "kling.shares"

// VolumeWaitBootParam (kling.volwait=1) le dice al agente que no monte sus
// volúmenes ni lance el servicio hasta que el host se los monte
// (RunRequest.VolumeWait).
const VolumeWaitBootParam = "kling.volwait"

// CapabilityVolumeWait es la capacidad de GET /info que dice que el daemon
// entiende RunRequest.VolumeWait.
const CapabilityVolumeWait = "volume-wait"

// Image es una imagen de rootfs ya construida ($ROOT/images/$NAME.ext4): la base
// de la que se arrancan las microVMs. Hasta que existió GET /images no se podían
// ni enumerar.
type Image struct {
	Name string `json:"name"`
	// SizeBytes es el tamaño LÓGICO del .ext4; DiskBytes lo REALMENTE asignado en
	// disco (bloques × 512). Con ficheros dispersos difieren, así que el lógico
	// solo no dice cuánto se recupera al borrar. Mismo par que Volume.
	//
	// En una imagen por capas miden LA CAPA, no la suma con la base: la base no
	// es suya, se comparte con todas las demás, y sumársela a cada una haría creer
	// que el disco está N veces más lleno de lo que está. Lo que cuesta este
	// servicio, y lo que se recupera al borrarlo, es su capa.
	SizeBytes int64 `json:"size_bytes"`
	DiskBytes int64 `json:"disk_bytes"`
	HasRecipe bool  `json:"has_recipe"` // se guardó cómo se construyó
	UsedBy    int   `json:"used_by"`    // snapshots dorados que salieron de aquí

	// Base es la imagen sobre la que se apoya, si va por capas. Vacío =
	// monolítica, que es como se construía todo antes.
	Base string `json:"base,omitempty"`

	// Agent es el agente de invitado de la imagen (ImageRecipe.Agent, o la
	// versión de kling que la construyó si la receta es de antes). nil = no
	// se sabe. Es lo que `kling image ls` y `kling doctor` comparan para
	// avisar de un agente viejo.
	Agent *GuestAgent `json:"agent,omitempty"`

	// Layers cuenta las imágenes por capas que usan ESTA como base.
	//
	// Es lo que dice si se puede retirar: una base con capas encima no se puede
	// borrar aunque no tenga snapshots propios — se llevaría por delante todos
	// esos servicios, que solo guardan su delta.
	Layers int `json:"layers,omitempty"`

	// ImageSnapshots y ImageSnapshotBytes son sus snapshots por imagen
	// (docs/snapshot-imagen.md) y lo que ocupan: una caché del daemon, que
	// no la retiene (image rm los borra con ella).
	ImageSnapshots     int   `json:"image_snapshots,omitempty"`
	ImageSnapshotBytes int64 `json:"image_snapshot_bytes,omitempty"`
}

// Volume es almacenamiento que sobrevive a la microVM que lo usa.
type Volume struct {
	Name string `json:"name"`
	Path string `json:"path"`
	// SizeBytes es el tamaño lógico; UsedBytes lo realmente asignado en disco,
	// que con un fichero disperso no tiene nada que ver.
	SizeBytes int64 `json:"size_bytes"`
	UsedBytes int64 `json:"used_bytes"`
	// UsedBy son las máquinas que lo tienen montado ahora mismo.
	UsedBy []string `json:"used_by,omitempty"`
	// Snapshots cuenta sus copias guardadas, "undo" incluido. Mientras haya
	// alguna, borrar el volumen exige pedirlo explícitamente.
	Snapshots int `json:"snapshots,omitempty"`
	// Labels son las de CreateVolumeRequest. Compose pone su proyecto y su
	// fichero, y down -v solo borra los volúmenes que llevan los suyos.
	Labels map[string]string `json:"labels,omitempty"`
}

// VolumeSnapshot es una copia de un volumen tomada sin escritores: el punto al
// que se puede volver con restore.
type VolumeSnapshot struct {
	Volume    string    `json:"volume"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	SizeBytes int64     `json:"size_bytes"`
	// UsedBytes es lo asignado. Con reflink o clonefile se comparte con el
	// volumen, así que sumar estas cifras sobrestima lo que ocupa de verdad.
	UsedBytes int64 `json:"used_bytes"`
	// Undo marca la copia que restore guarda del estado anterior.
	Undo bool `json:"undo,omitempty"`
	// Mode dice cómo se hizo la copia (reflink, clone o copy). Solo viene en
	// la respuesta de quien la acaba de crear.
	Mode string `json:"mode,omitempty"`
}

// VolumeSnapshotUndo es el nombre reservado de la copia previa a un restore.
const VolumeSnapshotUndo = "undo"

// SnapshotVolumeRequest toma un snapshot; sin nombre, la hora UTC.
type SnapshotVolumeRequest struct {
	Name string `json:"name,omitempty"`
}

// RestoreVolumeRequest devuelve un volumen al contenido de un snapshot.
type RestoreVolumeRequest struct {
	Snapshot string `json:"snapshot"`
}

// RestoreVolumeResult cuenta qué se restauró y dónde quedó lo anterior.
type RestoreVolumeResult struct {
	Volume   string          `json:"volume"`
	Snapshot string          `json:"snapshot"`
	Mode     string          `json:"mode"`
	Undo     *VolumeSnapshot `json:"undo"`
}

// CreateVolumeRequest crea un volumen.
type CreateVolumeRequest struct {
	Name    string `json:"name"`
	SizeMiB int    `json:"size_mib,omitempty"`
	// Labels quedan con el volumen (Volume.Labels). Un daemon anterior las
	// ignora.
	Labels map[string]string `json:"labels,omitempty"`
}

// CloneVolumeRequest clona un volumen en otro nuevo (POST /volumes/{name}/clone).
type CloneVolumeRequest struct {
	// To es el nombre del volumen nuevo. No puede existir.
	To string `json:"to"`
	// Copy permite caer a una copia completa si el sistema de ficheros del
	// host no sabe clonar (ext4). Sin él, un host sin reflink contesta 409:
	// una copia de 50 GiB no es lo mismo que un clon de milisegundos, y quien
	// la pide tiene que saberlo.
	Copy bool `json:"copy,omitempty"`
}

// CloneVolumeResult es lo que salió del clon.
type CloneVolumeResult struct {
	Volume *Volume `json:"volume"`
	// Method es cómo se hizo: CloneReflink, CloneClonefile o CloneCopy.
	Method string `json:"method"`
	// Filesystem es el sistema de ficheros de <root>/volumes (xfs, btrfs,
	// ext4, apfs…), para que un 409 o una copia lenta se entiendan.
	Filesystem string `json:"filesystem,omitempty"`
	ElapsedMS  int64  `json:"elapsed_ms"`
}

// Métodos de clonado de un disco.
const (
	// CloneReflink: FICLONE de Linux (XFS con reflink, btrfs, bcachefs, ZFS
	// con block cloning). Instantáneo; los bloques se comparten hasta que uno
	// de los dos escribe.
	CloneReflink = "reflink"
	// CloneClonefile: clonefile(2) de APFS en macOS. Lo mismo que reflink.
	CloneClonefile = "clonefile"
	// CloneCopy: copia completa (dispersa). Cuesta tiempo y disco
	// proporcionales al tamaño.
	CloneCopy = "copy"
)

// CloneInfo dice, directorio por directorio, si el daemon puede clonar discos
// desde <root>/volumes. Es una sonda real (un clon de verdad de un fichero de
// prueba), no una deducción del tipo de sistema de ficheros: ZFS sin block
// cloning, un XFS formateado sin reflink o un directorio montado desde otro
// disco dan el mismo "no" que un ext4, y solo probándolo se sabe.
type CloneInfo struct {
	// Method es el método que usaría un clon dentro de volumes/, o "" si
	// ninguno: entonces solo cabe la copia completa.
	Method string     `json:"method,omitempty"`
	Dirs   []CloneDir `json:"dirs,omitempty"`
}

// CloneDir es el resultado de la sonda para un directorio bajo <root>.
type CloneDir struct {
	// Dir es el nombre bajo <root>: volumes, machines, snapshots, jails.
	Dir        string `json:"dir"`
	Filesystem string `json:"filesystem,omitempty"`
	// Reflink: un fichero de volumes/ se puede clonar AQUÍ. Exige el mismo
	// sistema de ficheros que volumes/ y que ese sistema sepa clonar.
	Reflink bool `json:"reflink"`
	// Error es por qué no, cuando no (EOPNOTSUPP, EXDEV…).
	Error string `json:"error,omitempty"`
}

// Snapshot es una microVM congelada y reutilizable: el artefacto del que se
// instancian N máquinas.
//
// Es a nivel de imagen, no de máquina. Todas las instancias mapean el MISMO
// fichero de memoria, así que el kernel comparte sus páginas en page cache: la
// segunda instancia y las siguientes salen casi gratis en RAM.
type Snapshot struct {
	Name      string    `json:"name"`
	Image     string    `json:"image"`
	CreatedAt time.Time `json:"created_at"`
	VCPUs     int       `json:"vcpus"`
	MemMiB    int       `json:"mem_mib"`
	MemMaxMiB int       `json:"mem_max_mib,omitempty"` // techo de resize; ver Machine.MemMaxMiB
	MemBytes  int64     `json:"mem_bytes"`             // ocupación real del fichero de memoria
	DiskBytes int64     `json:"disk_bytes"`            // total del snapshot en disco
	Instances int       `json:"instances"`             // máquinas vivas restauradas de aquí

	// SinAgente: al guardarlo no había agente escuchando en la plantilla, y
	// run -from se salta el resync (nadie lo atendería). Falso/ausente: se
	// intenta, como en los dorados anteriores a este campo.
	SinAgente bool `json:"sin_agente,omitempty"`

	// ConAgente: al guardarlo el agente SÍ escuchaba (kling save lo sondeó).
	// Una copia suya cuyo agente no contesta no es "una imagen sin agente":
	// es un fallo, y no se entrega (resyncInstancia). Falso/ausente: no se
	// sabe (un dorado anterior al campo, un fork, un grafo).
	ConAgente bool `json:"con_agente,omitempty"`

	// Warnings solo va en la respuesta de un commit (kling save): lo que salió
	// mal fuera del dorado, que sí vale (p.ej. la plantilla no pudo volver a
	// montar sus volúmenes y quedó fallida). No se guarda en meta.json.
	Warnings []string `json:"warnings,omitempty"`

	// Volumes son los volúmenes que tenía la plantilla, en el orden de los
	// discos. Se recuerdan para que despertar una instancia no exija repetirlos:
	// el gateway despierta servicios por nombre y no sabe nada de volúmenes.
	//
	// Y sobre todo porque el CONJUNTO DE DISCOS queda fijado al congelar:
	// Firecracker no admite añadir ni quitar discos a una VM restaurada, así que
	// al restaurar hay que reenganchar exactamente estos, en este orden.
	Volumes []VolumeAttachment `json:"volumes,omitempty"`

	// Timings es el desglose del commit que hizo este dorado. Semilla de la
	// ronda 9 (C9-12): solo viene en la respuesta de Commit (Z1), nunca en los
	// listados ni en meta.json.
	Timings *CommitTimings `json:"timings,omitempty"`

	// Los tres campos siguientes son de los snapshots de una sola unidad, de
	// antes de que una microVM pudiera llevar varios. Se conservan para poder
	// leerlos: un snapshot ya congelado no se puede reescribir, y romperlos
	// obligaría a reimportar todos los servicios existentes. VolumeSet() los
	// normaliza a la lista y es lo único que debe consultar el resto del código.
	Volume         string `json:"volume,omitempty"`
	HasVolume      bool   `json:"has_volume,omitempty"`
	VolumeMount    string `json:"volume_mount,omitempty"`
	VolumeReadOnly bool   `json:"volume_read_only,omitempty"`

	// Egress es la política de red con la que se importó el servicio.
	//
	// Vive aquí porque las instancias se crean DESDE el snapshot, no desde la
	// máquina original: sin esto, un servicio importado con acceso a internet
	// despertaba sin él y toda llamada suya al exterior fallaba, para siempre y
	// sin explicación.
	Egress string `json:"egress,omitempty"`

	// CPUPct es el techo de CPU (% de un core) con el que se importó el servicio.
	// Viaja con el snapshot por la misma razón que Egress: las instancias nacen
	// DESDE él y el techo es un límite de cgroup en runtime, no algo que quede
	// dentro del volcado de memoria. Sin grabarlo, toda restauración caía al
	// defaultCPUPct=50 del daemon aunque el servicio se hubiera importado con más
	// —y en Mac ese estrangulamiento a media vCPU dobla el arranque en frío de
	// node (medido: 16 s a 50 % → 6.9 s a 100 %)—. 0 = usar el defecto del daemon
	// (compatibilidad con snapshots anteriores a este campo).
	CPUPct int `json:"cpu_pct,omitempty"`
	// CPUPctFixed: CPUPct lo pidió quien creó el dorado (-cpu-pct). Sus
	// instancias lo heredan, y con él, arrancar sin impulso (Machine.CPUPctFixed).
	CPUPctFixed bool `json:"cpu_pct_fixed,omitempty"`

	// AllowDomains es la lista de dominios permitidos cuando Egress es
	// "allowlist". Se graba junto al snapshot por la misma razón que Egress: las
	// instancias nacen DESDE el snapshot, y sin esto despertarían con la lista
	// vacía —es decir, sin poder salir a ninguno de sus dominios— para siempre.
	AllowDomains []string `json:"allow_domains,omitempty"`

	// AllowExec: la plantilla tenía la ejecución encendida, y por tanto la
	// tienen todas sus instancias (la puerta se congeló con la memoria).
	AllowExec bool `json:"allow_exec,omitempty"`

	// EnvKeys son los nombres del entorno con que arrancó la máquina de la que
	// se hizo commit (Machine.EnvKeys): sus valores están en la memoria
	// congelada y las instancias los heredan.
	EnvKeys []string `json:"env_keys,omitempty"`

	// ShareWait: la máquina de la que se hizo commit arrancó con su agente
	// esperando a tantas carpetas vivas (Machine.ShareWait). Solo una
	// plantilla así acepta carpetas vivas al instanciarla, y tantas como
	// éstas: su servicio aún no arrancó y arranca con ellas.
	ShareWait int `json:"share_wait,omitempty"`

	// Labels heredadas de la máquina de la que se hizo commit. Las instancias
	// las reciben salvo que se sobrescriban.
	Labels map[string]string `json:"labels,omitempty"`

	// CredentialDomains son los dominios con credencial de plantilla
	// (PUT /snapshots/{name}/credentials): cada instancia que nazca de aquí
	// las recibe en su proxy de credenciales al arrancar. Solo los nombres; la
	// clave vive cifrada en el daemon. No está en meta.json: se rellena al leer.
	CredentialDomains []string `json:"credential_domains,omitempty"`
	// CredentialAnyDatabase: como en Machine, las variables de las
	// credenciales Postgres de plantilla que entran en cualquier base.
	CredentialAnyDatabase []string `json:"credential_any_database,omitempty"`

	// INTEGRIDAD. sha256 del overlay dorado (rootfs) y del volcado de estado
	// (snap.file), calculados al congelar y verificados al restaurar. Detectan que
	// un snapshot se corrompió en disco —bit rot, una copia a medias, un tercero
	// que lo tocó— antes de despertar una microVM en un estado que ya no es el que
	// se congeló, y que sin esto no daría una sola señal.
	//
	// El mem.file no va aquí: ver MemDigest.
	RootfsSHA256 string `json:"rootfs_sha256,omitempty"`
	SnapSHA256   string `json:"snap_sha256,omitempty"`
	// RootfsDigest sustituye a RootfsSHA256 desde meta.json v2: el overlay en
	// árbol de sha256 (internal/digest.Tree, "sha256-tree-64k:<hex>"; hasta la v5,
	// "sha256-tree-4m:"), en paralelo y sin leer los huecos. Un dorado lleva uno
	// de los dos.
	RootfsDigest string `json:"rootfs_digest,omitempty"`
	// MemDigest es el digest en árbol del mem.file (internal/digest.Tree, con
	// su prefijo): la RAM del invitado, perforada, así que hashearlo solo lee
	// las páginas con datos. Se calcula al hacer commit y se comprueba la
	// primera vez que se restaura (Manager.verifyIntegrity), y lo cubre la
	// firma v2. Los dorados de antes no lo llevan y no se comprueba.
	MemDigest string `json:"mem_digest,omitempty"`
	// ImageDigest y BaseDigest son el disco de solo lectura sobre el que se
	// congeló (internal/digest.Tree4M, con su prefijo): ImageDigest el ext4 de
	// la imagen, o su capa si va por capas, y BaseDigest la base de esa capa
	// (vacío en una monolítica). El overlay y la RAM del dorado solo valen
	// sobre ese disco: si cambia por debajo, sus copias restauran una caché de
	// páginas que no casa con él. Los cubre la firma v2 y se comprueban al
	// restaurar (meta.json v4); los dorados de antes y los de fork no los
	// llevan y no se comprueba.
	ImageDigest string `json:"image_digest,omitempty"`
	BaseDigest  string `json:"base_digest,omitempty"`

	// KernelSHA256 es el sha256 del vmlinux con el que se congeló el snapshot.
	// Campo nuevo y opcional: los snapshots anteriores a K1 (kernel propio) no
	// lo llevan y siguen restaurándose igual, sin comprobación.
	//
	// Es diagnóstico: restaurar no usa vmlinux (el kernel del invitado va en
	// mem.file con el resto de su memoria), así que un kernel distinto no
	// impide restaurar; solo se avisa en el log, porque el siguiente arranque
	// en frío de esa plantilla sí usaría el nuevo. Ver Manager.avisoKernel.
	//
	// DELIBERADAMENTE fuera de Signature (ver contenidoFirmado en firma.go):
	// incluirlo en el HMAC habría invalidado la firma de todo snapshot anterior
	// a este campo, porque el contenido firmado cambiaría de forma para un
	// snapshot cuyo firmar() original nunca lo vio. Y no hace falta cubrirlo:
	// no decide cómo nace la instancia (eso ya lo cubren Rootfs/Snap/la
	// política), es una comprobación de compatibilidad, no un límite de
	// seguridad.
	KernelSHA256 string `json:"kernel_sha256,omitempty"`

	// GuestIPv6Off dice si, al congelar este dorado, el kernel del invitado ya
	// arrancaba con `ipv6.disable=1` (ver knet.BootArg en internal/net/net.go):
	// es decir, si viene de un arranque en frío o de una cadena de commits que
	// arranca en uno posterior a esa barrera. Campo nuevo y opcional: los
	// dorados congelados antes de ella no lo llevan, y se leen como "no
	// consta" (false), NO como "confirmado que sigue con IPv6 vivo" — no hay
	// dónde comprobarlo a posteriori, porque la línea de arranque queda dentro
	// de mem.file, ya congelada.
	//
	// Es diagnóstico, no un límite de seguridad: `applyIPv6Barrier` (defensa en
	// profundidad en el namespace del host) cierra el paso igual a estos
	// dorados, con o sin este campo. Lo que cambia es si el invitado, dentro de
	// su propio kernel, todavía tiene el módulo IPv6 cargado. Ver
	// Manager.avisoIPv6Invitado, que avisa una vez por dorado cuando falta.
	//
	// DELIBERADAMENTE fuera de Signature, por la misma razón que KernelSHA256
	// (ver el comentario de ese campo, arriba, y contenidoFirmado en firma.go):
	// cubrirlo invalidaría la firma de todo dorado anterior a este campo.
	GuestIPv6Off bool `json:"guest_ipv6_off,omitempty"`

	// GuestIPv6Stack: el invitado arrancó con el módulo IPv6 porque su imagen
	// lo pide (ImageRecipe.GuestIPv6Stack), sin direcciones v6. No es un dorado
	// anterior a la barrera por recongelar: GuestIPv6Off va a false a propósito
	// y el CLI no lo marca. Fuera de Signature, igual que GuestIPv6Off.
	GuestIPv6Stack bool `json:"guest_ipv6_stack,omitempty"`

	// CON QUÉ SE HIZO. VMM es el VMM y su versión al congelar
	// ("firecracker 1.12.0", "kling-vz 0.18.0"), MacOS la versión del sistema
	// en macOS y KlingVersion la del daemon. Vacíos en los dorados de antes
	// de meta.json v1: "no consta". Fuera de Signature, como KernelSHA256:
	// son compatibilidad, no política.
	VMM          string `json:"vmm,omitempty"`
	MacOS        string `json:"macos,omitempty"`
	KlingVersion string `json:"kling_version,omitempty"`
	// Arch es la arquitectura del host que lo hizo (runtime.GOARCH): un
	// volcado de amd64 no se restaura en arm64 ni al revés. Vacío = no consta.
	Arch string `json:"arch,omitempty"`

	// Stale, si no está vacío, es por qué este dorado no se puede restaurar
	// con el VMM de ahora ("made with firecracker 1.12.0; this host runs
	// firecracker 1.17.0"): hay que rehacerlo. Lo calcula el daemon al leer;
	// no se guarda en meta.json.
	Stale string `json:"stale,omitempty"`

	// Signature es el HMAC-SHA256, con la clave del host, de los hashes y la
	// política del snapshot. Detecta manipulación y snapshots traídos de otro
	// host, que los sha256 solos no detectan.
	Signature string `json:"signature,omitempty"`

	// Annotations son datos opacos que una extensión cuelga del snapshot: el
	// daemon los guarda en meta.json y los devuelve, sin interpretarlos
	// (kindling-mcp guarda su catálogo en "mcp.tools" y su salud en
	// "mcp.health").
	Annotations map[string]json.RawMessage `json:"annotations,omitempty"`
}

// CommitRequest congela una máquina en marcha como snapshot reutilizable.
//
// Replace pide reemplazar un snapshot que ya exista con ese nombre. Es opt-in a
// propósito: pisar un snapshot destruye el anterior, y eso no debe pasar por un
// nombre repetido sin querer. El caso que lo hace necesario es real: los
// snapshots quedan atados al TSC del host y un reinicio los invalida TODOS, así
// que rehacerlos es operación rutinaria, no excepción.
type CommitRequest struct {
	Name    string `json:"name"`
	Replace bool   `json:"replace,omitempty"`
	// Antes de congelar, el daemon espera a que el invitado esté listo según
	// su imagen (ver ready.go), como mucho ReadyTimeoutSeconds (por defecto
	// 120). SkipReady se lo salta (kling save -force).
	SkipReady           bool `json:"skip_ready,omitempty"`
	ReadyTimeoutSeconds int  `json:"ready_timeout_seconds,omitempty"`
}

// Event es un cambio de estado publicado en el bus del daemon.
type Event struct {
	Time    time.Time `json:"time"`
	Type    string    `json:"type"`
	ID      string    `json:"id,omitempty"`
	Name    string    `json:"name,omitempty"`
	Message string    `json:"message,omitempty"`
	// Owner es el kling.owner (LabelOwner) de la máquina del evento, si lo
	// tiene. Lo pone el daemon en los eventos que se publican cuando la
	// máquina ya no está para preguntarle (el borrado): con él, el filtro por
	// inquilino del bus no depende de que siga registrada.
	Owner string `json:"owner,omitempty"`
	// Dropped, solo en EvDropped: cuántos eventos perdió este suscriptor por
	// no leerlos a tiempo.
	Dropped int64 `json:"dropped,omitempty"`
}

// Tipos de evento.
const (
	EvCreated   = "machine.created"
	EvStarted   = "machine.started"
	EvFrozen    = "machine.frozen"
	EvThawed    = "machine.thawed"
	EvStopped   = "machine.stopped"
	EvCommitted = "snapshot.committed"
	EvAnnotated = "snapshot.annotated"
	EvStored    = "store.updated"
	EvFailed    = "machine.failed"
	EvResized   = "machine.resized"
	// EvEgressChanged: la política de salida de una máquina cambió (PATCH
	// /machines/{ref}/egress).
	EvEgressChanged = "machine.egress_changed"
	// EvBoostEnded: la máquina volvió de su impulso de CPU de arranque a su
	// techo configurado; el mensaje dice tras cuánto y por qué.
	EvBoostEnded = "machine.boost_ended"
	// EvGuestIPv6 se publica una vez por dorado, la primera vez que se
	// instancia (runFrom) uno sin GuestIPv6Off: el invitado conserva el
	// módulo IPv6 de su kernel, aunque el namespace del host lo tenga
	// bloqueado igual (applyIPv6Barrier). Ver Manager.avisoIPv6Invitado.
	EvGuestIPv6 = "snapshot.guest_ipv6"
	// EvDropped avisa a un suscriptor de que se perdió eventos (Dropped dice
	// cuántos): el bus no espera a nadie, y uno que no lee a tiempo pierde lo
	// que no cabe. Llega en cuanto vuelve a haber sitio, antes del siguiente.
	EvDropped = "events.dropped"
)

// ProcStat es la foto de recursos de UNA microVM.
//
// PSS y no RSS a propósito: las instancias de un mismo snapshot dorado mapean el
// MISMO fichero de memoria en copy-on-write, así que el RSS de cada proceso
// cuenta el mem.file entero y las N copias suman N veces lo que en realidad
// ocupa una. El PSS reparte cada página compartida entre quienes la mapean, y es
// la única cifra que suma lo que de verdad cuesta el host (~7 MiB por copia).
type ProcStat struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Service string `json:"service,omitempty"`
	From    string `json:"from,omitempty"` // snapshot dorado de origen, si lo hubo
	State   State  `json:"state"`
	PID     int    `json:"pid,omitempty"`
	PSSMiB  int64  `json:"pss_mib"`
	// FootprintMiB es su memoria en macOS (phys_footprint del VMM, del
	// auxiliar de Apple y de sus hijos: lo que Monitor de Actividad llama
	// memoria). Allí PSSMiB lleva la misma cifra, para clientes anteriores.
	// 0 en Linux, donde la cifra buena es el PSS.
	FootprintMiB int64 `json:"footprint_mib,omitempty"`
	// CPUSeconds es la CPU que ha gastado su VMM (con el auxiliar y los hijos
	// en macOS) desde que se lanzó; 0 = no se sabe. En Apple Silicon,
	// CPUPSeconds es la parte que corrió en núcleos de rendimiento y el resto
	// en los de eficiencia (CoreSplit dice que el reparto se conoce).
	CPUSeconds  float64 `json:"cpu_seconds,omitempty"`
	CPUPSeconds float64 `json:"cpu_p_seconds,omitempty"`
	CoreSplit   bool    `json:"core_split,omitempty"`
	// EnergyJoules es la energía que el sistema le atribuye (macOS, en
	// julios, desde que se lanzó); 0 = no se sabe.
	EnergyJoules float64 `json:"energy_joules,omitempty"`
	// Despertares de su VMM desde que se lanzó (0 = no se sabe). macOS da
	// los que sacan al paquete de CPU del reposo (WakeupsPkgIdle) y los de
	// interrupción (WakeupsInterrupt), con el auxiliar y los hijos; Linux,
	// los cambios de contexto voluntarios de todos sus hilos.
	WakeupsPkgIdle    uint64 `json:"wakeups_pkg_idle,omitempty"`
	WakeupsInterrupt  uint64 `json:"wakeups_interrupt,omitempty"`
	VoluntarySwitches uint64 `json:"voluntary_switches,omitempty"`
	// DiskReadBytes y DiskWriteBytes son la E/S de disco real de su VMM
	// desde que se lanzó (sin lo servido por la caché de páginas).
	DiskReadBytes  uint64 `json:"disk_read_bytes,omitempty"`
	DiskWriteBytes uint64 `json:"disk_write_bytes,omitempty"`
	// CPUThrottledSeconds es lo que su techo de CPU la lleva frenada
	// (throttled_usec de su cgroup en Linux, el regulador de kling-vz o
	// kling-hv en macOS); nil = no se sabe o no tiene techo que medir.
	CPUThrottledSeconds *float64 `json:"cpu_throttled_seconds,omitempty"`
	// StateSince es desde cuándo está en su estado (arranque, congelación,
	// pausa, parada o fallo); nil si no consta.
	StateSince *time.Time `json:"state_since,omitempty"`
}

// ProcStats es la respuesta de GET /procstats: el consumo del conjunto.
type ProcStats struct {
	Machines    []ProcStat     `json:"machines"`
	ByState     map[string]int `json:"by_state"`      // running/warm/… -> cuántas
	TotalPSSMiB int64          `json:"total_pss_mib"` // suma del PSS de las vivas
	// Memoria del host, leída de /proc/meminfo. 0 en dev sobre macOS (sin /proc).
	AvailableMiB int64 `json:"available_mib"` // MemAvailable
	FreeMiB      int64 `json:"free_mib"`      // MemFree
	// TotalMiB es la RAM física del host (hw.memsize en macOS); 0 si el
	// daemon no la da (Linux, o un daemon anterior). Con AvailableMiB da el
	// nivel de memoria con el que el gateway reparte el nivel pausada.
	TotalMiB int64 `json:"total_mib,omitempty"`
	// MemoryKind es qué mide la memoria por máquina: "pss" (Linux) o
	// "footprint" (macOS). Vacío = daemon anterior ("pss").
	MemoryKind string `json:"memory_kind,omitempty"`
}

// Info describe el daemon.
type Info struct {
	Version string `json:"version"`
	// API es la versión del API del daemon (APIVersion, apiversion.go): sube
	// solo si se quita o cambia algo del contrato (una ruta, un código, un
	// campo). 0 = daemon anterior, que es el API 1.
	API       int    `json:"api,omitempty"`
	Root      string `json:"root"`
	KVM       bool   `json:"kvm"`
	Machines  int    `json:"machines"`
	Firecrack string `json:"firecracker,omitempty"`
	// Capabilities lista las capacidades del API que sirve el daemon (p. ej.
	// "annotations", "store"). Un daemon anterior no la envía: vacía significa
	// "solo el API de siempre".
	Capabilities []string `json:"capabilities,omitempty"`
	// EncryptedAtRest dice si Root está sobre un disco cifrado (dm-crypt). nil =
	// no se sabe (daemon anterior, u otro sistema). Ver docs/cifrado.md.
	EncryptedAtRest *bool `json:"encrypted_at_rest,omitempty"`
	// Backend es el VMM con el que el daemon arranca las microVMs: "firecracker"
	// en Linux, "vz" en macOS (kling-vz). Vacío = daemon anterior, que siempre
	// era firecracker.
	Backend string `json:"backend,omitempty"`
	// BackendReason es por qué el daemon usa ese backend: "auto: …" con
	// daemon.vmm auto (macOS), "daemon.vmm hv", "KLING_VMM=vz". Vacío en Linux
	// y en daemons anteriores.
	BackendReason string `json:"backend_reason,omitempty"`
	// Stuck son las máquinas que el daemon no logró llevar al estado pedido y
	// sigue reintentando (un freeze que no pudo reanudarla, un rm cuyo VMM
	// sobrevivió al SIGKILL). Vacío = ninguna. Lo enseña `kling doctor`.
	Stuck []StuckMachine `json:"stuck,omitempty"`
	// ImageSnapshots resume los snapshots por imagen (docs/snapshot-imagen.md).
	// nil = daemon anterior.
	ImageSnapshots *ImageSnapshotsInfo `json:"image_snapshots,omitempty"`
	// PoolProblems son los fondos precalentados (kling template pool) que no
	// se pueden reponer: su dorado es de otro VMM, o el último intento falló.
	// Vacío = todos bien o ninguno.
	PoolProblems []PoolInfo `json:"pool_problems,omitempty"`
	// Arch es la arquitectura del host del daemon (GOARCH: "amd64", "arm64").
	// Las imágenes y el kernel son de una arquitectura: `kling images copy`
	// la compara antes de mover gigas que luego no arrancarían.
	Arch string `json:"arch,omitempty"`
	// ShareRoots son los directorios del host bajo los que se pueden compartir
	// carpetas en vivo (daemon.share_roots). Vacío = ninguno.
	ShareRoots []string `json:"share_roots,omitempty"`
	// CoW dice cómo recibe su disco una instancia creada desde un dorado (ver
	// docs/cow.md). nil = daemon anterior.
	CoW *CoWInfo `json:"cow,omitempty"`
	// Authz dice si el daemon aplica una política de autorización y con qué
	// rol ve a quien pregunta (docs/authz.md). nil = daemon anterior.
	Authz *AuthzInfo `json:"authz,omitempty"`
	// Clone es la sonda de clonado de discos (ver CloneInfo). nil = daemon
	// anterior a "volume-clone".
	Clone *CloneInfo `json:"clone,omitempty"`
	// Tuning son los ajustes EFECTIVOS del daemon que se cambian por entorno
	// (KLING_MAX_MACHINES, KLING_MIN_FREE_DISK_MIB...), con el nombre de su
	// variable como clave: lo que aplica, no lo que se escribió (un valor
	// fuera de rango deja el defecto). Solo a un admin o sin política; nil =
	// daemon anterior.
	Tuning map[string]string `json:"tuning,omitempty"`
	// KernelSHA256 es el sha256 del vmlinux instalado ahora (el que usaría el
	// próximo arranque en frío). Vacío = daemon anterior, o sin kernel.
	KernelSHA256 string `json:"kernel_sha256,omitempty"`
	// KernelMismatch son los dorados y las máquinas congeladas grabados con
	// otro kernel que el instalado (K2). Restaurarlos y descongelarlas sigue
	// funcionando (el kernel del invitado va en su memoria); lo que usaría el
	// nuevo es su siguiente arranque en frío. Solo a un admin o sin política,
	// como Stuck. Vacío = ninguno, o daemon anterior.
	KernelMismatch []KernelMismatch `json:"kernel_mismatch,omitempty"`
	// DiskFreeBytes es el disco libre bajo Root (lo que puede usar quien no es
	// root, statfs Bavail): lo que mira la admisión antes de crear una
	// máquina. Solo a un admin o sin política, como Tuning. 0 = daemon
	// anterior, o no se pudo medir.
	DiskFreeBytes int64 `json:"disk_free_bytes,omitempty"`
}

// KernelMismatch es un dorado o una máquina congelada grabados con un kernel
// distinto del instalado.
type KernelMismatch struct {
	// Kind es "snapshot" (un dorado, meta.json) o "machine" (una congelada,
	// el sello volcado.ok).
	Kind string `json:"kind"`
	Name string `json:"name"`
	// KernelSHA256 es el kernel con el que se grabó.
	KernelSHA256 string `json:"kernel_sha256"`
}

// AuthzInfo es el estado de la autorización del daemon visto por quien llama.
type AuthzInfo struct {
	// Enabled: hay política. Sin ella, quien alcanza el socket manda sobre
	// todo, como siempre.
	Enabled bool `json:"enabled"`
	// Role es el rol de quien llama: "admin" o "tenant:<nombre>". Vacío sin
	// política.
	Role string `json:"role,omitempty"`
	// UID es el usuario que el daemon vio al otro lado del socket (peercred),
	// si lo sabe.
	UID *int `json:"uid,omitempty"`
}

// CoWInfo es el modo de copia de discos en uso (daemon.cow).
type CoWInfo struct {
	// Setting es lo configurado: "auto", "reflink-store" u "off".
	Setting string `json:"setting"`
	// Mode es lo que se hace de verdad: "reflink" (el sistema de ficheros de
	// la raíz comparte bloques), "store" (almacén propio con reflink, XFS o
	// Btrfs),
	// "clonefile" (APFS, macOS) o "copy" (copia completa, dispersa).
	Mode string `json:"mode"`
	// Reason explica por qué es ese modo, sobre todo cuando es "copy".
	Reason string `json:"reason,omitempty"`
	// Pending: el modo es "store" pero el almacén aún no se ha creado ni
	// montado; se crea en el primer save o run -from, y si entonces falla el modo
	// pasa a "copy" con el motivo en Reason.
	Pending bool `json:"pending,omitempty"`
	// Store describe el almacén propio, si existe (aunque el modo sea otro:
	// las instancias viejas siguen en él).
	Store *CoWStore `json:"store,omitempty"`
	// Clones cuenta, desde que arrancó el daemon, cuántas instancias recibieron
	// su overlay de cada forma ("reflink", "store", "clonefile", "copy").
	Clones map[string]int64 `json:"clones,omitempty"`
}

// CoWStore es el estado del almacén propio de discos.
type CoWStore struct {
	Path string `json:"path"`
	// FS es el sistema de ficheros del almacén: "xfs" o "btrfs". Vacío en un
	// daemon anterior (siempre XFS).
	FS      string `json:"fs,omitempty"`
	Mounted bool   `json:"mounted"`
	SizeMiB int64  `json:"size_mib,omitempty"`
	FreeMiB int64  `json:"free_mib,omitempty"`
	// Quota es la cuota por instancia que impone el almacén: "prjquota" (XFS) o
	// "qgroup" (Btrfs). NoQuota lo pone un daemon con el almacén montado y sin
	// cuota (faltan las herramientas o el montaje no la tiene): un daemon
	// anterior no dice nada.
	Quota   string `json:"quota,omitempty"`
	NoQuota bool   `json:"no_quota,omitempty"`
}

// GrowCoWStoreRequest es el cuerpo de POST /cow/store/grow: el tamaño nuevo
// del almacén (SizeMiB) o cuánto añadirle (AddMiB). Uno de los dos.
type GrowCoWStoreRequest struct {
	SizeMiB int64 `json:"size_mib,omitempty"`
	AddMiB  int64 `json:"add_mib,omitempty"`
}

// Has dice si el daemon anuncia la capacidad c.
func (i *Info) Has(c string) bool {
	for _, x := range i.Capabilities {
		if x == c {
			return true
		}
	}
	return false
}

// BuildImageRequest pide al daemon que construya una imagen con un constructor.
//
// La construcción vive en el daemon porque monta un loopback y hace chroot: son
// operaciones de root en el host con KVM, y el CLI corre en otra máquina. El
// daemon no sabe construir nada por sí mismo: ejecuta el constructor de nombre
// Builder, instalado por el administrador en /usr/local/lib/kindling/builders/,
// con esta petición (ver docs/api.md). El del núcleo es "base"; kindling-mcp
// trae "mcp".
type BuildImageRequest struct {
	// Name es el nombre de la imagen: componente de ruta y nombre de servicio.
	Name string `json:"name"`
	// Base es la imagen base sobre la que se construye la capa.
	Base string `json:"base,omitempty"`
	// GrowMB reserva sitio para la capa.
	GrowMB int `json:"grow_mb,omitempty"`
	// Builder es el constructor; Spec, lo que él entiende. El daemon no lo mira.
	Builder string          `json:"builder"`
	Spec    json.RawMessage `json:"spec,omitempty"`
}

// BuildImageResult describe la imagen construida.
type BuildImageResult struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Output string `json:"output,omitempty"`
}

// ImageFileStat es la respuesta de GET /images/{name}/files?path=...&stat=1.
type ImageFileStat struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// PutImageFileRequest pone un fichero dentro de una imagen ya construida.
// Lleva el contenido (ContentB64) o el nombre de un fichero del directorio de
// librerías del daemon (FromHost, relativo a /usr/local/lib/kindling), que es
// donde una extensión deja lo que quiere meter en sus imágenes.
type PutImageFileRequest struct {
	Path       string `json:"path"`
	Mode       string `json:"mode,omitempty"` // octal, "0644" por defecto
	ContentB64 string `json:"content_b64,omitempty"`
	FromHost   string `json:"from_host,omitempty"`
	// Create permite crear el fichero si no existe. Sin él solo se reemplaza,
	// que es lo seguro para poner al día algo que la imagen ya traía.
	Create bool `json:"create,omitempty"`
}

// ImageFileResult cuenta qué pasó al poner un fichero en una imagen.
type ImageFileResult struct {
	Image   string `json:"image"`
	Path    string `json:"path"`
	Updated bool   `json:"updated"`           // se cambió (false = ya era idéntico)
	Skipped bool   `json:"skipped,omitempty"` // no estaba y no se pidió crearlo
	Busy    bool   `json:"busy,omitempty"`    // la imagen está en uso
	Error   string `json:"error,omitempty"`
}

// Error es la respuesta de error de la API. Message es para personas; Code,
// para programas (errorcodes.go). Vacío = daemon anterior a "error-codes".
type Error struct {
	Message string    `json:"message"`
	Code    ErrorCode `json:"code,omitempty"`
}

// GuestRequest pide al daemon que hable con el servidor que corre DENTRO de una
// microVM. El cliente no puede hacerlo por su cuenta: las IP de los invitados
// solo existen en la red del host, así que con transporte SSH un sondeo directo
// se queda esperando hasta agotar el plazo.
type GuestRequest struct {
	Port int `json:"port,omitempty"` // GuestPort (8080) si no se dice otra cosa

	// Path es la ruta dentro del invitado. VACÍO es el comportamiento de v0.4,
	// que se conserva por compatibilidad hasta v0.6: /mcp, con la cabecera
	// Accept de MCP y devolviendo Mcp-Session-Id. Un cliente nuevo pasa siempre
	// la ruta y las cabeceras que quiere; el daemon no añade nada de MCP.
	Path    string            `json:"path,omitempty"`
	Method  string            `json:"method,omitempty"` // POST si no se dice otra cosa
	Body    string            `json:"body,omitempty"`
	Headers map[string]string `json:"headers,omitempty"` // Content-Type es application/json si no se dice

	// ResponseHeaders son las cabeceras de la respuesta del invitado que se
	// devuelven en GuestResponse.Headers. Vacío = solo Content-Type.
	ResponseHeaders []string `json:"response_headers,omitempty"`

	// MaxBodyBytes es el tamaño máximo de la respuesta del invitado. Por
	// encima, la llamada falla (no se trunca). 0 = GuestMaxBody; tope GuestMaxBodyCap.
	MaxBodyBytes int64 `json:"max_body_bytes,omitempty"`

	// WaitMS espera a que el puerto abra antes de mandar nada. Un servidor recién
	// arrancado tarda en escuchar, y sin esto la primera llamada falla siempre.
	WaitMS int `json:"wait_ms,omitempty"`

	// ProbeOnly se conforma con que el puerto abra: no manda ninguna petición.
	// Sirve para separar "no arrancó" de "arrancó y contestó mal", que se
	// diagnostican de forma muy distinta.
	ProbeOnly bool `json:"probe_only,omitempty"`
}

const (
	// GuestMaxBody es el tamaño máximo por defecto de una respuesta del
	// invitado a través del proxy: un invitado que se desmadre no puede agotar
	// la memoria del daemon.
	GuestMaxBody int64 = 8 << 20
	// GuestMaxBodyCap es lo máximo que se puede pedir con MaxBodyBytes.
	GuestMaxBodyCap int64 = 64 << 20
)

// GuestResponse es lo que contestó el invitado, tal cual.
type GuestResponse struct {
	Status  int               `json:"status"`
	Body    string            `json:"body"`
	Headers map[string]string `json:"headers,omitempty"`
}

// VolumeSet devuelve los volúmenes del snapshot, vengan de la lista o de los
// campos sueltos de un snapshot antiguo.
//
// Existe para que el resto del código no tenga que saber de qué época es cada
// snapshot. Los que se congelaron con un solo volumen siguen arrancando.
func (s *Snapshot) VolumeSet() []VolumeAttachment {
	if len(s.Volumes) > 0 {
		return s.Volumes
	}
	if s.Volume == "" && !s.HasVolume {
		return nil
	}
	// Los snapshots de una sola unidad llamaban al disco "volume" a secas.
	return []VolumeAttachment{{Name: s.Volume, Mount: s.VolumeMount,
		ReadOnly: s.VolumeReadOnly, DriveID: LegacyVolumeDriveID}}
}

// VolumeSet devuelve los volúmenes pedidos, normalizando la forma corta.
//
// La forma corta (-volume X -mount Y) es la de un solo volumen y se conserva por
// compatibilidad: peticiones de un CLI de v0.1.0 contra un daemon nuevo. Si se
// dan las dos, manda la lista.
func (r RunRequest) VolumeSet() []VolumeAttachment {
	if len(r.Volumes) > 0 {
		return r.Volumes
	}
	if r.Volume == "" {
		return nil
	}
	return []VolumeAttachment{{Name: r.Volume, Mount: r.VolumeMount, ReadOnly: r.VolumeReadOnly}}
}

// PopulateRequest es una instalación de paquetes DENTRO de una microVM
// desechable, con el volumen montado en escritura.
//
// Existe para no instalar en el anfitrión. Instalar paquetes es ejecutar código
// de terceros, y hacerlo fuera de la frontera que kindling levanta contradice la
// razón de ser del proyecto: con esto, un paquete con sorpresas se lleva por
// delante una máquina que se destruye a continuación.
type PopulateRequest struct {
	Volume string   `json:"volume"`
	Mount  string   `json:"mount,omitempty"`
	Image  string   `json:"image,omitempty"`
	Cmd    []string `json:"cmd"`
	MemMiB int      `json:"mem_mib,omitempty"`
}

// PopulateResult es lo que salió de ahí.
type PopulateResult struct {
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output"`
	Machine  string `json:"machine"`
	UsedMiB  int64  `json:"used_mib"`
}

// ImageRecipe es CÓMO se construyó una imagen.
//
// Se guarda junto a ella porque, si no, una imagen no es reproducible: lo único
// que sobrevive del comando es el /entrypoint de DENTRO, y para leerlo hay que
// montar la imagen. Los paquetes no sobreviven en ninguna parte — hay que
// deducirlos, y deducir mal significa reconstruir algo que no es lo que había.
//
// El caso que lo motivó: actualizar el puente de cuatro servicios exigió sacar
// el comando de cada imagen con `debugfs`, y aun así los paquetes hubo que
// adivinarlos.
type ImageRecipe struct {
	Name     string   `json:"name"`
	Base     string   `json:"base,omitempty"`
	Packages []string `json:"packages,omitempty"`
	NPM      []string `json:"npm,omitempty"`
	PIP      []string `json:"pip,omitempty"`
	Env      []string `json:"env,omitempty"`
	Cmd      []string `json:"cmd"`
	GrowMB   int      `json:"grow_mb,omitempty"`
	Bundle   bool     `json:"bundle,omitempty"`

	// CPUPct es el techo de CPU por defecto de las máquinas de esta imagen
	// (100 = un núcleo), y CPUPctPerVCPU el mismo techo POR vCPU (200 con 2
	// vCPU = 400): el segundo manda si están los dos. Un flag o el snapshot
	// ganan. El 50 % del daemon está pensado para servidores MCP; un sistema
	// entero como Android lo necesita a vCPUs×100 (y en vz el regulador pausa
	// la VM entera).
	CPUPct        int `json:"cpu_pct,omitempty"`
	CPUPctPerVCPU int `json:"cpu_pct_per_vcpu,omitempty"`
	// GuestIPv6Stack deja cargado el módulo IPv6 del kernel del invitado en
	// un arranque en frío (ipv6.disable_ipv6=1 en vez de ipv6.disable=1):
	// sockets AF_INET6 sí, direcciones v6 no, salvo que el invitado las
	// encienda. Para imágenes cuyo software no escucha sin ellos (Android:
	// adbd solo abre [::]:5555). La barrera del host no cambia. Sus dorados
	// quedan con GuestIPv6Off en false. Ver SECURITY.md, "IPv6".
	GuestIPv6Stack bool      `json:"guest_ipv6_stack,omitempty"`
	BuiltAt        time.Time `json:"built_at"`
	KlingVer       string    `json:"kling_version,omitempty"`

	// Builder y Spec son los de la petición cuando la construyó un constructor
	// externo.
	Builder string          `json:"builder,omitempty"`
	Spec    json.RawMessage `json:"spec,omitempty"`
	// Built es lo que el constructor apuntó de lo que construyó (digests de
	// lo descargado, la raíz de dm-verity...): BuildRecipeHints.Built.
	Built json.RawMessage `json:"built,omitempty"`
	// Agent es el agente de invitado que lleva la imagen: lo apunta el
	// constructor al meterlo (versión) y el daemon lo completa con lo que
	// anuncia la primera máquina que arranca de ella (capacidades). Vacío en
	// las imágenes de antes; ahí vale KlingVer, la versión que la construyó.
	Agent *GuestAgent `json:"agent,omitempty"`
}

// BuildRecipeHints es lo que un constructor puede dejar en recipe.json de su
// directorio de trabajo para que el daemon lo lleve a la receta de la imagen
// (el resto de la receta lo sigue escribiendo el daemon). Sin el fichero, la
// receta es la de siempre.
type BuildRecipeHints struct {
	// Base es la base de la capa cuando la eligió o la hizo el constructor
	// (la petición no traía una, o trae el nombre que le dio).
	Base string `json:"base,omitempty"`
	// Los techos de CPU y la pila IPv6 del invitado, como en ImageRecipe.
	CPUPct         int  `json:"cpu_pct,omitempty"`
	CPUPctPerVCPU  int  `json:"cpu_pct_per_vcpu,omitempty"`
	GuestIPv6Stack bool `json:"guest_ipv6_stack,omitempty"`
	// Built va tal cual a ImageRecipe.Built.
	Built json.RawMessage `json:"built,omitempty"`
	// Agent, el agente que el constructor metió en la imagen, si lo sabe:
	// va a ImageRecipe.Agent.
	Agent *GuestAgent `json:"agent,omitempty"`
}

// StatusError es un error de la API que conserva el código HTTP.
//
// Existe porque quien llama a veces necesita distinguir QUÉ clase de negativa
// recibió, no solo leer un texto. El caso que lo motivó: el gateway tiene que
// saber que un arranque falló por falta de memoria —y no por otra cosa— para
// poder hacer sitio congelando otra instancia y reintentar. Comparar cadenas
// para eso es frágil: el día que alguien reescriba el mensaje, el gateway deja
// de hacer sitio y nadie relaciona una cosa con la otra.
//
// ErrorCode es el código estable del cuerpo (Error.Code); vacío si el daemon
// es anterior a "error-codes". Las Is* lo miran antes que el texto.
type StatusError struct {
	Code      int
	Message   string
	ErrorCode ErrorCode
}

func (e *StatusError) Error() string { return e.Message }

// ResizeRequest cambia la memoria de una máquina en caliente, dentro de su
// techo (MemMaxMiB).
type ResizeRequest struct {
	MemMiB int `json:"mem_mib"`
}

// SqueezeResult informa de un apretón de globo: cuánta RAM se devolvió al host
// sin congelar la microVM. ReclaimedMiB y RSSMiB son 0 en un host sin /proc
// (macOS de desarrollo); GuestFreeMiB sale de las estadísticas del propio globo.
type SqueezeResult struct {
	ID           string `json:"id"`
	ReclaimedMiB int    `json:"reclaimed_mib"`  // caída medida del RSS del proceso firecracker
	GuestFreeMiB int    `json:"guest_free_mib"` // memoria libre que reportaba el invitado
	RSSMiB       int    `json:"rss_mib"`        // RSS del proceso tras apretar
}

// StatusMachineLimit es la negativa por haber llegado al tope de máquinas del
// daemon. 409 y no 507: no es falta de memoria, y confundirlos hace que quien
// escala intente hacer sitio congelando —que no sube el contador— en vez de
// retirar máquinas o subir el tope.
const StatusMachineLimit = 409

// IsMachineLimit dice si un error es la negativa por el tope de máquinas.
func IsMachineLimit(err error) bool {
	return esCodigo(err, StatusMachineLimit, CodeMachineLimit, machineLimitMark)
}

// machineLimitMark marca los errores de tope de máquinas para poder
// reconocerlos sin code (un daemon anterior a "error-codes", o un error del
// manager antes de salir por el API): 409 lo usan más cosas.
const machineLimitMark = "machine limit"

// StatusTenantQuota es la negativa por la cuota de un inquilino (la de la
// política de autorización, docs/authz.md). 429 y no 403: no es que no pueda
// hacerlo, es que ya ocupa lo que se le dio, y se resuelve liberando (parar o
// borrar lo suyo) sin tocar permisos. Tampoco 507 ni 409: quien escala
// respondería congelando o retirando máquinas de otros, y lo que sobra aquí
// es suyo.
const StatusTenantQuota = 429

// IsTenantQuota dice si un error es la negativa por la cuota de un inquilino.
func IsTenantQuota(err error) bool {
	return esCodigo(err, StatusTenantQuota, CodeTenantQuota, TenantQuotaMark)
}

// TenantQuotaMark marca los errores de cuota de inquilino: 429 lo usan más
// cosas (el gateway, el frontal).
const TenantQuotaMark = "quota exceeded"

// StatusDiskFull es la negativa por quedar poco disco en el anfitrión. 503 y no
// 507: quien recibe un 507 congela instancias para hacer sitio, y congelar
// escribe en disco justo lo que falta.
const StatusDiskFull = 503

// IsDiskFull dice si un error es la negativa por disco casi lleno.
func IsDiskFull(err error) bool {
	return esCodigo(err, StatusDiskFull, CodeDiskFull, diskFullMark)
}

// diskFullMark marca los errores de disco lleno: 503 lo usan más cosas.
const diskFullMark = "of disk left under"

// StatusInsufficientMemory es la negativa por falta de memoria en el anfitrión.
// 507 es "Insufficient Storage", que es lo más cerca que hay en HTTP.
const StatusInsufficientMemory = 507

// IsInsufficientMemory dice si un error es una negativa por falta de memoria.
func IsInsufficientMemory(err error) bool {
	return esCodigo(err, StatusInsufficientMemory, CodeInsufficientMemory, "")
}

// CredentialSpec es una credencial para el proxy de credenciales: la clave real
// (Secret) se queda en el daemon; el invitado recibe en la variable Env un
// marcador que el proxy cambia por la clave solo en peticiones a Domain.
//
// Allow, opcional, acota además QUÉ peticiones a Domain llevan la clave:
// entradas "MÉTODO /ruta" ("GET /v1/balance", "POST /v1/files/**"; * es un
// segmento, ** al final es cualquier resto). Vacío es todas. Una petición que
// ninguna credencial del dominio permite recibe 403 sin salir del host. Al
// rotar (misma Env) se sustituye junto con la clave: hay que repetirlo.
//
// Type "postgres" es una credencial de base de datos (ver pkg/credproxy,
// postgres.go): Secret es la contraseña del rol User en el servidor
// Domain:Port (5432 por defecto), el invitado recibe el marcador como
// contraseña (PGPASSWORD) y el proxy sale siempre por TLS verificado contra
// Domain, con las raíces del sistema más CAPEM si se da. Database, si se da,
// es la única base a la que se deja conectar y es obligatoria salvo con
// AnyDatabase (cualquier base con CONNECT para el rol). Allow no vale para Postgres. Al
// rotar, como Allow, todos estos campos se sustituyen con la clave.
//
// Type "mysql" (pkg/credproxy, mysql.go) es lo mismo para MySQL/MariaDB
// (puerto 3306 por defecto, MYSQL_PWD), con los mismos campos salvo
// UpstreamMachine. En MySQL, Database es la base con la que arranca la
// sesión, no una frontera: lo que acota es el GRANT del usuario. Ver
// docs/mysql.md.
//
// Type "sigv4" (pkg/credproxy, sigv4.go) es una clave de S3 o compatible
// (R2, GCS en modo S3, MinIO, Garage): el invitado firma con el marcador como
// access key id y el proxy descarta esa firma y firma de nuevo con
// AccessKeyID y Secret (la secret key), en Region y Service ("s3" por
// defecto). Solo admite además Allow. Ver docs/s3-sigv4.md.
type CredentialSpec struct {
	Domain string   `json:"domain"`
	Env    string   `json:"env"`
	Secret string   `json:"secret"`
	Allow  []string `json:"allow,omitempty"`
	// Headers, Query y Body (solo HTTP): dónde se cambia el marcador por la
	// clave. Por defecto solo en Authorization y X-Api-Key; Headers añade
	// cabeceras, Query la query (?key=) y Body el cuerpo. Body es inseguro
	// frente a un proveedor que refleje lo que recibe (un LLM puede devolver
	// la clave en base64): ver SECURITY.md.
	Headers  []string `json:"headers,omitempty"`
	Query    bool     `json:"query,omitempty"`
	Body     bool     `json:"body,omitempty"`
	Type     string   `json:"type,omitempty"`
	Port     int      `json:"port,omitempty"`
	User     string   `json:"user,omitempty"`
	Database string   `json:"database,omitempty"`
	// AnyDatabase (Postgres y MySQL) deja entrar en cualquier base del
	// servidor; sin él, Database es obligatoria.
	AnyDatabase bool   `json:"any_database,omitempty"`
	CAPEM       string `json:"ca_pem,omitempty"`
	// Upstream, UpstreamTLS y TLSServerName (Postgres, MySQL y HTTP) fijan a dónde
	// marca el proxy en vez de Domain:Port ("host:puerto"; loopback y LAN
	// permitidos, metadatos y la red interna de kindling nunca), si el TLS
	// hacia él se verifica ("" o "verify-full") o se apaga ("disable": solo
	// con Upstream y SCRAM-SHA-256), y contra qué nombre se verifica el
	// certificado (Domain por defecto). Ver docs/postgres.md.
	//
	// En HTTP (type "" o "http") Upstream fija a dónde marca el proxy en vez
	// de https://Domain, con los mismos vetos; exige Allow, "disable" solo
	// hacia el loopback del host (IP o localhost), y ca_pem y
	// tls_server_name solo valen con él. Todas las HTTP de un dominio van al
	// mismo upstream. Ver SECURITY.md, punto 7.
	Upstream      string `json:"upstream,omitempty"`
	UpstreamTLS   string `json:"upstream_tls,omitempty"`
	TLSServerName string `json:"tls_server_name,omitempty"`
	// UpstreamMachine (solo Postgres, solo credenciales de máquina, solo
	// Linux) es el ID exacto de una copia de `kling db` a la que marca el
	// proxy: el modelo A de docs/db.md. Es un ID, nunca una dirección; el
	// daemon resuelve la dirección en cada conexión y solo si la copia sigue
	// corriendo, lista y del mismo dueño (UpstreamOwner, que debe coincidir
	// con kling.db.owner de la copia y del agente). Exige upstream_tls
	// "disable" y database, y excluye upstream.
	UpstreamMachine string `json:"upstream_machine,omitempty"`
	UpstreamOwner   string `json:"upstream_owner,omitempty"`
	// AccessKeyID, Region y Service (solo sigv4): el access key id real, y la
	// región y el servicio con los que firma el proxy. Una clave temporal de
	// STS (ASIA…) se rechaza: necesitaría un session token que no hay.
	AccessKeyID string `json:"access_key_id,omitempty"`
	Region      string `json:"region,omitempty"`
	Service     string `json:"service,omitempty"`
}

// CredentialsRequest es el cuerpo de POST /machines/{ref}/credentials y de
// PUT /snapshots/{name}/credentials. Las credenciales se FUSIONAN por Env con
// las que ya hubiera (repetir una Env con otra clave la rota). Clear, solo para
// snapshots, borra todas las de la plantilla.
type CredentialsRequest struct {
	Credentials []CredentialSpec `json:"credentials"`
	Clear       bool             `json:"clear,omitempty"`
}

// CredAuditRecord es una línea del registro de auditoría del proxy de
// credenciales de una máquina (GET /machines/{ref}/credaudit, NDJSON). Es el
// mismo formato que escribe pkg/credproxy en machines/<id>/credaudit.jsonl.
// No lleva nunca la clave, el marcador, cabeceras, cuerpos ni la query: Path
// va con ":cred" y ":tok" donde había algo que no debe verse, y Query solo
// dice si la petición la llevaba.
//
// Kind es "http" para el proxy HTTP, "postgres" para el de Postgres, "link"
// para una conexión por una arista link de un grafo (Host es <nodo>.graph:P y
// Upstream la máquina a la que llegó) y "dropped" para una línea que solo
// lleva la cuenta de registros descartados (Dropped). User, Database y Auth son para
// proxies de otros protocolos. Reason vacío es que la petición llegó al
// proveedor y su respuesta entera al invitado; Denied, que la rechazó la
// política (sin credencial, Allow, ruta ambigua o proxy inactivo).
type CredAuditRecord struct {
	TS          time.Time `json:"ts"`
	Kind        string    `json:"kind"`
	Method      string    `json:"method,omitempty"`
	Host        string    `json:"host,omitempty"`
	Path        string    `json:"path,omitempty"`
	Query       bool      `json:"query,omitempty"`
	Status      int       `json:"status,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	Denied      bool      `json:"denied,omitempty"`
	Creds       []string  `json:"creds,omitempty"`
	User        string    `json:"user,omitempty"`
	Database    string    `json:"database,omitempty"`
	Auth        string    `json:"auth,omitempty"`
	AnyDatabase bool      `json:"any_database,omitempty"`
	Upstream    string    `json:"upstream,omitempty"`
	ReqBytes    int64     `json:"req_bytes"`
	RespBytes   int64     `json:"resp_bytes"`
	MS          int64     `json:"ms"`
	Dropped     uint64    `json:"dropped,omitempty"`
	// Rotated: de Dropped, los que se cayeron de la generación más antigua
	// al rotar el registro.
	Rotated uint64 `json:"rotated,omitempty"`
}

// CredAuditQuery filtra GET /machines/{ref}/credaudit. Tail son las últimas N
// líneas tras filtrar (0 = todas las que el daemon lee, hasta 4 MiB); Denied,
// solo las denegadas; Since, solo desde ese instante (cero = sin límite).
type CredAuditQuery struct {
	Tail   int
	Denied bool
	Since  time.Time
}
