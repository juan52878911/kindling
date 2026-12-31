// Package oci baja imágenes de un registro OCI (Docker Hub, ghcr.io...) sin
// Docker: el manifiesto por digest, la configuración y las capas, cada pieza
// comprobada con su sha256 antes de usarla, y las capas en una caché por
// hash para no volver a bajarlas.
//
// Solo lectura y solo por digest: una etiqueta se puede mover, un digest no.
// La única traducción etiqueta → digest es Resolve (ref.go), y el digest que
// da sale del manifiesto bajado, no de lo que diga el registro.
package oci

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/juan52878911/kindling/internal/durable"
	"github.com/juan52878911/kindling/pkg/lazyre"
)

// Tipos de manifiesto que se aceptan.
const (
	MediaOCIManifest    = "application/vnd.oci.image.manifest.v1+json"
	MediaOCIIndex       = "application/vnd.oci.image.index.v1+json"
	MediaDockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	MediaDockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
)

var reDigest = lazyre.New(`^sha256:[0-9a-f]{64}$`)

// schema1 dice si un manifiesto es del formato 1 de Docker (obsoleto desde
// 2017: application/vnd.docker.distribution.manifest.v1+json o
// v1+prettyjws). No se piden, pero un registro viejo puede mandarlos igual, y
// sin "layers" acabarían en un "has no layers" que no dice la causa.
func schema1(body []byte, mediaType string) bool {
	if strings.HasPrefix(mediaType, "application/vnd.docker.distribution.manifest.v1+") {
		return true
	}
	var v struct {
		SchemaVersion int `json:"schemaVersion"`
	}
	return json.Unmarshal(body, &v) == nil && v.SchemaVersion == 1
}

// errSchema1 es el error de un manifiesto schema1.
func errSchema1(what string) error {
	return fmt.Errorf("%s is a Docker schema 1 manifest, which is not supported (deprecated since 2017); "+
		"push the image again with a current docker or use a newer tag", what)
}

// manifestAccept son los tipos de manifiesto que se piden.
var manifestAccept = strings.Join([]string{MediaOCIManifest, MediaDockerManifest, MediaOCIIndex, MediaDockerList}, ", ")

// maxManifest es el tamaño máximo de un manifiesto o un índice.
const maxManifest = 4 << 20

// maxConfig es el tamaño máximo del blob de configuración: se lee entero a
// memoria (los de Docker Hub rondan los 10 KiB).
const maxConfig = 8 << 20

// Descriptor es una pieza referida por digest.
type Descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Platform  *struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Variant      string `json:"variant,omitempty"`
	} `json:"platform,omitempty"`
}

// Manifest es el manifiesto de una imagen de una plataforma, o un índice.
type Manifest struct {
	MediaType string       `json:"mediaType"`
	Config    Descriptor   `json:"config"`
	Layers    []Descriptor `json:"layers"`
	Manifests []Descriptor `json:"manifests"`
}

// Config es lo que interesa de la configuración de la imagen.
type Config struct {
	Architecture string      `json:"architecture"`
	OS           string      `json:"os"`
	Variant      string      `json:"variant,omitempty"`
	Config       ImageConfig `json:"config"`
	// RootFS.DiffIDs son los sha256 de las capas SIN comprimir, en orden.
	RootFS struct {
		DiffIDs []string `json:"diff_ids"`
	} `json:"rootfs"`
}

