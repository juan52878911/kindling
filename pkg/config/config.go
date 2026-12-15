// Package config guarda la configuración persistente del CLI.
//
// JSON y no YAML a propósito: kindling no tiene dependencias externas y añadir
// uno solo por el formato del fichero de configuración no compensa.
//
// El fichero vive en ~/.config/kling/config.json (o $KLING_CONFIG).
package config

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/juan52878911/kindling/internal/durable"
	"github.com/juan52878911/kindling/internal/esquema"
)

// Version es la versión del formato de config.json (ver internal/esquema).
//
//	0: sin campo (hasta v0.20).
//	1: con "schema": 1. Solo añade el campo: un kling anterior lo lee igual.
//
// A diferencia de state.json, una config de un kling más nuevo SÍ se lee (lo
// que este binario conoce): sin ella el CLI no sabría a qué daemon hablar, ni
// podría hacer el `kling upgrade` que lo arregla. Lo que no hace es
// escribirla (Save devuelve el error): perdería lo que no conoce.
const Version = 1

// Config es el contenido del fichero.
type Config struct {
	// CurrentContext es el contexto activo. Vacío = socket local.
	CurrentContext string `json:"current_context,omitempty"`

	// Contexts son daemons con nombre, como los de docker.
	Contexts map[string]*Context `json:"contexts,omitempty"`

	// Defaults evita repetir las mismas opciones en cada `kling run`.
	Defaults Defaults `json:"defaults"`

	// Gateway configura `kling gateway` sin flags.
	Gateway Gateway `json:"gateway"`

	// Daemon configura el daemon LOCAL (`kling daemon`), el que corre con este
	// mismo usuario. En Linux el daemon suele correr como root y leer la
	// configuración de root, no la de quien usa el CLI.
	Daemon Daemon `json:"daemon,omitempty"`

	// Extensions guarda la configuración que declaran las extensiones de kling:
	// extensions.<extensión>.<clave> = valor. El núcleo no sabe qué significa;
	// solo lo convierte al tipo que declara el manifiesto al escribirlo.
	Extensions map[string]map[string]json.RawMessage `json:"extensions,omitempty"`

	// Plugins decide qué extensiones se usan. Va aparte de Extensions porque
	// no es configuración de una extensión, sino del núcleo sobre ellas.
	Plugins Plugins `json:"plugins,omitempty"`

	path string
	// desconocidas son las claves del fichero que este binario no conoce
	// (las de un kling más nuevo, o puestas a mano): Save las vuelve a
	// escribir tal cual. Antes se perdían en el primer `kling config set`.
	desconocidas map[string]json.RawMessage
}

// Plugins es la sección plugins.* de la configuración.
type Plugins struct {
	// Disabled son extensiones apagadas: se listan pero no reciben comandos
	// ni ganchos. Vale también para las incorporadas, que no se pueden
	// desinstalar y por eso necesitan otra forma de quitarlas de en medio.
	Disabled []string `json:"disabled,omitempty"`
}

// PluginDisabled dice si la extensión name está desactivada.
func (c *Config) PluginDisabled(name string) bool {
	for _, d := range c.Plugins.Disabled {
		if d == name {
			return true
		}
	}
	return false
}

// SetPluginDisabled activa o desactiva la extensión name y dice si cambió
// algo. No guarda: eso lo hace Save, para que quien llama decida.
func (c *Config) SetPluginDisabled(name string, disabled bool) bool {
	if c.PluginDisabled(name) == disabled {
		return false
	}
	if disabled {
		c.Plugins.Disabled = append(c.Plugins.Disabled, name)
		sort.Strings(c.Plugins.Disabled)
		return true
	}
	out := c.Plugins.Disabled[:0]
	for _, d := range c.Plugins.Disabled {
		if d != name {
			out = append(out, d)
		}
	}
	c.Plugins.Disabled = out
	if len(out) == 0 {
		c.Plugins.Disabled = nil
	}
	return true
}

type Context struct {
	Host        string `json:"host"`
	Description string `json:"description,omitempty"`
}

type Defaults struct {
	Image  string `json:"image,omitempty"`
	Egress string `json:"egress,omitempty"`
	MemMiB int    `json:"mem_mib,omitempty"`
	VCPUs  int    `json:"vcpus,omitempty"`
	CPUPct int    `json:"cpu_pct,omitempty"`
	TTL    int    `json:"ttl_seconds,omitempty"`
}