// ImageConfig es la parte "config" de la configuración de una imagen: lo
// que Docker usa para ejecutarla (docker run).
type ImageConfig struct {
	Entrypoint   []string            `json:"Entrypoint"`
	Cmd          []string            `json:"Cmd"`
	Env          []string            `json:"Env"`
	User         string              `json:"User,omitempty"`
	WorkingDir   string              `json:"WorkingDir,omitempty"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
	Volumes      map[string]struct{} `json:"Volumes,omitempty"`
	StopSignal   string              `json:"StopSignal,omitempty"`
	Healthcheck  *Healthcheck        `json:"Healthcheck,omitempty"`
	Labels       map[string]string   `json:"Labels,omitempty"`
}

// Healthcheck es el HEALTHCHECK de un Dockerfile. Test es ["NONE"],
// ["CMD", arg...] o ["CMD-SHELL", "orden"]; los plazos en nanosegundos.
type Healthcheck struct {
	Test        []string `json:"Test,omitempty"`
	Interval    int64    `json:"Interval,omitempty"`
	Timeout     int64    `json:"Timeout,omitempty"`
	StartPeriod int64    `json:"StartPeriod,omitempty"`
	Retries     int      `json:"Retries,omitempty"`
}

// Image es una imagen bajada y verificada.
type Image struct {
	Ref            string // registro/repo@digest del manifiesto
	ManifestDigest string
	Manifest       Manifest
	Config         Config
	// Layers son las rutas de las capas en la caché, en orden.
	Layers []Layer
}

// Layer es una capa verificada en la caché.
type Layer struct {
	Descriptor
	Path string
	// Tar, si no está vacío, es la capa ya descomprimida (Client.Unpack):
	// OpenLayer la lee de ahí en vez de descomprimir otra vez.
	Tar string
	// DiffID es el sha256 de la capa sin comprimir que declara la config
	// (cuando trae uno por capa; si no, vacío). Con Unpack se comprueba al
	// descomprimirla en Pull; sin él, OpenLayer lo comprueba al llegar al
	// final del flujo, y quien no lo lea entero no lo ha comprobado (AddTar
	// de internal/ext4 lo drena hasta el final). Sin esto, una imagen podía
	// declarar como suyos los diff_ids de otra y pasar por su base
	// (imagen.BestBase).
	DiffID string
}

// Client habla con los registros.
type Client struct {
	// Cache es el directorio de blobs (se crea si falta).
	Cache string
	// Log recibe una línea por descarga (nil = nada).
	Log io.Writer
	// HTTP para las pruebas; nil = uno con plazos.
	HTTP *http.Client
	// MaxBytes es el tope de lo que se baja de una imagen (las capas
	// comprimidas, por lo que declara el manifiesto): 0 = sin tope. Con
	// tope, una capa sin tamaño declarado no se acepta.
	MaxBytes int64
	// Unpack, si no está vacío, es un directorio donde Pull deja además cada
	// capa comprimida (gzip o zstd) descomprimida (Layer.Tar), una vez y en
	// paralelo, para que quien la recorre dos veces (el árbol y luego los
	// datos del ext4) no la descomprima dos. Es de quien llama: lo borra él.
	// Con MaxBytes, lo descomprimido no puede pasar de maxUnpackRatio veces
	// el tope (una bomba gzip o zstd llenaría el disco).
	Unpack string
	// SiempreRehash: los blobs de la caché se rehashean siempre antes de
	// usarlos. Para el constructor que corre sin privilegios (ver
	// internal/daemon/builders_sinroot.go): la caché es suya, y un constructor
	// comprometido por una imagen podría cambiar un blob —o renombrar uno de
	// root heredado al nombre de otro del mismo tamaño— para envenenar los
	// imports siguientes de otras imágenes. Cuesta rehashear lo cacheado (1-3
	// s en una imagen de GiB); sin él, no se le cree a quien pudo escribirla.
	// No vale para Verificadas.
	SiempreRehash bool
	// Auth son las credenciales de los registros privados, por CredentialKey
	// (auth.go). Sin ellas, tokens anónimos.
	Auth map[string]Credential
	// Offline: nada se pide a un registro. Lo que no esté en las cachés es un
	// error. Para lo importado de un archivo (archive.go): el daemon dejó sus
	// blobs en la caché (o en la verificada de ese archivo), comprobados, y la
	// referencia no es de ningún registro.
	Offline bool
	// Verificadas son cachés de SOLO LECTURA (cada una, el directorio que
	// tiene sha256/ dentro) que llena otro, el daemon como root, después de
	// comprobar cada blob por sha256 (ver internal/daemon/builders_cache.go):
	// la de lo público y, si la construcción tiene una, la de su origen (un
	// registro con credenciales, un archivo). Se miran antes que Cache, en
	// orden, y un blob de ahí se usa sin rehashear aunque SiempreRehash: solo
	// si el fichero, sha256/, el directorio y su padre son de root sin
	// escritura para grupo ni otros (quien construye no puede cambiarlo ni
	// renombrarlo) y el fichero es regular con el tamaño del manifiesto. Si
	// no, cuenta como si no estuviera. En ellas no se escribe nunca.
	Verificadas []string

	mu     sync.Mutex // tokens, plain, hc, Log y usados: las capas se bajan en paralelo
	usados map[string]bool
	authMu sync.Mutex // un solo token pedido a la vez
	// tokens es la cabecera Authorization de cada registro/repo: "Bearer
	// <token>" o, si el registro pide Basic, "Basic <credencial>".
	tokens map[string]string
	// plain son los registros de esta máquina que hablan http (scheme).
	plain map[string]bool
	hc    *http.Client
}

// parallel es cuántas capas se bajan a la vez (docker pull baja 3).
const parallel = 4

// maxUnpackRatio es cuánto puede crecer una imagen al descomprimirla,
// respecto a MaxBytes: lo mismo que deja el constructor oci al aplanado.
const maxUnpackRatio = 8

// zstdParallel es cuántas capas zstd se descomprimen a la vez. Cada una
// guarda su historia, ~230 MiB de RSS con la ventana más grande (una de gzip,
// 32 KiB): con tantas como núcleos, una imagen de capas con ventanas de 128
// MiB pediría varios GiB en un host grande.
const zstdParallel = 2

// unpackHook, si no es nil, se llama al empezar a descomprimir cada capa
// (con los turnos ya cogidos) y lo que devuelve, al acabar. Es para las
// pruebas.
var unpackHook func(zstd bool) func()

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hc == nil {
		// Uno para todo el Pull: las capas reutilizan las conexiones (y el
		// TLS) del manifiesto y del token.
		c.hc = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
			MaxIdleConnsPerHost:   parallel,
		}, CheckRedirect: checkRedirect}
	}
	return c.hc
}

// checkRedirect sigue las redirecciones de los registros (las capas suelen
// estar en un CDN) pero nunca de https a http: el contenido se verifica por
// sha256, pero el token de la petición no debe viajar en claro. Y la cabecera
// Authorization (el token, o la credencial de un registro con Basic) solo va
// al host:puerto de la petición original: Go la mantiene hacia un subdominio
// o hacia otro puerto del mismo host, y un CDN no la necesita (su URL ya va
// firmada).
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if req.URL.Scheme != "https" && !(req.URL.Scheme == "http" && isLocalHost(req.URL.Hostname()) && isLocalHost(via[0].URL.Hostname())) {
		return fmt.Errorf("refusing redirect to %s://%s", req.URL.Scheme, req.URL.Host)
	}
	if !strings.EqualFold(req.URL.Host, via[0].URL.Host) || req.URL.Scheme != via[0].URL.Scheme {
		req.Header.Del("Authorization")
	}
	return nil
}

// scheme es "https", salvo para un registro de esta máquina que ya contestó
// en claro a https (un registry:2 de pruebas sin TLS): "http". Como docker,
// uno de esta máquina se prueba primero con https, por si lleva TLS.
func (c *Client) scheme(registry string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.plain[registry] {
		return "http"
	}
	return "https"
}

// isLocalHost dice si host (sin puerto) es esta máquina: solo ahí se habla
// http (un registro de pruebas). "localhost.example.com" no lo es.
func isLocalHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// registryHost quita el puerto de "registro[:puerto]".
func registryHost(registry string) string {
	if h, _, err := net.SplitHostPort(registry); err == nil {
		return h
	}
	return strings.Trim(registry, "[]")
}

func (c *Client) logf(format string, a ...any) {
	if c.Log != nil {
		c.mu.Lock()
		fmt.Fprintf(c.Log, format+"\n", a...)
		c.mu.Unlock()
	}
}

// ParseRef parte "registro/repo" en registro y repositorio; sin registro es
// Docker Hub (y "debian" es "library/debian").
func ParseRef(ref string) (registry, repo string) {
	parts := strings.SplitN(ref, "/", 2)
	if len(parts) == 2 && (strings.ContainsAny(parts[0], ".:") || parts[0] == "localhost") {
		registry, repo = parts[0], parts[1]
	} else {
		registry, repo = "registry-1.docker.io", ref
	}
	if registry == "docker.io" || registry == "index.docker.io" {
		registry = "registry-1.docker.io"
	}
	if registry == "registry-1.docker.io" && !strings.Contains(repo, "/") {
		repo = "library/" + repo
	}
	return registry, repo
}

// Pull baja la imagen repo@digest para linux/arch. digest puede ser el de un
// manifiesto de una plataforma o el de un índice (se elige arch dentro, y la
// entrada elegida se comprueba con el digest que declara el índice ya
// verificado).
func (c *Client) Pull(ctx context.Context, ref, digest, arch string) (*Image, error) {
	return c.pull(ctx, ref, digest, arch, 0)
}

// maxIndices es cuántos índices puede haber encadenados delante del
// manifiesto: lo normal es uno, alguno anida otro. Sin tope, un registro
// hostil encadenaba tantos como quisiera, cada uno una petición.
const maxIndices = 4

// maxLayers es el tope de capas de un manifiesto (Docker deja 127 y
// containerd unas 125): cada capa es una descarga y un desempaquetado.
const maxLayers = 1024

// pull es Pull con los índices que ya se atravesaron.
func (c *Client) pull(ctx context.Context, ref, digest, arch string, indices int) (*Image, error) {
	if !reDigest.MatchString(digest) {
		return nil, fmt.Errorf("invalid digest %q (want sha256:<64 hex>)", digest)
	}
	registry, repo := ParseRef(ref)
	// Un manifiesto es contenido direccionado por su hash como cualquier
	// blob: si ya está en la caché y cuadra, no hace falta ni el registro
	// (reconstruir sin red).
	var body []byte
	var mt string
	for _, p := range append(c.rutasVerificadas(digest), c.BlobPath(digest)) {
		if b, err := leerMax(p, maxManifest); err == nil && sha(b) == digest {
			body = b
			break
		}
	}
	if body == nil {
		var err error
		body, mt, err = c.get(ctx, registry, repo, "manifests/"+digest, manifestAccept, maxManifest)
		if err != nil {
			return nil, err
		}
		if got := sha(body); got != digest {
			return nil, fmt.Errorf("manifest %s: sha256 mismatch (got %s)", digest, got)
		}
		if err := os.MkdirAll(filepath.Dir(c.BlobPath(digest)), 0o755); err == nil {
			guardarBlob(c.BlobPath(digest), body)
		}
	}
	c.usar(digest)
	if schema1(body, mt) {
		return nil, errSchema1(ref + "@" + digest)
	}
	var m Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("manifest %s: %w", digest, err)
	}
	if m.MediaType == "" {
		m.MediaType = mt
	}
	if len(m.Manifests) > 0 {
		pick := pickPlatform(m.Manifests, arch)
		if pick == nil {
			return nil, errSinPlataforma(ref, digest, arch, m.Manifests)
		}
		if indices+1 >= maxIndices {
			return nil, fmt.Errorf("index %s: more than %d nested indexes", digest, maxIndices-1)
		}
		c.logf("index %s: linux/%s is %s", short(digest), arch, pick.Digest)
		return c.pull(ctx, ref, pick.Digest, arch, indices+1)
	}
	if len(m.Layers) == 0 {
		return nil, fmt.Errorf("manifest %s has no layers (media type %s)", digest, m.MediaType)
	}
	if len(m.Layers) > maxLayers {
		return nil, fmt.Errorf("manifest %s has %d layers, over the limit of %d", digest, len(m.Layers), maxLayers)
	}
	if c.MaxBytes > 0 {
		var total int64
		for _, l := range m.Layers {
			if l.Size <= 0 {
				return nil, fmt.Errorf("layer %s has no declared size", l.Digest)
			}
			// Se compara antes de sumar: dos tamaños enormes desbordaban
			// total, que quedaba negativo y pasaba el tope.
			if l.Size > c.MaxBytes-total {
				return nil, fmt.Errorf("image %s is over the %d MiB compressed limit", digest, c.MaxBytes>>20)
			}
			total += l.Size
		}
	}
	img := &Image{Ref: registry + "/" + repo + "@" + digest, ManifestDigest: digest, Manifest: m}
	if m.Config.Size <= 0 || m.Config.Size > maxConfig {
		return nil, fmt.Errorf("config %s: declared size %d, want 1..%d bytes", m.Config.Digest, m.Config.Size, maxConfig)
	}
	cfgPath, err := c.blob(ctx, registry, repo, m.Config)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	cb, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(cb, &img.Config); err != nil {
		return nil, fmt.Errorf("config %s: %w", m.Config.Digest, err)
	}
	if img.Config.Architecture != arch || (img.Config.OS != "" && img.Config.OS != "linux") {
		return nil, fmt.Errorf("image %s is %s/%s, not linux/%s", digest, img.Config.OS, img.Config.Architecture, arch)
	}
	if err := checkDiffIDs(m.Layers, img.Config.RootFS.DiffIDs, c.Offline); err != nil {
		return nil, fmt.Errorf("image %s: %w", digest, err)
	}
	for _, l := range m.Layers {
		if !strings.Contains(l.MediaType, "tar") {
			return nil, fmt.Errorf("layer %s: unsupported media type %q (only tar, tar+gzip and tar+zstd)", l.Digest, l.MediaType)
		}
	}
	img.Layers, err = c.layers(ctx, registry, repo, m.Layers, diffIDsDeCapas(m.Layers, img.Config.RootFS.DiffIDs))
	if err != nil {
		return nil, err
	}
	return img, nil
}

// checkDiffIDs comprueba las capas sin comprimir con los diff_ids de la
// configuración: de una capa así, el digest y el diff_id son el mismo sha256
// (así se importa un docker save). Con strict (lo importado de un archivo),
// además tiene que haber un diff_id por capa.
func checkDiffIDs(layers []Descriptor, ids []string, strict bool) error {
	if len(ids) != len(layers) {
		if strict {
			return fmt.Errorf("the config has %d diff_ids for %d layers", len(ids), len(layers))
		}
		return nil
	}
	for i, l := range layers {
		// Lo que no sea un sha256 no se puede comprobar al descomprimir
		// (diffIDReader): no se acepta como diff_id de nadie.
		if !reDigest.MatchString(ids[i]) {
			return fmt.Errorf("layer %d: diff_id %q is not sha256:<64 hex>", i+1, ids[i])
		}
		if strings.HasSuffix(l.MediaType, ".tar") && l.Digest != ids[i] {
			return fmt.Errorf("layer %d is %s but the config says its diff_id is %s", i+1, l.Digest, ids[i])
		}
	}
	return nil
}

// diffIDsDeCapas es el diff_id de cada capa, si la config trae uno por capa
// (checkDiffIDs ya los comprobó); si no, nil.
func diffIDsDeCapas(layers []Descriptor, ids []string) []string {
	if len(ids) != len(layers) {
		return nil
	}
	return ids
}

// layers baja las capas en paralelo (parallel a la vez) y, con Unpack, las
// descomprime según van llegando (tantas a la vez como núcleos, y de las zstd,
// zstdParallel). Cada una se
// descomprime solo después de verificar su sha256, y lo descomprimido tiene
// que dar su diff_id (diffIDs[i], si los hay). El primer error para las
// demás.
func (c *Client) layers(ctx context.Context, registry, repo string, ds []Descriptor, diffIDs []string) ([]Layer, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if c.Unpack != "" {
		if err := os.MkdirAll(c.Unpack, 0o700); err != nil {
			return nil, err
		}
	}
	var budget *atomic.Int64
	if c.MaxBytes > 0 {
		budget = new(atomic.Int64)
		budget.Store(c.MaxBytes * maxUnpackRatio)
	}
	// Una descarga por digest: una imagen puede repetir una capa (las vacías)
	// y no hace falta bajarla dos veces.
	type fetch struct {
		once sync.Once
		path string
		err  error
	}
	fetches := map[string]*fetch{}
	for _, d := range ds {
		fetches[d.Digest] = &fetch{}
	}
	out := make([]Layer, len(ds))
	dl, cpu := make(chan struct{}, parallel), make(chan struct{}, runtime.NumCPU())
	zs := make(chan struct{}, zstdParallel)
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	fail := func(err error) {
		once.Do(func() { first = err; cancel() })
	}
	for i, d := range ds {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f := fetches[d.Digest]
			f.once.Do(func() {
				select {
				case dl <- struct{}{}:
					f.path, f.err = c.blob(ctx, registry, repo, d)
					<-dl
				case <-ctx.Done():
					f.err = ctx.Err()
				}
			})
			if f.err != nil {
				fail(fmt.Errorf("layer %s: %w", d.Digest, f.err))
				return
			}
			l := Layer{Descriptor: d, Path: f.path}
			if diffIDs != nil {
				l.DiffID = diffIDs[i]
			}
			if c.Unpack != "" && compressed(d.MediaType) {
				// Las zstd cogen además uno de los pocos turnos de zstd, antes
				// que el de CPU para no tenerlo parado mientras esperan.
				zst := isZstd(f.path)
				if zst && !acquire(ctx, zs) {
					return
				}
				if !acquire(ctx, cpu) {
					if zst {
						<-zs
					}
					return
				}
				done := func() {}
				if unpackHook != nil {
					done = unpackHook(zst)
				}
				tar := filepath.Join(c.Unpack, fmt.Sprintf("layer-%d.tar", i))
				err := unpack(ctx, l, tar, budget, c.MaxBytes*maxUnpackRatio)
				done()
				<-cpu
				if zst {
					<-zs
				}
				if err != nil {
					c.desalojar(l, err)
					fail(fmt.Errorf("layer %s: %w", d.Digest, err))
					return
				}
				l.Tar = tar
			}
			out[i] = l
		}()
	}
	wg.Wait()
	if first == nil {
		first = ctx.Err()
	}
	if first != nil {
		return nil, first
	}
	return out, nil
}

// acquire coge un turno de sem, o devuelve false si se cancela ctx.
func acquire(ctx context.Context, sem chan struct{}) bool {
	select {
	case sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// unpack deja la capa l (ya verificada) descomprimida en dst. El CRC32 del
// gzip (o el xxhash64 del zstd, si lo lleva), que se comprueba al llegar al
// final, es una segunda defensa contra una capa dañada en la caché después
// de verificarla.
func unpack(ctx context.Context, l Layer, dst string, budget *atomic.Int64, max int64) error {
	err := unpackCon(ctx, l, dst, budget, max, OpenLayer)
	var roto *errAyudanteRoto
	if errors.As(err, &roto) && ctx.Err() == nil {
		// kling-unpack murió sin que fuera por la capa: otra vez en Go, que
		// es más lento pero no depende de él. Lo ya descontado del
		// presupuesto se devuelve (es la misma capa).
		log.Printf("warning: %v; retrying the layer in Go", roto)
		if budget != nil {
			budget.Add(roto.leído)
		}
		err = unpackCon(ctx, l, dst, budget, max, openLayerGo)
	}
	return err
}

// openLayerGo es OpenLayer para una capa comprimida, sin kling-unpack.
func openLayerGo(l Layer) (io.ReadCloser, error) {
	f, err := os.Open(l.Path)
	if err != nil {
		return nil, err
	}
	return decompressGo(f)
}

func unpackCon(ctx context.Context, l Layer, dst string, budget *atomic.Int64, max int64, abrir func(Layer) (io.ReadCloser, error)) error {
	rc, err := abrir(l)
	if err != nil {
		// Abrir el fichero es otra cosa; lo demás es la cabecera, que no se
		// entiende (ni gzip ni zstd, o un gzip con la cabecera rota).
		var pe *fs.PathError
		if !errors.As(err, &pe) {
			err = &errCapaDañada{err}
		}
		return err
	}
	defer rc.Close()
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	src := &unpackReader{ctx: ctx, r: rc, left: budget, max: max}
	var h hash.Hash
	if l.DiffID != "" {
		h = sha256.New()
	}
	n, err := volcar(f, h, src)
	// Que el diff_id no case no es que el blob esté dañado (su sha256 se
	// comprobó), sino que la imagen miente: no es errCapaDañada y no se
	// desaloja.
	if err == nil && h != nil {
		err = comprobarDiffID(h, l.DiffID)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
		var roto *errAyudanteRoto
		if errors.As(err, &roto) {
			roto.leído = n
		}
		return fmt.Errorf("unpacking: %w", err)
	}
	return nil
}

// trozoVolcado es cuánto se descomprime antes de pasarlo a escribir. El
// descompresor da 32 KiB cada vez, y una llamada al sistema por cada uno era
// buena parte del tiempo de una capa grande.
const trozoVolcado = 512 << 10

// volcar copia src en w y en h (si no es nil) y devuelve cuánto escribió.
// Descomprimir, hashear y escribir van a la vez, cada uno en su goroutine y con
// dos búferes que se turnan: en fila, una capa grande tardaba la suma de las
// tres. Al volver no queda ninguna en marcha.
func volcar(w io.Writer, h hash.Hash, src io.Reader) (int64, error) {
	libres, llenos := make(chan []byte, 2), make(chan []byte, 2)
	for range cap(libres) {
		libres <- make([]byte, trozoVolcado)
	}
	var escrito int64
	fin := make(chan error, 1)
	go func() {
		var err error
		hasheado := make(chan struct{}, 1)
		for b := range llenos {
			if err == nil {
				if h != nil {
					go func() { h.Write(b); hasheado <- struct{}{} }()
				}
				var n int
				n, err = w.Write(b)
				escrito += int64(n)
				if h != nil {
					<-hasheado
				}
				if err != nil {
					fin <- err
				}
			}
			libres <- b[:cap(b)]
		}
		close(fin)
	}()
	var rerr error
	for rerr == nil {
		b := <-libres
		n := 0
		for n < len(b) && rerr == nil {
			var k int
			k, rerr = src.Read(b[n:])
			n += k
		}
		if n > 0 {
			llenos <- b[:n]
		}
		if len(fin) > 0 {
			break // no se puede escribir: no se sigue descomprimiendo
		}
	}
	close(llenos)
	if err := <-fin; err != nil {
		<-fin // hasta que la goroutine acabe
		return escrito, err
	}
	if rerr == io.EOF {
		rerr = nil
	}
	return escrito, rerr
}

// errCapaDañada envuelve un fallo del descompresor (un CRC32 de gzip, un
// xxhash64 de zstd, un flujo que no se entiende): lo que está en la caché no
// es la capa que se verificó, aunque mida lo mismo.
type errCapaDañada struct{ err error }

func (e *errCapaDañada) Error() string { return e.err.Error() }
func (e *errCapaDañada) Unwrap() error { return e.err }

// desalojar saca de la caché propia el blob de una capa que no descomprime:
// cached() solo mira el tamaño y nunca rehashea, así que sin esto el mismo
// error volvía en cada construcción. Solo la caché de c (las verificadas son
// de root y no se tocan desde aquí) y solo si l.Path es de verdad ese blob.
func (c *Client) desalojar(l Layer, err error) {
	var d *errCapaDañada
	if !errors.As(err, &d) || l.Path != c.BlobPath(l.Digest) {
		return
	}
	if os.Remove(l.Path) == nil {
		c.logf("removed %s from the cache: it does not decompress (%v)", short(l.Digest), d.err)
	}
}

// guardarBlob deja en la caché un blob pequeño ya verificado (un
// manifiesto) con un temporal propio y rename. Es solo una caché: si no se
// puede, no pasa nada.
func guardarBlob(dst string, body []byte) {
	f, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".part-*")
	if err != nil {
		return
	}
	tmp := f.Name()
	_, err = f.Write(body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o644)
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		os.Remove(tmp)
	}
}

// unpackReader para si se cancela ctx (otra capa falló) y, con left, descuenta
// lo leído de un presupuesto compartido por todas las capas de la imagen y
// falla al agotarlo.
type unpackReader struct {
	ctx  context.Context
	r    io.Reader
	left *atomic.Int64
	max  int64
}

func (u *unpackReader) Read(p []byte) (int, error) {
	if err := u.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := u.r.Read(p)
	if u.left != nil && u.left.Add(-int64(n)) < 0 {
		return n, fmt.Errorf("the image unpacks to more than %d MiB", u.max>>20)
	}
	var roto *errAyudanteRoto
	if err != nil && err != io.EOF && u.ctx.Err() == nil && !errors.As(err, &roto) {
		err = &errCapaDañada{err}
	}
	return n, err
}

// diffIDReader pasa lo que lee por sha256 y, al llegar al final, lo compara
// con want (el diff_id de la config): si no casa, devuelve un error en vez de
// io.EOF (y después, siempre ese error).
type diffIDReader struct {
	r    io.Reader
	h    hash.Hash
	want string
	err  error
}

func newDiffIDReader(r io.Reader, want string) *diffIDReader {
	return &diffIDReader{r: r, h: sha256.New(), want: want}
}

func (d *diffIDReader) Read(p []byte) (int, error) {
	if d.err != nil {
		return 0, d.err
	}
	n, err := d.r.Read(p)
	d.h.Write(p[:n])
	if err == io.EOF {
		if e := comprobarDiffID(d.h, d.want); e != nil {
			err = e
		}
		d.err = err
	}
	return n, err
}

// comprobarDiffID da un error si lo hasheado en h no es el diff_id want.
func comprobarDiffID(h hash.Hash, want string) error {
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("the layer unpacks to %s, but the config says its diff_id is %s", short(got), want)
	}
	return nil
}

// capaVerificada es una capa descomprimida que comprueba su diff_id al leerla.
type capaVerificada struct {
	io.Reader
	io.Closer
}

// pickPlatform elige la imagen linux/arch de un índice. En arm64 vale la
// variante v8 o ninguna; en amd64, la que no declara variante antes que una
// v2/v3 (que pide instrucciones que puede no haber). Las atestaciones
// (unknown/unknown) no casan nunca.
func pickPlatform(ds []Descriptor, arch string) *Descriptor {
	var pick *Descriptor
	for i, d := range ds {
		p := d.Platform
		if p == nil || p.OS != "linux" || p.Architecture != arch {
			continue
		}
		if p.Variant == "" || (arch == "arm64" && p.Variant == "v8") {
			return &ds[i]
		}
		if pick == nil {
			pick = &ds[i]
		}
	}
	return pick
}

// plataformasDe son las plataformas de un índice ("linux/amd64",
// "linux/arm/v7"), sin las atestaciones, en su orden y sin repetir.
func plataformasDe(ds []Descriptor) []string {
	var out []string
	visto := map[string]bool{}
	for _, d := range ds {
		p := d.Platform
		if p == nil || p.OS == "unknown" || p.Architecture == "unknown" {
			continue
		}
		s := p.OS + "/" + p.Architecture
		if p.Variant != "" {
			s += "/" + p.Variant
		}
		if !visto[s] {
			visto[s] = true
			out = append(out, s)
		}
	}
	return out
}

// errSinPlataforma es el error de un índice sin linux/arch: dice qué hay y
// qué se puede hacer, en vez de solo lo que falta.
func errSinPlataforma(ref, digest, arch string, ds []Descriptor) error {
	hay := plataformasDe(ds)
	if len(hay) == 0 {
		return fmt.Errorf("%s@%s has no linux/%s image (and lists no platforms)", ref, digest, arch)
	}
	otra := ""
	for _, p := range hay {
		if strings.HasPrefix(p, "linux/") {
			otra = strings.SplitN(strings.TrimPrefix(p, "linux/"), "/", 2)[0]
			break
		}
	}
	consejo := "look for a tag published for linux/" + arch + ", or build one (docker buildx build --platform linux/" + arch + ")"
	if otra != "" {
		consejo += "; -arch " + otra + " imports it for " + otra + " hosts (it does not boot on this one)"
	}
	return fmt.Errorf("%s is published only for %s, not linux/%s (the daemon's architecture): %s",
		ref, strings.Join(hay, ", "), arch, consejo)
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func short(d string) string {
	d = strings.TrimPrefix(d, "sha256:")
	if len(d) > 12 {
		d = d[:12]
	}
	return d
}

// BlobPath es dónde queda un blob en la caché.
func (c *Client) BlobPath(digest string) string {
	return filepath.Join(c.Cache, "sha256", strings.TrimPrefix(digest, "sha256:"))
}

// rutasVerificadas es dónde estaría el blob en cada caché verificada.
func (c *Client) rutasVerificadas(digest string) []string {
	out := make([]string, 0, len(c.Verificadas))
	for _, v := range c.Verificadas {
		out = append(out, filepath.Join(v, "sha256", strings.TrimPrefix(digest, "sha256:")))
	}
	return out
}

// Usados son los digests de los blobs que se han leído o dejado en las
// cachés (manifiestos, configuración y capas), ordenados: lo que el daemon
// verifica y pasa a la caché verificada al acabar bien una construcción.
func (c *Client) Usados() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.usados))
	for d := range c.usados {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

func (c *Client) usar(digest string) {
	c.mu.Lock()
	if c.usados == nil {
		c.usados = map[string]bool{}
	}
	c.usados[digest] = true
	c.mu.Unlock()
}

// blob deja el blob en la caché, verificado, y devuelve su ruta.
func (c *Client) blob(ctx context.Context, registry, repo string, d Descriptor) (string, error) {
	if !reDigest.MatchString(d.Digest) {
		return "", fmt.Errorf("invalid digest %q", d.Digest)
	}
	p, err := c.blobSinApuntar(ctx, registry, repo, d)
	if err == nil {
		c.usar(d.Digest)
	}
	return p, err
}

func (c *Client) blobSinApuntar(ctx context.Context, registry, repo string, d Descriptor) (string, error) {
	for i, p := range c.rutasVerificadas(d.Digest) {
		if verificado(c.Verificadas[i], p, d.Size) {
			return p, nil
		}
	}
	dst := c.BlobPath(d.Digest)
	if !c.SiempreRehash && cached(dst, d.Size) {
		return dst, nil
	}
	if ok, _ := fileHas(dst, d.Digest, d.Size); ok {
		return dst, nil
	}
	if c.Offline {
		return "", errOffline(d.Digest)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	var last error
	for try := 0; try < 3; try++ {
		if try > 0 {
			c.logf("retrying %s: %v", short(d.Digest), last)
			select {
			case <-time.After(time.Duration(try) * 2 * time.Second):
			case <-ctx.Done():
				return "", last
			}
		}
		last = c.download(ctx, registry, repo, d, dst)
		if last == nil {
			return dst, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return "", last
}

// errOffline es el error de un blob que falta sin poder bajarlo.
func errOffline(digest string) error {
	return fmt.Errorf("blob %s is not in the daemon's cache, and this image doesn't come from a registry: "+
		"import the archive again (kling image import -archive)", digest)
}

// cached dice si el blob de la caché se puede usar sin volver a hashearlo.
//
// Un blob solo llega a su ruta definitiva con un rename después de comprobar
// su sha256 y hacer fsync (download): estar ahí es estar verificado, y
// rehashear cientos de MiB en cada import no protege de nada que no pueda
// hacer ya quien escriba en la caché. La caché es del daemon (root, dentro de
// KLING_ROOT): quien pueda escribir en ella puede cambiar también las
// imágenes ya construidas, el agente o el propio binario. Por si acaso, solo
// se confía sin hashear en un fichero regular (no un enlace), sin escritura
// para grupo ni otros (como los deja download) y con el tamaño que declara el
// manifiesto (un fichero cortado no pasa); si no, se rehashea entero como
// antes. Sin tamaño declarado, también. Con Client.SiempreRehash, nunca.
func cached(p string, size int64) bool {
	if size <= 0 {
		return false
	}
	st, err := os.Lstat(p)
	return err == nil && st.Mode().IsRegular() && st.Size() == size && st.Mode().Perm()&0o022 == 0
}

// dueñoVerificada es el dueño que tiene que tener la caché verificada: root
// (variable para los tests, que no corren como root).
var dueñoVerificada uint32 = 0

// verificado dice si el blob p de la caché verificada dir se puede usar sin
// rehashear (Client.Verificadas): el fichero, regular, con el tamaño del
// manifiesto; y él, dir/sha256, dir y el padre de dir, de dueñoVerificada y
// sin escritura para grupo ni otros, sin seguir enlaces. Así quien lo usa no
// puede haberlo escrito, ni cambiado, ni puesto otro con su nombre.
func verificado(dir, p string, size int64) bool {
	if size <= 0 {
		return false
	}
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() || st.Size() != size || !deDueño(st) {
		return false
	}
	for _, d := range []string{filepath.Join(dir, "sha256"), dir, filepath.Dir(dir)} {
		st, err := os.Lstat(d)
		if err != nil || !st.IsDir() || !deDueño(st) {
			return false
		}
	}
	return true
}

func deDueño(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Uid == dueñoVerificada && fi.Mode().Perm()&0o022 == 0
}

// leerMax lee un fichero de hasta max bytes, sin seguir un enlace al final.
func leerMax(p string, max int64) ([]byte, error) {
	if p == "" {
		return nil, os.ErrNotExist
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	return readMax(f, max)
}

func fileHas(p, digest string, size int64) (bool, error) {
	f, err := os.Open(p)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || (size > 0 && st.Size() != size) {
		return false, err
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return "sha256:"+hex.EncodeToString(h.Sum(nil)) == digest, nil
}

// stall es cuánto puede estar una descarga sin recibir nada.
const stall = 60 * time.Second

func (c *Client) download(ctx context.Context, registry, repo string, d Descriptor, dst string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	resp, err := c.do(ctx, registry, repo, "blobs/"+d.Digest, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	t0 := time.Now()
	timer := time.AfterFunc(stall, cancel)
	defer timer.Stop()
	limit := d.Size
	if limit <= 0 {
		limit = 64 << 30
	}
	// Un temporal propio por descarga (durable.Recibir): con uno
	// fijo (<hex>.part y O_TRUNC), dos construcciones que bajaban el mismo
	// blob a la vez se lo truncaban la una a la otra, y la primera publicaba
	// un fichero con un hueco de ceros dándolo por verificado (su hash era el
	// de su flujo, no el del fichero). Acaba en .part-*: el barrido del
	// arranque los reconoce.
	t, err := durable.Recibir(filepath.Dir(dst), &stallReader{r: resp.Body, t: timer}, durable.Opciones{
		SHA256: d.Digest, Size: d.Size, Max: limit, Patron: filepath.Base(dst) + ".part-*"})
	if err != nil {
		var et *durable.ErrTamaño
		var eh *durable.ErrSHA256
		switch {
		case ctx.Err() != nil:
			return fmt.Errorf("download stalled (no data for %s)", stall)
		case errors.As(err, &et):
			return fmt.Errorf("size %d, manifest says %d", et.N, et.Quiero)
		case errors.As(err, &eh):
			return fmt.Errorf("sha256 mismatch: got sha256:%s", eh.Got)
		}
		return err
	}
	if err := t.Publicar(dst); err != nil {
		return err
	}
	c.logf("downloaded %s (%d MiB in %.1f s), sha256 verified", short(d.Digest), t.N>>20, time.Since(t0).Seconds())
	return nil
}

type stallReader struct {
	r io.Reader
	t *time.Timer
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.t.Reset(stall)
	}
	return n, err
}

func (c *Client) get(ctx context.Context, registry, repo, path, accept string, max int64) ([]byte, string, error) {
	resp, err := c.do(ctx, registry, repo, path, accept)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	b, err := readMax(resp.Body, max)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", path, err)
	}
	return b, resp.Header.Get("Content-Type"), nil
}

func readMax(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errors.New("response too large")
	}
	return b, nil
}

// do hace la petición y, si el registro pide un token (401 con Bearer),
// lo consigue y repite.
func (c *Client) do(ctx context.Context, registry, repo, path, accept string) (*http.Response, error) {
	if c.Offline {
		_, digest, _ := strings.Cut(path, "/")
		return nil, errOffline(digest)
	}
	for try := 0; try < 2; try++ {
		u := c.scheme(registry) + "://" + registry + "/v2/" + repo + "/" + path
		used := c.tokenFor(registry + "/" + repo)
		newReq := func(u string) (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				return nil, err
			}
			if accept != "" {
				req.Header.Set("Accept", accept)
			}
			if used != "" {
				req.Header.Set("Authorization", used)
			}
			return req, nil
		}
		req, err := newReq(u)
		if err != nil {
			return nil, err
		}
		resp, err := c.client().Do(req)
		if errors.Is(err, http.ErrSchemeMismatch) && isLocalHost(registryHost(registry)) && req.URL.Scheme == "https" {
			// Un registro de esta máquina que habla en claro: http desde
			// ahora, como docker.
			c.mu.Lock()
			if c.plain == nil {
				c.plain = map[string]bool{}
			}
			c.plain[registry] = true
			c.mu.Unlock()
			u = "http://" + strings.TrimPrefix(u, "https://")
			if req, err = newReq(u); err != nil {
				return nil, err
			}
			resp, err = c.client().Do(req)
		}
		if err != nil && ctx.Err() == nil && !errCertificado(err) {
			// Un corte de red (el TLS de Docker Hub a veces no contesta):
			// otra vez, una sola. Un certificado que no vale no cambia por
			// reintentar.
			time.Sleep(2 * time.Second)
			resp, err = c.client().Do(req.Clone(ctx))
		}
		if err != nil {
			return nil, conPistaCertificado(err)
		}
		if resp.StatusCode == http.StatusOK {
			return resp, nil
		}
		auth := resp.Header.Get("WWW-Authenticate")
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && try == 0 {
			scheme := strings.ToLower(auth)
			switch {
			case strings.HasPrefix(scheme, "bearer "):
				if err := c.refreshToken(ctx, auth, registry, repo, used); err != nil {
					return nil, fmt.Errorf("registry token: %w", err)
				}
				continue
			case strings.HasPrefix(scheme, "basic") && c.credFor(registry) != nil:
				c.setToken(registry+"/"+repo, c.credFor(registry).basic())
				continue
			}
		}
		msg := fmt.Sprintf("GET %s: %s: %s", u, resp.Status, strings.TrimSpace(string(b)))
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			msg += c.pista(registry)
		}
		return nil, errors.New(msg)
	}
	return nil, errors.New("unauthorized" + c.pista(registry))
}

func (c *Client) setToken(key, auth string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tokens == nil {
		c.tokens = map[string]string{}
	}
	c.tokens[key] = auth
}

func (c *Client) tokenFor(key string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tokens[key]
}

// refreshToken pide un token nuevo, salvo que otra descarga en paralelo ya
// haya cambiado el que se usó (used) mientras se esperaba.
func (c *Client) refreshToken(ctx context.Context, challenge, registry, repo, used string) error {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	key := registry + "/" + repo
	if c.tokenFor(key) != used {
		return nil
	}
	tok, err := c.token(ctx, challenge, registry, repo)
	if err != nil {
		return err
	}
	c.setToken(key, "Bearer "+tok)
	return nil
}

// token pide un token de lectura al servicio que indica el 401: con las
// credenciales del registro si las hay (y el servicio está en su dominio,
// realmPermitido), anónimo si no.
func (c *Client) token(ctx context.Context, challenge, registry, repo string) (string, error) {
	params := map[string]string{}
	for _, kv := range splitChallenge(challenge[len("bearer "):]) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			params[strings.ToLower(strings.TrimSpace(k))] = strings.Trim(strings.TrimSpace(v), `"`)
		}
	}
	realm := params["realm"]
	// Un servicio de tokens en esta máquina solo si el registro también está
	// en ella (como en checkRedirect): el realm lo dicta el registro, y uno
	// remoto no debe poder hacer que se pida una URL de loopback a su gusto.
	local := isLocalHost(registryHost(registry))
	ru, err := url.Parse(realm)
	switch {
	case err != nil:
	case isLocalHost(ru.Hostname()) && !local:
		err = errors.New("loopback realm for a remote registry")
	case ru.Scheme == "http" && isLocalHost(ru.Hostname()):
		// un registro local de pruebas
	case ru.Scheme != "https":
		err = errors.New("not https")
	}
	if err != nil {
		return "", fmt.Errorf("unexpected token realm %q", realm)
	}
	q := ru.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	scope := params["scope"]
	if scope == "" {
		scope = "repository:" + repo + ":pull"
	}
	q.Set("scope", scope)
	ru.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ru.String(), nil)
	if err != nil {
		return "", err
	}
	if cr := c.credFor(registry); cr != nil {
		if !realmPermitido(registry, ru.Hostname()) {
			return "", fmt.Errorf("the token service %s is not on %s's domain: not sending its credentials there", ru.Host, registryHost(registry))
		}
		req.Header.Set("Authorization", cr.basic())
	}
	resp, err := c.client().Do(req)
	if err != nil && ctx.Err() == nil && !errCertificado(err) {
		time.Sleep(2 * time.Second)
		resp, err = c.client().Do(req.Clone(ctx))
	}
	if err != nil {
		return "", conPistaCertificado(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return "", fmt.Errorf("%s: %s%s", ru.Host, resp.Status, c.pista(registry))
		}
		return "", fmt.Errorf("%s: %s", ru.Host, resp.Status)
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); err != nil {
		return "", err
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	if t.Token == "" {
		return "", errors.New("empty token")
	}
	return t.Token, nil
}