// Daemon es la sección daemon.* de la configuración.
type Daemon struct {
	// VMM es el backend con el que el daemon arranca las microVMs:
	// "firecracker" (Linux con KVM), "vz" (macOS en Apple Silicon, con
	// kling-vz), "hv" (lo mismo con kling-hv) o "auto" (macOS: hv si este Mac
	// lo admite, si no vz; se decide al arrancar el daemon). Vacío = el de la
	// plataforma (ver DefaultVMM). KLING_VMM lo sustituye sin tocar el fichero.
	VMM string `json:"vmm,omitempty"`

	// ShareRoots son los directorios del host bajo los que se pueden compartir
	// carpetas EN VIVO (kling run -share SRC:DST:ro|rw). Vacío = ninguno: las
	// carpetas vivas se rechazan. KLING_SHARE_ROOTS (separada por comas) lo
	// sustituye sin tocar el fichero. Ver docs/compartir.md.
	ShareRoots []string `json:"share_roots,omitempty"`

	// ShareCopyMaxMiB acota el contenido de una carpeta en modo copy. 0 = 1024.
	ShareCopyMaxMiB int `json:"share_copy_max_mib,omitempty"`

	// Cuota de cada carpeta rw, contada como crecimiento neto en cada arranque
	// de la máquina (docs/compartir.md). 0 = el valor por defecto; -1 = sin
	// tope. ShareMaxMiB: bytes (32768 = 32 GiB); ShareMaxFiles: entradas nuevas
	// (1 000 000); ShareMinFreeMiB: lo que tiene que quedar libre en el disco
	// del host (1024). KLING_SHARE_MAX_MIB, KLING_SHARE_MAX_FILES y
	// KLING_SHARE_MIN_FREE_MIB los sustituyen sin tocar el fichero.
	ShareMaxMiB     int `json:"share_max_mib,omitempty"`
	ShareMaxFiles   int `json:"share_max_files,omitempty"`
	ShareMinFreeMiB int `json:"share_min_free_mib,omitempty"`

	// CoW decide cómo recibe una instancia creada desde un dorado (run -from,
	// fork) su copia del overlay: "auto" (vacío), "reflink-store" u "off". Ver
	// docs/cow.md. KLING_COW lo sustituye sin tocar el fichero. Se lee al
	// arrancar el daemon.
	CoW string `json:"cow,omitempty"`

	// CoWStoreGiB es el tamaño del almacén propio (reflink-store) cuando se crea.
	// 0 = una cuarta parte del disco libre, con un máximo de 16 GiB. Se reserva
	// entero al crearlo (sin sobreasignar). KLING_COW_STORE_GIB lo sustituye.
	CoWStoreGiB int `json:"cow_store_gib,omitempty"`

	// CredAuditMiB y CredAuditGenerations son el tamaño de cada fichero del
	// registro de auditoría del proxy de credenciales y cuántos rotados se
	// guardan por máquina. 0 = 4 MiB y 3 (~80 000 peticiones antes de que la
	// más antigua se caiga, y se cuenta en dropped). KLING_CREDAUDIT
	// ("MIB:GENERACIONES") lo sustituye. Se lee al arrancar el daemon.
	CredAuditMiB         int `json:"credaudit_max_mib,omitempty"`
	CredAuditGenerations int `json:"credaudit_generations,omitempty"`

	// BuildCacheMaxGiB y BuildCacheMaxDays acotan las cachés de blobs del
	// constructor oci sin root (la suya y la verificada por el daemon): lo
	// que lleva más días sin usarse se borra, y si entre las dos pasan del
	// tope, lo más viejo. 0 = 20 GiB y 30 días. KLING_BUILD_CACHE_MAX_GIB y
	// KLING_BUILD_CACHE_MAX_DAYS los sustituyen. Se leen en cada
	// construcción. Ver docs/imagenes.md.
	BuildCacheMaxGiB  int `json:"build_cache_max_gib,omitempty"`
	BuildCacheMaxDays int `json:"build_cache_max_days,omitempty"`

	// BatteryMode decide el modo batería (macOS): "auto" (vacío: cuando el
	// Mac va con batería), "on" (siempre) u "off" (nunca). En batería el
	// daemon pausa las máquinas ociosas, les baja la QoS y espacia sus
	// vigilantes. KLING_BATTERY_MODE lo sustituye. Ver docs/mac.md.
	BatteryMode string `json:"battery_mode,omitempty"`

	// BatteryPauseAfter son los segundos de inactividad tras los que el modo
	// batería pausa una máquina. 0 = 60; -1 = no pausar nunca (solo QoS y
	// vigilantes). KLING_BATTERY_PAUSE_AFTER lo sustituye.
	BatteryPauseAfter int `json:"battery_pause_after_seconds,omitempty"`

	// MemoryPressure decide si el daemon reacciona a la presión de memoria
	// del host: "auto" (vacío: donde el host la publica, macOS con
	// kern.memorystatus_vm_pressure_level y Linux con PSI) u "off". Con
	// presión aprieta los globos de las máquinas ociosas y, si es crítica,
	// las congela, antes de que jetsam (o el OOM killer) mate VMMs.
	// KLING_MEMORY_PRESSURE lo sustituye. Ver docs/mac.md.
	MemoryPressure string `json:"memory_pressure,omitempty"`

	// IdleReclaim devuelve al host la RAM de las máquinas que llevan un rato
	// quietas, sin pararlas: "auto" (vacío: la caché de página del invitado, y
	// el resto a la swap del host solo si es zram, que no llega a disco), "on"
	// (a la swap que haya) u "off". KLING_IDLE_RECLAIM lo sustituye. Ver
	// docs/densidad-zram.md.
	IdleReclaim string `json:"idle_reclaim,omitempty"`

	// NetMiBps es el caudal de red por microVM (MiB/s en cada sentido) cuando
	// la petición no pide otro. 0 = 16. KLING_NET_MIBPS lo sustituye. Se lee
	// en cada arranque en frío; en macOS no se aplica.
	NetMiBps int `json:"net_mibps,omitempty"`
	// IdleFreeze es daemon.idle_freeze: una máquina con puertos publicados
	// (kling run -p, compose up) que lleva este plazo sin conexiones se
	// congela, y la siguiente la despierta. Una duración de Go ("10m",
	// "90s"); "0" = nunca; vacío = 10m en macOS y nunca en Linux.
	// KLING_IDLE_FREEZE lo sustituye. Ver docs/desarrollo-local.md.
	IdleFreeze string `json:"idle_freeze,omitempty"`

	// RequireSigned es daemon.require_signed: "on" (vacío) u "off". Con on,
	// el daemon no restaura una plantilla sin firma, ni una con la firma v1
	// cuando ya migró las suyas a la v2 (docs/actualizar.md). Off acepta las
	// dos, como antes de v1.0. KLING_REQUIRE_SIGNED (1/0) lo sustituye. Se
	// lee al arrancar el daemon.
	RequireSigned string `json:"require_signed,omitempty"`

	// RequireE2fsJail es daemon.require_e2fs_jail: "off" (vacío) u "on". Con
	// on, e2fsck, resize2fs y debugfs no corren sin su jaula entera (en
	// Linux, chroot con el daemon como root; en macOS, sandbox-exec): la
	// orden falla en vez de seguir con menos encierro. Se lee al arrancar el
	// daemon. Ver SECURITY.md.
	RequireE2fsJail string `json:"require_e2fs_jail,omitempty"`
}

// ValidateRequireSigned comprueba daemon.require_signed.
func ValidateRequireSigned(v string) error {
	return validarOnOff("daemon.require_signed", v)
}

// ValidateRequireE2fsJail comprueba daemon.require_e2fs_jail.
func ValidateRequireE2fsJail(v string) error {
	return validarOnOff("daemon.require_e2fs_jail", v)
}

func validarOnOff(clave, v string) error {
	switch v {
	case "", "on", "off":
		return nil
	}
	return fmt.Errorf("%s must be on or off, not %q", clave, v)
}

// ParseIdleFreeze interpreta daemon.idle_freeze ("0" o una duración de Go de
// al menos un minuto). Vacío es el valor por defecto de goos.
func ParseIdleFreeze(v, goos string) (time.Duration, error) {
	switch v {
	case "":
		if goos == "darwin" {
			return 10 * time.Minute, nil
		}
		return 0, nil
	case "0", "never", "off":
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < time.Minute {
		return 0, fmt.Errorf("daemon.idle_freeze must be 0 (never) or a duration of at least 1m like 10m or 1h, not %q", v)
	}
	return d, nil
}

// MaxNetMiBps es el tope de daemon.net_mibps y de RunRequest.NetMiBps: por
// encima, el limitador ya no protege a las vecinas de nada.
const MaxNetMiBps = 10240

// Modos de daemon.battery_mode.
const (
	BatteryAuto = "auto"
	BatteryOn   = "on"
	BatteryOff  = "off"
)

// ValidateBatteryMode dice si v es un valor válido de daemon.battery_mode
// (vacío = auto).
func ValidateBatteryMode(v string) error {
	switch v {
	case "", BatteryAuto, BatteryOn, BatteryOff:
		return nil
	}
	return fmt.Errorf("daemon.battery_mode must be %q, %q or %q, not %q", BatteryAuto, BatteryOn, BatteryOff, v)
}

// Modos de daemon.idle_reclaim.
const (
	IdleReclaimAuto = "auto"
	IdleReclaimOn   = "on"
	IdleReclaimOff  = "off"
)

// ValidateIdleReclaim dice si v es un valor válido de daemon.idle_reclaim
// (vacío = auto).
func ValidateIdleReclaim(v string) error {
	switch v {
	case "", IdleReclaimAuto, IdleReclaimOn, IdleReclaimOff:
		return nil
	}
	return fmt.Errorf("daemon.idle_reclaim must be %q, %q or %q, not %q", IdleReclaimAuto, IdleReclaimOn, IdleReclaimOff, v)
}

// Modos de daemon.memory_pressure.
const (
	MemoryPressureAuto = "auto"
	MemoryPressureOff  = "off"
)

// ValidateMemoryPressure dice si v es un valor válido de
// daemon.memory_pressure (vacío = auto).
func ValidateMemoryPressure(v string) error {
	switch v {
	case "", MemoryPressureAuto, MemoryPressureOff:
		return nil
	}
	return fmt.Errorf("daemon.memory_pressure must be %q or %q, not %q", MemoryPressureAuto, MemoryPressureOff, v)
}

// Modos de daemon.cow.
const (
	CoWAuto  = "auto"
	CoWStore = "reflink-store"
	CoWOff   = "off"
)

// ValidateCoW dice si v es un valor válido de daemon.cow (vacío = auto).
func ValidateCoW(v string) error {
	switch v {
	case "", CoWAuto, CoWStore, CoWOff:
		return nil
	}
	return fmt.Errorf("daemon.cow must be %q, %q or %q, not %q", CoWAuto, CoWStore, CoWOff, v)
}

// Backends de microVM que entiende el daemon.
const (
	VMMFirecracker = "firecracker"
	VMMVZ          = "vz"
	// VMMHV es kling-hv: Hypervisor.framework con la RAM en un fichero
	// mapeado (restaurar no copia la memoria). Mismo contrato que vz.
	VMMHV = "hv"
	// VMMAuto es la elección del daemon de macOS al arrancar: hv si el macOS,
	// kling-hv y su sonda lo permiten; si no, vz (docs/mac.md).
	VMMAuto = "auto"
)

// DefaultVMM es el backend de la plataforma: auto en macOS (hv o vz, lo
// decide el daemon), firecracker en el resto.
func DefaultVMM(goos string) string {
	if goos == "darwin" {
		return VMMAuto
	}
	return VMMFirecracker
}

// ValidateVMM dice si el backend name puede correr en goos/goarch. Es una
// elección del usuario, pero no cualquiera vale: Firecracker es KVM y KVM es
// Linux; kling-vz es Virtualization.framework y kling-hv Hypervisor.framework,
// los dos en Apple Silicon.
func ValidateVMM(name, goos, goarch string) error {
	switch name {
	case VMMFirecracker:
		if goos != "linux" {
			return fmt.Errorf("vmm %q needs Linux with KVM, and this is %s/%s: use %q here (or point the CLI at a Linux host with `kling context add`)",
				name, goos, goarch, DefaultVMM(goos))
		}
	case VMMVZ, VMMHV, VMMAuto:
		if goos != "darwin" || goarch != "arm64" {
			return fmt.Errorf("vmm %q needs macOS on Apple Silicon (darwin/arm64), and this is %s/%s", name, goos, goarch)
		}
	default:
		return fmt.Errorf("unknown vmm %q: use %q, %q, %q or %q (if a newer kling wrote it, update kling)", name, VMMFirecracker, VMMVZ, VMMHV, VMMAuto)

	}
	return nil
}

type Gateway struct {
	Listen string `json:"listen,omitempty"`
	Idle   string `json:"idle,omitempty"`

	// URL es la dirección por la que los AGENTES alcanzan el gateway, que no
	// tiene por qué ser la de escucha: el gateway puede escuchar en 0.0.0.0 y
	// los clientes llegar por la IP de la LAN.
	URL string `json:"url,omitempty"`

	// Token es el secreto que exige el gateway en Authorization: Bearer.
	//
	// En el host del gateway lo genera él solo la primera vez. En la máquina
	// donde corre el CLI hay que ponerlo a mano, porque son dos ficheros de
	// configuración distintos: `connect` lo necesita para comprobar que el
	// endpoint responde y para escribirlo en la configuración del agente.
	Token string `json:"token,omitempty"`

	// Tokens son tokens con nombre y cuotas, ADEMÁS del Token único de arriba.
	//
	// Retrocompatible a propósito: si esta lista está vacía, el gateway se
	// comporta exactamente como siempre con el Token único como tenant "default"
	// y sin límites. En cuanto hay tokens con nombre, cada uno lleva sus cuotas.
	Tokens []TokenLimit `json:"tokens,omitempty"`
}

// TokenLimit es un token con nombre y sus cuotas, para repartir el gateway entre
// varios clientes (tenants).
//
// OJO: las cuotas NO son una frontera de seguridad. Todas las microVMs comparten
// el mismo daemon y el mismo bridge de red, así que un tenant puede alcanzar lo
// de otro por debajo del gateway. Existen para OTRA cosa: reparto justo y
// contención de accidentes (un cliente en bucle que abre mil conexiones no debe
// dejar sin memoria ni sin servicio a los demás). Quien necesite aislamiento
// fuerte necesita daemons separados, no cuotas.
type TokenLimit struct {
	Name  string `json:"name"`
	Token string `json:"token"`
	// MaxInstances es el máximo de instancias despiertas atribuibles al tenant.
	// 0 = sin límite.
	MaxInstances int `json:"max_instances,omitempty"`
	// MaxInflight es el máximo de peticiones en vuelo simultáneas del tenant.
	// 0 = sin límite.
	MaxInflight int `json:"max_inflight,omitempty"`
}

// Path devuelve la ruta del fichero de configuración.
//
// Siempre ~/.config/kling, también en macOS. os.UserConfigDir() devolvería ahí
// "~/Library/Application Support", que es lo correcto para apps de escritorio
// pero sorprendente para una herramienta de terminal: nadie va a buscar la
// configuración de un CLI dentro de Library.
func Path() string {
	if p := os.Getenv("KLING_CONFIG"); p != "" {
		return p
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			// Sin $HOME —un servicio de systemd sin User=, como el daemon—, el
			// directorio del usuario sale de la base de usuarios. Sin esto el
			// daemon leía .kling/config.json relativo a "/" y no veía lo que
			// `sudo kling config set` acababa de escribir en /root/.config.
			u, uerr := user.Current()
			if uerr != nil || u.HomeDir == "" {
				return filepath.Join(".kling", "config.json")
			}
			home = u.HomeDir
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "kling", "config.json")
}

// Avisos recibe lo que Load acepta con reparos (un fichero con tokens que
// otros pueden leer); nil = os.Stderr. Los tests lo cambian.
var Avisos io.Writer

var avisados sync.Map

// Load lee la configuración. Un fichero ausente no es un error: se devuelve una
// configuración vacía y utilizable.
func Load() (*Config, error) {
	p := Path()
	c := &Config{path: p, Contexts: map[string]*Context{}}

	b, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	c.path = p
	avisarSiTokensLegibles(p, c)
	c.desconocidas = clavesDesconocidas(b, reflect.TypeOf(Config{}))
	if c.Contexts == nil {
		c.Contexts = map[string]*Context{}
	}
	liftLegacyMemory(c, b)
	return c, nil
}

// avisarSiTokensLegibles avisa si p lleva tokens del gateway y otros pueden
// leerlo, como `kling ai` con su registro (allí es un error: el gateway de IA
// arranca con él; aquí basta un aviso para no dejar sin CLI a nadie). Save
// escribe 0600, pero un fichero editado o copiado a mano puede no serlo.
func avisarSiTokensLegibles(p string, c *Config) {
	if c.Gateway.Token == "" && len(c.Gateway.Tokens) == 0 {
		return
	}
	st, err := os.Stat(p)
	if err != nil || st.Mode().Perm()&0o077 == 0 {
		return
	}
	// Una vez por fichero y modo: el CLI carga la configuración varias veces
	// en una misma orden.
	if _, ya := avisados.LoadOrStore(fmt.Sprintf("%s %v", p, st.Mode().Perm()), true); ya {
		return
	}
	w := Avisos
	if w == nil {
		w = os.Stderr
	}
	fmt.Fprintf(w, "warning: %s holds gateway tokens and is readable by others (%v): chmod 600 it\n", p, st.Mode().Perm())
}

// legacyMemory es la sección "memory" de v0.5 y anteriores. Era de kindling-mcp
// (la memoria de uso del gateway): Load la eleva una vez a extensions.mcp, y como
// Config ya no la tiene, el siguiente Save no la vuelve a escribir.
type legacyMemory struct {
	Enabled bool   `json:"enabled"`
	Service string `json:"service,omitempty"`
}

func liftLegacyMemory(c *Config, raw []byte) {
	var old struct {
		Memory *legacyMemory `json:"memory"`
	}
	if json.Unmarshal(raw, &old) != nil || old.Memory == nil {
		return
	}
	if _, ok := c.Extensions["mcp"]["memory.enabled"]; ok {
		return // ya elevada: manda lo nuevo
	}
	if !old.Memory.Enabled && old.Memory.Service == "" {
		return
	}
	_ = c.SetExtension("mcp", "memory.enabled", "bool", strconv.FormatBool(old.Memory.Enabled))
	if old.Memory.Service != "" {
		_ = c.SetExtension("mcp", "memory.service", "string", old.Memory.Service)
	}
}

// Save escribe la configuración de forma atómica, con su versión y con las
// claves que este binario no conoce tal como estaban.
func (c *Config) Save() error {
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(struct {
		Schema int `json:"schema"`
		*Config
	}{Version, c}, "", "  ")
	if err != nil {
		return err
	}
	if len(c.desconocidas) > 0 {
		if b, err = mezclarDesconocidas(b, c.desconocidas); err != nil {
			return err
		}
	}
	b = append(b, '\n')
	// La copia de la versión anterior (config.json.v0.bak) antes de migrarla,
	// y nada encima de una de un kling más nuevo.
	if err := esquema.PrepararEscritura(c.path, Version, Version); err != nil {
		return err
	}
	// Durable: aqui vive el endpoint del daemon y el token del gateway, que los
	// pone una persona. Perderlos en un corte no se arregla solo — hay que
	// volver a configurarlos a mano, y el sintoma es un 401 sin explicacion.
	if err := durable.Escribir(c.path, b, 0o600); err != nil {
		return err
	}
	return nil
}

// clavesDesconocidas devuelve las claves de raw (un objeto JSON) que t (un
// struct) no tiene, y dentro de cada sección que sea a su vez un struct, las
// suyas (como objeto, con la misma forma). "schema" y la "memory" de v0.5 no
// cuentan.
// Las secciones que son mapas (contexts, extensions) no se miran: todas sus
// claves son de este binario, y conservar una borrada la resucitaría.
func clavesDesconocidas(raw []byte, t reflect.Type) map[string]json.RawMessage {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return nil
	}
	conocidas := camposJSON(t)
	var out map[string]json.RawMessage
	for k, v := range obj {
		if (k == "schema" || k == "memory") && t == reflect.TypeOf(Config{}) {
			continue // la escribe Save; la de v0.5 la eleva liftLegacyMemory
		}
		ft, ok := conocidas[k]
		if !ok {
			if out == nil {
				out = map[string]json.RawMessage{}
			}
			out[k] = v
			continue
		}
		if ft.Kind() != reflect.Struct {
			continue
		}
		if sub := clavesDesconocidas(v, ft); len(sub) > 0 {
			b, err := json.Marshal(sub)
			if err != nil {
				continue
			}
			if out == nil {
				out = map[string]json.RawMessage{}
			}
			out[k] = b
		}
	}
	return out
}