// splitChallenge parte `realm="a",service="b",scope="c,d"` respetando comillas.
func splitChallenge(s string) []string {
	var out []string
	var cur strings.Builder
	inQ := false
	for _, r := range s {
		switch {
		case r == '"':
			inQ = !inQ
			cur.WriteRune(r)
		case r == ',' && !inQ:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// OpenLayer abre una capa ya verificada como tar (descomprimida si es gzip o
// zstd, o la que dejó Unpack). Un tar sin comprimir se da como *os.File: archive/tar
// salta con Seek los datos que no se leen. Una comprimida que se descomprime
// aquí comprueba su diff_id al final del flujo: la última lectura da el
// error si no casa.
func OpenLayer(l Layer) (io.ReadCloser, error) {
	if l.Tar != "" {
		return os.Open(l.Tar)
	}
	f, err := os.Open(l.Path)
	if err != nil {
		return nil, err
	}
	if !compressed(l.MediaType) {
		// Sin comprimir, su digest es el diff_id (checkDiffIDs).
		return f, nil
	}
	rc, err := decompress(f)
	if err != nil || l.DiffID == "" {
		return rc, err
	}
	return capaVerificada{newDiffIDReader(rc, l.DiffID), rc}, nil
}

// errCertificado dice si err es de un certificado que no se pudo verificar
// (CA desconocida, caducado, de otro nombre).
func errCertificado(err error) bool {
	var ca x509.UnknownAuthorityError
	var inv x509.CertificateInvalidError
	var host x509.HostnameError
	var ver *tls.CertificateVerificationError
	return errors.As(err, &ca) || errors.As(err, &inv) || errors.As(err, &host) || errors.As(err, &ver)
}

// conPistaCertificado añade a un error de certificado cómo arreglarlo: un
// registro con su propia CA se usa dándole al daemon un SSL_CERT_FILE que la
// incluya (el constructor lo recibe de su entorno).
func conPistaCertificado(err error) error {
	if !errCertificado(err) {
		return err
	}
	return fmt.Errorf("%w (if the registry uses its own CA, add it to a bundle and start the daemon with SSL_CERT_FILE pointing to it)", err)
}