// camposJSON son los nombres JSON de los campos exportados de t, con su tipo.
func camposJSON(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		nombre, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if nombre == "-" {
			continue
		}
		if nombre == "" {
			nombre = f.Name
		}
		out[nombre] = f.Type
	}
	return out
}

// mezclarDesconocidas añade a b (el JSON de Save) las claves desconocidas, sin
// pisar ninguna conocida. Las secciones se mezclan clave a clave.
func mezclarDesconocidas(b []byte, desc map[string]json.RawMessage) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(b, &obj); err != nil {
		return nil, err
	}
	for k, v := range desc {
		actual, ok := obj[k]
		if !ok {
			obj[k] = v
			continue
		}
		// Una sección conocida con claves desconocidas dentro: las suyas
		// mandan; las desconocidas se añaden (recursivo, por si anidan).
		var a, d map[string]json.RawMessage
		if json.Unmarshal(actual, &a) != nil || json.Unmarshal(v, &d) != nil {
			continue
		}
		m, err := mezclarDesconocidas(actual, d)
		if err != nil {
			return nil, err
		}
		obj[k] = m
	}
	return json.MarshalIndent(obj, "", "  ")
}

// Host resuelve a qué daemon hablar, por orden de precedencia:
//
//	-H  >  $KLING_HOST  >  contexto activo  >  $KLING_SOCKET  >  socket local
//
// El flag gana siempre para que una invocación puntual no obligue a cambiar de
// contexto ni a tocar el fichero. KLING_SOCKET es el socket en el que escucha
// `kling daemon`: con él puesto, un daemon privado y su cliente se encuentran
// con la misma variable, pero cede ante un contexto o KLING_HOST, que se
// ponen a propósito para el cliente.
func (c *Config) Host(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	if v := os.Getenv("KLING_HOST"); v != "" {
		return v
	}
	if ctx, ok := c.Contexts[c.CurrentContext]; ok && ctx.Host != "" {
		return ctx.Host
	}
	if v := os.Getenv("KLING_SOCKET"); v != "" {
		if strings.HasPrefix(v, "unix://") {
			return v
		}
		return "unix://" + v
	}
	return ""
}

// ContextNames devuelve los contextos ordenados.
func (c *Config) ContextNames() []string {
	names := make([]string, 0, len(c.Contexts))
	for n := range c.Contexts {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Set asigna un valor por su ruta con puntos: "defaults.image", "gateway.listen".
func (c *Config) Set(key, value string) error {
	section, field, ok := strings.Cut(key, ".")
	if !ok {
		return fmt.Errorf("invalid key %q: use section.field (e.g. defaults.image)", key)
	}
	atoi := func() (int, error) {
		n, err := strconv.Atoi(value)
		if err != nil {
			return 0, fmt.Errorf("%s expects a number, not %q", key, value)
		}
		return n, nil
	}

	switch section {
	case "defaults":
		switch field {
		case "image":
			c.Defaults.Image = value
		case "egress":
			if value != "none" && value != "internet" {
				return fmt.Errorf("defaults.egress only accepts none or internet")
			}
			c.Defaults.Egress = value
		case "mem_mib":
			n, err := atoi()
			if err != nil {
				return err
			}
			if n != 0 && (n < 16 || n > 1048576) {
				return fmt.Errorf("defaults.mem_mib must be 0 (the default, 256) or 16-1048576 MiB, not %d", n)
			}
			c.Defaults.MemMiB = n
		case "vcpus":
			n, err := atoi()
			if err != nil {
				return err
			}
			if n != 0 && (n < 1 || n > 256) {
				return fmt.Errorf("defaults.vcpus must be 0 (the default, 1) or 1-256, not %d", n)
			}
			c.Defaults.VCPUs = n
		case "cpu_pct":
			n, err := atoi()
			if err != nil {
				return err
			}
			if n != 0 && (n < 1 || n > 25600) {
				return fmt.Errorf("defaults.cpu_pct must be 0 (the default) or 1-25600 (100 = one core), not %d", n)
			}
			c.Defaults.CPUPct = n
		case "ttl_seconds":
			n, err := atoi()
			if err != nil {
				return err
			}
			if n != 0 && (n < 1 || n > 31536000) {
				return fmt.Errorf("defaults.ttl_seconds must be 0 (never) or 1-31536000 (a year), not %d", n)
			}
			c.Defaults.TTL = n
		default:
			return fmt.Errorf("unknown field defaults.%s", field)
		}
	case "gateway":
		switch field {
		case "listen":
			c.Gateway.Listen = value
		case "idle":
			c.Gateway.Idle = value
		case "url":
			c.Gateway.URL = value
		case "token":
			c.Gateway.Token = value
		default:
			return fmt.Errorf("unknown field gateway.%s", field)
		}
	case "daemon":
		switch field {
		case "vmm":
			// Se valida contra ESTA máquina: la clave la lee el daemon local,
			// que corre donde se escribe el fichero.
			if value != "" {
				if err := ValidateVMM(value, runtime.GOOS, runtime.GOARCH); err != nil {
					return err
				}
			}
			c.Daemon.VMM = value
		case "share_roots":
			roots, err := ParseShareRoots(value)
			if err != nil {
				return err
			}
			c.Daemon.ShareRoots = roots
		case "share_copy_max_mib":
			n, err := atoi()
			if err != nil {
				return err
			}
			if n < 0 {
				return fmt.Errorf("daemon.share_copy_max_mib can't be negative")
			}
			c.Daemon.ShareCopyMaxMiB = n
		case "share_max_mib", "share_max_files", "share_min_free_mib":
			n, err := atoi()
			if err != nil {
				return err
			}
			if n < -1 {
				return fmt.Errorf("daemon.%s must be -1 (no limit), 0 (default) or positive", field)
			}
			switch field {
			case "share_max_mib":
				c.Daemon.ShareMaxMiB = n
			case "share_max_files":
				c.Daemon.ShareMaxFiles = n
			default:
				c.Daemon.ShareMinFreeMiB = n
			}
		case "net_mibps":
			n, err := atoi()
			if err != nil {
				return err
			}
			if n < 0 || n > MaxNetMiBps {
				return fmt.Errorf("daemon.net_mibps goes from 0 (the default, 16) to %d", MaxNetMiBps)
			}
			c.Daemon.NetMiBps = n
		case "cow":
			if err := ValidateCoW(value); err != nil {
				return err
			}
			c.Daemon.CoW = value
		case "battery_mode":
			if err := ValidateBatteryMode(value); err != nil {
				return err
			}
			c.Daemon.BatteryMode = value
		case "idle_reclaim":
			if err := ValidateIdleReclaim(value); err != nil {
				return err
			}
			c.Daemon.IdleReclaim = value
		case "memory_pressure":
			if err := ValidateMemoryPressure(value); err != nil {
				return err
			}
			c.Daemon.MemoryPressure = value
		case "idle_freeze":
			if _, err := ParseIdleFreeze(value, runtime.GOOS); err != nil {
				return err
			}
			c.Daemon.IdleFreeze = value
		case "require_signed":
			if err := ValidateRequireSigned(value); err != nil {
				return err
			}
			c.Daemon.RequireSigned = value
		case "require_e2fs_jail":
			if err := ValidateRequireE2fsJail(value); err != nil {
				return err
			}
			c.Daemon.RequireE2fsJail = value
		case "battery_pause_after_seconds":
			n, err := atoi()
			if err != nil {
				return err
			}
			if n < -1 || n > 86400 {
				return fmt.Errorf("daemon.battery_pause_after_seconds must be between -1 (never) and 86400 (0 is the default, 60)")
			}
			c.Daemon.BatteryPauseAfter = n
		case "cow_store_gib":
			n, err := atoi()
			if err != nil {
				return err
			}
			if n < 0 {
				return fmt.Errorf("daemon.cow_store_gib can't be negative")
			}
			c.Daemon.CoWStoreGiB = n
		case "build_cache_max_gib", "build_cache_max_days":
			n, err := atoi()
			if err != nil {
				return err
			}
			// Los mismos topes que daemon.BuildCacheMax*Tope: más desborda.
			if n < 0 || (field == "build_cache_max_gib" && n > 1<<20) || (field == "build_cache_max_days" && n > 36500) {
				return fmt.Errorf("daemon.%s out of range (0-1048576 GiB, 0-36500 days; 0 is the default)", field)
			}
			if field == "build_cache_max_gib" {
				c.Daemon.BuildCacheMaxGiB = n
			} else {
				c.Daemon.BuildCacheMaxDays = n
			}
		case "credaudit_max_mib", "credaudit_generations":
			n, err := atoi()
			if err != nil {
				return err
			}
			if n < 0 || (field == "credaudit_max_mib" && n > 1024) || (field == "credaudit_generations" && n > 99) {
				return fmt.Errorf("daemon.%s out of range (0-1024 MiB, 0-99 generations; 0 is the default)", field)
			}
			if field == "credaudit_max_mib" {
				c.Daemon.CredAuditMiB = n
			} else {
				c.Daemon.CredAuditGenerations = n
			}
		default:
			return fmt.Errorf("unknown field daemon.%s", field)
		}
	default:
		return fmt.Errorf("unknown section %q: use defaults, gateway or daemon, or <extension>.<key> for what an extension declares (kling plugins)", section)
	}
	return nil
}

// Extension decodifica en out la clave key de la extensión name. false si no
// está puesta.
func (c *Config) Extension(name, key string, out any) (bool, error) {
	raw, ok := c.Extensions[name][key]
	if !ok {
		return false, nil
	}
	return true, json.Unmarshal(raw, out)
}

// SetExtension guarda value en la clave key de la extensión name, convertido al
// tipo que la extensión declaró: string, secret, bool o int.
func (c *Config) SetExtension(name, key, typ, value string) error {
	var v any
	switch typ {
	case "string", "secret":
		v = value
	case "bool":
		switch strings.ToLower(value) {
		case "true", "1", "yes", "si", "sí", "on":
			v = true
		case "false", "0", "no", "off":
			v = false
		default:
			return fmt.Errorf("%s.%s expects true or false, not %q", name, key, value)
		}
	case "int":
		n, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("%s.%s expects a number, not %q", name, key, value)
		}
		v = n
	default:
		return fmt.Errorf("%s.%s has an unknown type %q", name, key, typ)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if c.Extensions == nil {
		c.Extensions = map[string]map[string]json.RawMessage{}
	}
	if c.Extensions[name] == nil {
		c.Extensions[name] = map[string]json.RawMessage{}
	}
	c.Extensions[name][key] = b
	return nil
}

// ExtensionValue devuelve el valor de una clave de extensión para mostrarlo;
// los de tipo secret, enmascarados.
func (c *Config) ExtensionValue(name, key, typ string) string {
	raw, ok := c.Extensions[name][key]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if typ == "secret" {
			return mask(s)
		}
		return s
	}
	return string(raw)
}

// Keys lista las claves configurables con su valor actual.
func (c *Config) Keys() [][2]string {
	return [][2]string{
		{"defaults.image", c.Defaults.Image},
		{"defaults.egress", c.Defaults.Egress},
		{"defaults.vcpus", itoa(c.Defaults.VCPUs)},
		{"defaults.mem_mib", itoa(c.Defaults.MemMiB)},
		{"defaults.cpu_pct", itoa(c.Defaults.CPUPct)},
		{"defaults.ttl_seconds", itoa(c.Defaults.TTL)},
		{"gateway.listen", c.Gateway.Listen},
		{"gateway.idle", c.Gateway.Idle},
		{"gateway.url", c.Gateway.URL},
		{"gateway.token", mask(c.Gateway.Token)},
		{"daemon.vmm", c.Daemon.VMM},
		{"daemon.share_roots", strings.Join(c.Daemon.ShareRoots, ",")},
		{"daemon.share_copy_max_mib", itoa(c.Daemon.ShareCopyMaxMiB)},
		{"daemon.share_max_mib", itoa(c.Daemon.ShareMaxMiB)},
		{"daemon.share_max_files", itoa(c.Daemon.ShareMaxFiles)},
		{"daemon.share_min_free_mib", itoa(c.Daemon.ShareMinFreeMiB)},
		{"daemon.cow", c.Daemon.CoW},
		{"daemon.cow_store_gib", itoa(c.Daemon.CoWStoreGiB)},
		{"daemon.credaudit_max_mib", itoa(c.Daemon.CredAuditMiB)},
		{"daemon.credaudit_generations", itoa(c.Daemon.CredAuditGenerations)},
		{"daemon.build_cache_max_gib", itoa(c.Daemon.BuildCacheMaxGiB)},
		{"daemon.build_cache_max_days", itoa(c.Daemon.BuildCacheMaxDays)},
		{"daemon.battery_mode", c.Daemon.BatteryMode},
		{"daemon.battery_pause_after_seconds", itoa(c.Daemon.BatteryPauseAfter)},
		{"daemon.net_mibps", itoa(c.Daemon.NetMiBps)},
		{"daemon.idle_freeze", c.Daemon.IdleFreeze},
		{"daemon.memory_pressure", c.Daemon.MemoryPressure},
		{"daemon.idle_reclaim", c.Daemon.IdleReclaim},
		{"daemon.require_signed", c.Daemon.RequireSigned},
		{"daemon.require_e2fs_jail", c.Daemon.RequireE2fsJail},
	}
}

// ParseShareRoots interpreta una lista de directorios separados por comas (la
// de daemon.share_roots y KLING_SHARE_ROOTS). Tienen que ser rutas absolutas:
// una relativa dependería del directorio en el que arrancó el daemon.
func ParseShareRoots(v string) ([]string, error) {
	var out []string
	for _, r := range strings.Split(v, ",") {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if !filepath.IsAbs(r) {
			return nil, fmt.Errorf("share root %q is not an absolute path", r)
		}
		out = append(out, filepath.Clean(r))
	}
	return out, nil
}

// mask oculta un secreto dejando lo justo para reconocerlo.
//
// `config show` se teclea en terminales que se comparten por pantalla, así que
// el valor entero no puede salir por ahí. Para copiarlo está la salida de
// `kling gateway` al generarlo, y en último caso el propio fichero, que es del
// usuario y tiene modo 0600.
func mask(s string) string {
	if s == "" {
		return ""
	}
	if len(s) <= 8 {
		return "********"
	}
	return s[:4] + "…" + s[len(s)-4:]
}

func itoa(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

// Or devuelve el primer valor no vacío. Sirve para encadenar
// flag > configuración > valor incorporado.
func Or[T comparable](vals ...T) T {
	var zero T
	for _, v := range vals {
		if v != zero {
			return v
		}
	}
	return zero
}
