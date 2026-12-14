package machine

// Carpetas compartidas: la copia (un ext4 de solo lectura construido al subir)
// y las vivas (ro/rw, servidas por internal/share mientras la máquina corre).
// Ver docs/compartir.md.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/juan52878911/kindling/internal/durable"
	"github.com/juan52878911/kindling/internal/guesthttp"
	hostshare "github.com/juan52878911/kindling/internal/share"
	share "github.com/juan52878911/kindling/internal/shareproto"
	"github.com/juan52878911/kindling/pkg/api"
	"github.com/juan52878911/kindling/pkg/lazyre"
)

// ShareConfig es la configuración de carpetas compartidas del daemon.
type ShareConfig struct {
	// Roots son los directorios del host bajo los que se puede compartir en
	// vivo. Vacío = ninguno: ro y rw se rechazan.
	Roots []string
	// CopyMaxBytes acota el contenido de una subida en modo copy.
	CopyMaxBytes int64
	// Cuota de cada carpeta rw (daemon.share_max_mib, share_max_files y
	// share_min_free_mib): 0 = el valor por defecto, negativo = sin tope.
	MaxBytes, MaxFiles, MinFreeBytes int64
}

// DefaultShareCopyMax es el tope por defecto de una copia.
const DefaultShareCopyMax = 1 << 30

// Cuota por defecto de una carpeta rw (M5): de sobra para un repositorio con
// sus dependencias y lo que compila, y lejos de llenar el disco de un portátil.
const (
	DefaultShareMaxBytes = 32 << 30
	DefaultShareMaxFiles = 1_000_000
	DefaultShareMinFree  = 1 << 30
)

// shareLimits son los topes de la cuota de una carpeta rw según c.
func (c ShareConfig) shareLimits() hostshare.Limits {
	tope := func(v, def int64) int64 {
		switch {
		case v == 0:
			return def
		case v < 0:
			return 0 // sin tope
		}
		return v
	}
	return hostshare.Limits{
		MaxBytes: tope(c.MaxBytes, DefaultShareMaxBytes),
		MaxFiles: tope(c.MaxFiles, DefaultShareMaxFiles),
		MinFree:  tope(c.MinFreeBytes, DefaultShareMinFree),
	}
}

// Errores con código propio en el API.
var (
	// ErrSharesCommit: una máquina con carpetas compartidas no se convierte en
	// snapshot (409).
	ErrSharesCommit = errors.New("machines with shared folders cannot be committed")
	// ErrShareRequest: la petición de carpetas no vale (400).
	ErrShareRequest = errors.New("invalid share")
)

// SetShareConfig fija de dónde lee el manager su configuración de carpetas. Se
// consulta en cada arranque: cambiar daemon.share_roots no pide reiniciar.
func (m *Manager) SetShareConfig(f func() ShareConfig) { m.shareCfg = f }

func (m *Manager) shareConfig() ShareConfig {
	var c ShareConfig
	if m.shareCfg != nil {
		c = m.shareCfg()
	}
	if c.CopyMaxBytes <= 0 {
		c.CopyMaxBytes = DefaultShareCopyMax
	}
	return c
}

// ShareRoots devuelve los directorios permitidos, para GET /info.
func (m *Manager) ShareRoots() []string { return m.shareConfig().Roots }

// ── subidas del modo copy ────────────────────────────────────────────────────

const (
	// maxPendingUploads acota las subidas que aún nadie ha usado: cada una es un
	// ext4 de hasta CopyMaxBytes en el disco del daemon.
	maxPendingUploads = 8
	// uploadTTL es cuánto vive una subida sin usar.
	uploadTTL = time.Hour
)

var reUploadID = lazyre.New(`^[0-9a-f]{32}$`)

func (m *Manager) uploadsDir() string          { return filepath.Join(m.root, "shares", "uploads") }
func (m *Manager) uploadPath(id string) string { return filepath.Join(m.uploadsDir(), id+".ext4") }
func shareImagePath(dir string, i int) string {
	return filepath.Join(dir, "share"+strconv.Itoa(i)+".ext4")
}
func (m *Manager) uploadTreePath(id string) string { return filepath.Join(m.uploadsDir(), id+".tree") }

// StageShareUpload recibe el tar de una carpeta, lo valida y construye su ext4.
// Devuelve el id con el que pedirla al arrancar una máquina.
func (m *Manager) StageShareUpload(ctx context.Context, r io.Reader) (*api.ShareUpload, error) {
	cfg := m.shareConfig()
	dir := m.uploadsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// Check-and-reserve bajo un solo cerrojo (M-19): sin esto, N subidas a la
	// vez leerían todas el mismo recuento antes de que ninguna terminara su
	// ext4, y las N pasarían el tope. uploadReserved cuenta las que ya pasaron
	// la comprobación pero aún no tienen fichero (o fallaron y no lo tendrán).
	m.uploadMu.Lock()
	m.gcUploads()
	if n := m.pendingUploads() + m.uploadReserved; n >= maxPendingUploads {
		m.uploadMu.Unlock()
		return nil, fmt.Errorf("%w: %d uploads are waiting to be used; start machines with them or wait for them to expire",
			ErrShareRequest, n)
	}
	m.uploadReserved++
	m.uploadMu.Unlock()
	defer func() {
		m.uploadMu.Lock()
		m.uploadReserved--
		m.uploadMu.Unlock()
	}()

	b := make([]byte, 16)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	tree := m.uploadTreePath(id)
	if err := os.Mkdir(tree, 0o700); err != nil {
		return nil, err
	}
	// El árbol extraído no sobrevive a esta llamada, salga bien o mal: lo que
	// queda es el ext4.
	defer os.RemoveAll(tree)

	// Con margen para las cabeceras del tar (hasta 1,5 KiB por entrada, con
	// relleno y nombres largos): el tope que importa, el del contenido, lo
	// aplica Extract.
	limit := cfg.CopyMaxBytes + int64(hostshare.MaxCopyEntries)*1536 + 64<<20
	body := &countingReader{r: io.LimitReader(r, limit)}
	st, err := hostshare.Extract(body, tree, cfg.CopyMaxBytes)
	if err != nil {
		if body.n >= limit {
			// El tar se cortó en el tope del cuerpo: decir "EOF inesperado"
			// mandaría a buscar un fallo de red.
			err = fmt.Errorf("%w: the archive is larger than %d MiB", hostshare.ErrTooLarge, limit>>20)
		}
		return nil, fmt.Errorf("%w: %w", ErrShareRequest, err)
	}

	img := m.uploadPath(id)
	if err := buildShareImage(ctx, tree, img, st); err != nil {
		_ = os.Remove(img)
		return nil, err
	}
	fi, err := os.Stat(img)
	if err != nil {
		return nil, err
	}
	return &api.ShareUpload{ID: id, Bytes: st.Bytes, Files: st.Files, Dirs: st.Dirs, Links: st.Symlinks,
		ImageBytes: fi.Size()}, nil
}

// countingReader cuenta lo leído.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// buildShareImage construye el ext4 de una copia con el contenido de tree.
//
// Sin journal (se monta en solo lectura, y con noload) y del tamaño justo con
// holgura: lo que ocupan los datos en bloques de 4 KiB, más un 15 % y 16 MiB de
// metadatos. Si aun así no cabe, se reintenta una vez con el doble.
//
// Se construye en un .tmp AL LADO de img y se publica con durable.Renombrar
// (fsync del fichero + rename + fsync del directorio): sin eso, "el ext4 ya
// está en img" no implica que esté completo ni que el rename haya llegado a
// disco, y una carpeta compartida corrupta se monta en modo RO dentro de
// cada microVM que la use sin un error que señale la causa.
func buildShareImage(ctx context.Context, tree, img string, st hostshare.CopyStats) error {
	inodes := int64(st.Entries()) + 256
	mib := (st.Blocks*4096*115/100 + inodes*256 + 16<<20 + 1<<20 - 1) >> 20
	if mib < 16 {
		mib = 16
	}
	tmp := img + ".tmp"
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		_ = os.Remove(tmp)
		if err := os.WriteFile(tmp, nil, 0o600); err != nil {
			return err
		}
		if err := os.Truncate(tmp, mib<<20); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		// El plazo mata a mke2fs si se atasca: un proceso colgado aquí dejaría
		// la subida sin respuesta y el fichero a medias.
		cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		out, err := e2fsCmd(cctx, "mkfs.ext4", "-q", "-F", "-b", "4096", "-I", "256", "-m", "0",
			"-N", strconv.FormatInt(inodes, 10), "-O", "^has_journal",
			"-E", "root_owner=0:0,"+opcionesMkfsNuevo, "-L", "kling-share", "-d", tree, tmp).CombinedOutput()
		cancel()
		if err == nil {
			if err := durable.Renombrar(tmp, img); err != nil {
				_ = os.Remove(tmp)
				return err
			}
			return nil
		}
		lastErr = fmt.Errorf("building the share image: %v: %s", err, bytes.TrimSpace(out))
		mib *= 2
	}
	_ = os.Remove(tmp)
	return lastErr
}

func (m *Manager) pendingUploads() int {
	ents, _ := os.ReadDir(m.uploadsDir())
	n := 0
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".ext4") {
			n++
		}
	}
	return n
}

// uploadTmpGrace es cuánto tarda el barrido periódico en tirar un .tree o un
// .tmp: una subida en curso los tiene (el árbol que se extrae, el ext4 que se
// construye), así que no se tiran en cuanto aparecen; pero tampoco hace falta
// esperar la hora de uploadTTL para algo que ya no avanza.
const uploadTmpGrace = 15 * time.Minute

// esTemporalDeSubida dice si name es un resto de una subida a medias: el árbol
// extraído (.tree) o el ext4 a medio construir (.tmp).
func esTemporalDeSubida(name string) bool {
	return strings.HasSuffix(name, ".tree") || strings.HasSuffix(name, ".tmp")
}

// inicioDelProceso es cuándo arrancó este daemon: un .tree o .tmp más viejo es
// de una vida anterior y ninguna subida lo está usando.
var inicioDelProceso = time.Now()

// gcUploads borra las subidas que nadie usó a tiempo y los árboles y ext4
// a medias que dejó una subida interrumpida (un daemon que murió a mitad). Los
// temporales no esperan a uploadTTL: los de antes de arrancar este daemon se
// tiran en la primera vuelta del vigilante (ninguna subida puede estar en
// curso con ellos), y los demás pasada uploadTmpGrace sin tocarse.
func (m *Manager) gcUploads() {
	ents, err := os.ReadDir(m.uploadsDir())
	if err != nil {
		return
	}
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		edad := time.Since(fi.ModTime())
		if esTemporalDeSubida(e.Name()) {
			if edad < uploadTmpGrace && !fi.ModTime().Before(inicioDelProceso) {
				continue
			}
		} else if edad < uploadTTL {
			continue
		}
		_ = os.RemoveAll(filepath.Join(m.uploadsDir(), e.Name()))
	}
}

// ── validación ───────────────────────────────────────────────────────────────

// resolvedShare es una carpeta pedida, ya validada.
type resolvedShare struct {
	att    api.ShareAttachment
	upload string // copy: el ext4 subido, que se mueve al directorio de la máquina
}

// resolveShares valida las carpetas de una petición contra los volúmenes que
// ya se van a montar.
//
// ctx puede traer las carpetas de las aristas share de un grafo
// (conCarpetasGrafo): esas se aceptan en ro y rw sin estar bajo
// daemon.share_roots, porque las crea y las guarda el daemon. Solo el código
// de los grafos las pone; ninguna petición de fuera llega con ellas.
func (m *Manager) resolveShares(ctx context.Context, req api.RunRequest, vols []resolvedVolume) ([]resolvedShare, error) {
	if len(req.Shares) == 0 {
		return nil, nil
	}
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrShareRequest, fmt.Sprintf(format, a...))
	}
	if len(req.Shares) > share.MaxShares {
		return nil, bad("%d shared folders requested; the maximum is %d", len(req.Shares), share.MaxShares)
	}
	mounts := map[string]bool{}
	for _, v := range vols {
		mounts[v.mount] = true
	}
	var cfg *ShareConfig
	copies := 0
	out := make([]resolvedShare, 0, len(req.Shares))
	for _, s := range req.Shares {
		mode := s.Mode
		if mode == "" {
			mode = share.ModeCopy
		}
		if err := share.ValidMount(s.Mount); err != nil {
			return nil, bad("%v", err)
		}
		if mounts[s.Mount] {
			return nil, bad("%s is already used by a volume or another share", s.Mount)
		}
		for mp := range mounts {
			if strings.HasPrefix(s.Mount, mp+"/") || strings.HasPrefix(mp, s.Mount+"/") {
				return nil, bad("%s and %s are nested: one would hide the other", s.Mount, mp)
			}
		}
		mounts[s.Mount] = true

		rs := resolvedShare{att: api.ShareAttachment{Mode: mode, Mount: s.Mount}}
		switch mode {
		case share.ModeCopy:
			if !reUploadID.MatchString(s.Upload) {
				return nil, bad("mode copy needs an upload id (POST /shares/uploads); got %q", s.Upload)
			}
			p := m.uploadPath(s.Upload)
			fi, err := os.Stat(p)
			if err != nil {
				return nil, bad("upload %s not found (expired, already used, or never finished)", s.Upload)
			}
			rs.upload = p
			// Lo que el cliente dijo que subía: solo para enseñarlo.
			rs.att.Source = s.Source
			rs.att.ImageBytes = fi.Size()
			copies++
		case share.ModeRO, share.ModeRW:
			if carpetaDeGrafo(ctx, s.Source) {
				// La del grafo: ya es absoluta, limpia y del daemon.
				rs.att.Source = s.Source
				if fi, err := os.Stat(s.Source); err == nil {
					recordarIdent(s.Source, fi)
				}
				break
			}
			if cfg == nil {
				c := m.shareConfig()
				cfg = &c
			}
			src, err := m.liveSource(s.Source, cfg.Roots)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", ErrShareRequest, err)
			}
			rs.att.Source = src
		default:
			return nil, bad("invalid mode %q: use copy, ro or rw", s.Mode)
		}
		// Por dónde va: virtio-fs solo si se pide (o lo pide el daemon por
		// defecto); carpetasAntesDeArrancar lo confirma con el VMM al arrancar.
		switch s.Transport {
		case "", share.TransportFUSE, share.TransportVirtioFS:
		default:
			return nil, bad("invalid share transport %q: use virtiofs or fuse", s.Transport)
		}
		if s.Transport != "" && mode == share.ModeCopy {
			return nil, bad("%s: a copy share has no transport (virtiofs and fuse are for ro and rw)", s.Mount)
		}
		if mode != share.ModeCopy {
			t, err := transporteCarpeta(s.Transport)
			if err != nil {
				return nil, fmt.Errorf("%w: %s: %v", ErrShareRequest, s.Mount, err)
			}
			rs.att.Transport = t
		}
		out = append(out, rs)
	}
	// Cada copia es un disco más; con los volúmenes, el invitado tiene un
	// número limitado de dispositivos.
	if len(vols)+copies > maxDataDisks {
		return nil, bad("%d volumes plus %d copied folders: a machine takes at most %d disks between both",
			len(vols), copies, maxDataDisks)
	}
	return out, nil
}

// claveCarpetasGrafo es la clave de contexto de las carpetas de un grafo que
// puede montar el nodo que se arranca. Sin exportar: solo instanciarNodo la
// pone.
type claveCarpetasGrafo struct{}

// conCarpetasGrafo marca en ctx las carpetas (rutas exactas) que el nodo que
// se va a arrancar puede montar en vivo sin pasar por daemon.share_roots.
func conCarpetasGrafo(ctx context.Context, carpetas []string) context.Context {
	if len(carpetas) == 0 {
		return ctx
	}
	return context.WithValue(ctx, claveCarpetasGrafo{}, append([]string(nil), carpetas...))
}

// carpetaDeGrafo dice si src es, exactamente, una de las carpetas de grafo
// que ctx permite.
func carpetaDeGrafo(ctx context.Context, src string) bool {
	if ctx == nil || src == "" {
		return false
	}
	carpetas, _ := ctx.Value(claveCarpetasGrafo{}).([]string)
	for _, c := range carpetas {
		if c == src {
			return true
		}
	}
	return false
}

// maxDataDisks es el máximo de discos de datos (volúmenes + copias) por máquina.
const maxDataDisks = 8

// liveSource valida el directorio de una carpeta viva y lo devuelve resuelto.
func (m *Manager) liveSource(src string, roots []string) (string, error) {
	if len(roots) == 0 {
		return "", errors.New("live shares (ro, rw) are disabled on this daemon.\n" +
			"Allow a host directory with `kling config set daemon.share_roots /path/to/dir` " +
			"(as the user the daemon runs as: sudo on Linux) or KLING_SHARE_ROOTS, or use mode copy")
	}
	if src == "" || !filepath.IsAbs(src) {
		return "", fmt.Errorf("a live share needs an absolute path on the daemon host, got %q", src)
	}
	real, err := filepath.EvalSymlinks(src)
	if err != nil {
		return "", fmt.Errorf("share source %s: %w", src, err)
	}
	// Lstat: real ya no lleva enlaces; si ahora es uno, se ha cambiado.
	fi, err := os.Lstat(real)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("share source %s is not a directory", src)
	}
	// Nada que contenga la raíz de datos de kindling ni esté dentro de ella:
	// ahí están los volúmenes, los snapshots y las máquinas de todos.
	if dataRoot, err := filepath.EvalSymlinks(m.root); err == nil {
		if within(dataRoot, real) {
			return "", fmt.Errorf("%s contains kindling's data root (%s) and cannot be shared", src, m.root)
		}
		if within(real, dataRoot) {
			return "", fmt.Errorf("%s is inside kindling's data root (%s) and cannot be shared", src, m.root)
		}
	}
	for _, r := range roots {
		rr, err := filepath.EvalSymlinks(r)
		if err != nil {
			continue
		}
		if within(real, rr) {
			recordarIdent(real, fi)
			return real, nil
		}
	}
	return "", fmt.Errorf("%s is not under any allowed share root (daemon.share_roots: %s)",
		src, strings.Join(roots, ", "))
}

// identCarpetas guarda, por ruta, el dev/ino del directorio que se validó al
// pedir la carpeta. attachOnce vuelve a abrirla en cada attach, thaw o
// reinicio, y os.OpenRoot sigue enlaces: sin comparar, un
// `mv proj proj.old; ln -s /etc proj` servía /etc. Vive lo que el daemon: tras
// reiniciarlo, el primer attach revalida la ruta (ver comprobarCarpeta).
var identCarpetas sync.Map // ruta -> hostshare.Ident

func recordarIdent(ruta string, fi os.FileInfo) {
	if id, ok := hostshare.IdentOf(fi); ok {
		identCarpetas.Store(ruta, id)
	}
}

// comprobarCarpeta dice si lo que srv abrió para s es el directorio que se
// validó. Sin identidad guardada (el daemon se reinició) vuelve a pasar la
// política: las carpetas de grafo están en la raíz de datos y las demás, bajo
// share_roots y fuera de ella; y lo abierto tiene que ser lo que hay ahora en
// la ruta resuelta.
func (m *Manager) comprobarCarpeta(s api.ShareAttachment, srv *hostshare.Server) error {
	got, err := srv.Ident()
	if err != nil {
		return fmt.Errorf("checking %s: %w", s.Source, err)
	}
	if v, ok := identCarpetas.Load(s.Source); ok {
		if v.(hostshare.Ident) != got {
			return fmt.Errorf("%s is no longer the directory that was shared (it was replaced or turned into a symlink); "+
				"run the machine again to share what is there now", s.Source)
		}
		return nil
	}
	real, err := filepath.EvalSymlinks(s.Source)
	if err != nil {
		return fmt.Errorf("share source %s: %w", s.Source, err)
	}
	dataRoot, err := filepath.EvalSymlinks(m.root)
	if err != nil {
		return err
	}
	if within(s.Source, m.root) || within(s.Source, dataRoot) {
		// De un grafo: la creó el daemon y tiene que seguir dentro.
		if !within(real, dataRoot) {
			return fmt.Errorf("%s now points outside kindling's data root (%s)", s.Source, real)
		}
	} else if real, err = m.liveSource(s.Source, m.shareConfig().Roots); err != nil {
		return err
	}
	fi, err := os.Lstat(real)
	if err != nil {
		return err
	}
	if id, ok := hostshare.IdentOf(fi); !ok || id != got || !fi.IsDir() {
		return fmt.Errorf("%s changed while it was being opened", s.Source)
	}
	identCarpetas.Store(s.Source, got)
	return nil
}

// within dice si p es dir o está dentro de dir (rutas ya resueltas).
func within(p, dir string) bool {
	if p == dir || dir == "/" {
		return true
	}
	return strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// placeCopies mueve los ext4 subidos al directorio de la máquina y devuelve los
// discos que hay que enganchar detrás de los volúmenes. La subida se consume:
// una segunda máquina con el mismo id no la encuentra.
func (m *Manager) placeCopies(dir string, shares []resolvedShare) ([]resolvedVolume, error) {
	var out []resolvedVolume
	for i, s := range shares {
		if s.upload == "" {
			continue
		}
		dst := shareImagePath(dir, i)
		// Se cede antes de moverla al directorio de la máquina, que ya es del
		// VMM: ahí un chown por ruta seguiría un enlace plantado en dst (R3-4).
		if err := m.priv.OwnNoFollow(s.upload); err != nil {
			return nil, err
		}
		if err := os.Rename(s.upload, dst); err != nil {
			return nil, fmt.Errorf("taking upload for %s: %w", s.att.Mount, err)
		}
		out = append(out, resolvedVolume{path: dst, mount: s.att.Mount, readOnly: true})
	}
	return out, nil
}

// copyImages son los ext4 de las copias de una máquina, en orden de disco.
func (m *Manager) copyImages(mc *api.Machine) []string {
	var out []string
	for i, s := range mc.Shares {
		if !s.Live() {
			out = append(out, shareImagePath(m.dir(mc.ID), i))
		}
	}
	return out
}

func hasLiveShares(mc *api.Machine) bool {
	for _, s := range mc.Shares {
		if s.Live() {
			return true
		}
	}
	return false
}

// ── carpetas vivas: el supervisor ────────────────────────────────────────────

// shareSup lleva las conexiones de las carpetas vivas de cada máquina.
//
// Una goroutine por carpeta: hace attach, sirve la sesión mientras dure y, si
// se corta con la máquina corriendo, vuelve a intentarlo. Congelar, parar y
// borrar paran las goroutines ANTES de tocar el VMM (stop), y congelar además
// impide que el vigilante las vuelva a lanzar mientras dura (hold).
type shareSup struct {
	mu   sync.Mutex
	runs map[string]*shareRun
	held map[string]bool
	// drained: el daemon se apaga (drainShares) y no se lanza ninguna más.
	drained bool
	// cuotas son las cuotas de las carpetas rw vivas, por carpeta del host:
	// las máquinas que montan rw la misma (los nodos de una arista share de un
	// grafo, o dos -share del mismo directorio) gastan de una sola, no de una
	// cada una.
	cuotas map[string]*cuotaComun
}

// cuotaComun es la cuota de una carpeta y cuántas carpetas vivas la usan.
type cuotaComun struct {
	q    *hostshare.Quota
	refs int
}

// cuotaLocked devuelve la cuota de la carpeta src, creándola con los topes
// lim si nadie la usa. Empieza (o sube a) lo más que haya guardado cualquiera
// de las máquinas que la montan: cada una guarda el total de la carpeta. Con
// sup.mu tomado.
func (sup *shareSup) cuotaLocked(src string, lim hostshare.Limits, bytes, files int64) *hostshare.Quota {
	if sup.cuotas == nil {
		sup.cuotas = map[string]*cuotaComun{}
	}
	c := sup.cuotas[src]
	if c == nil {
		c = &cuotaComun{q: hostshare.NewQuota(lim)}
		c.q.SetUsage(bytes, files)
		sup.cuotas[src] = c
	} else {
		c.q.RaiseUsage(bytes, files)
	}
	c.refs++
	return c.q
}

// soltarCuotas suelta las cuotas de las carpetas de run (su ejecución acabó).
// Una segunda llamada no hace nada.
func (sup *shareSup) soltarCuotas(run *shareRun) {
	sup.mu.Lock()
	defer sup.mu.Unlock()
	for _, src := range run.cuotas {
		if c := sup.cuotas[src]; c != nil {
			if c.refs--; c.refs <= 0 {
				delete(sup.cuotas, src)
			}
		}
	}
	run.cuotas = nil
}

type shareRun struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
	tags   []*shareTag
	// cuotas son las carpetas cuya cuota común usa (shareSup.cuotas): se
	// sueltan al acabar.
	cuotas []string
	// done se cierra cuando todas sus goroutines han terminado (la máquina dejó
	// de correr, o un error permanente). Una ejecución terminada se puede
	// sustituir por otra.
	done chan struct{}
	// drain, al cerrarse, termina sus sesiones con un cierre ordenado
	// (share.ServeDrain) y sus bucles no reconectan.
	drain     chan struct{}
	drainOnce sync.Once
}

func (r *shareRun) startDrain() { r.drainOnce.Do(func() { close(r.drain) }) }

// permanent dice si alguna de sus carpetas acabó en un error que no se arregla
// reintentando: el vigilante no la relanza sola.
func (r *shareRun) permanent() bool {
	for _, t := range r.tags {
		select {
		case <-t.first:
			if t.permErr != nil {
				return true
			}
		default:
		}
	}
	return false
}

// shareTag es el estado de UNA carpeta viva.
type shareTag struct {
	tag int
	mu  sync.Mutex
	// status: "attached", "detached" o "error: ...".
	status string
	// via es por dónde va la sesión que hay (o la última): share.TransportVirtioFS
	// o "" (FUSE por el agente). Lo que se enseña como Transport.
	via string
	// first se cierra en el primer attach o en el primer error permanente.
	first     chan struct{}
	firstOnce sync.Once
	permErr   error
	// quota es la cuota de la carpeta si es rw: la comparten todas las
	// reconexiones, y empieza en lo que se guardó la última vez
	// (guardarUsoShares).
	quota *hostshare.Quota
}

func (t *shareTag) set(status string) {
	t.mu.Lock()
	t.status = status
	t.mu.Unlock()
}

func (t *shareTag) get() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status
}

func (t *shareTag) attached(via string) {
	t.mu.Lock()
	t.status, t.via = "attached", via
	t.mu.Unlock()
}

func (t *shareTag) getVia() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.via
}

func (t *shareTag) settle(err error) {
	t.firstOnce.Do(func() {
		t.permErr = err
		close(t.first)
	})
}

func newShareSup() *shareSup {
	return &shareSup{runs: map[string]*shareRun{}, held: map[string]bool{}}
}

// sup devuelve el supervisor, creándolo la primera vez: así también lo tiene un
// Manager construido a mano (los tests).
func (m *Manager) sup() *shareSup {
	m.sharesOnce.Do(func() {
		if m.shares == nil {
			m.shares = newShareSup()
		}
	})
	return m.shares
}

// startShares lanza las conexiones de las carpetas vivas de id si no corren ya.
// No hace nada si la máquina no corre, no tiene carpetas vivas o está retenida.
func (m *Manager) startShares(id string) { m.startSharesIf(id, true) }

func (m *Manager) startSharesIf(id string, afterPermanent bool) {
	mc, ok := m.get(id)
	if !ok || mc.State != api.StateRunning || !hasLiveShares(mc) {
		return
	}
	sup := m.sup()
	sup.mu.Lock()
	defer sup.mu.Unlock()
	if sup.held[id] || sup.drained {
		return
	}
	if r := sup.runs[id]; r != nil {
		select {
		case <-r.done:
			if r.permanent() && !afterPermanent {
				return
			}
		default:
			return // sigue corriendo
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := &shareRun{cancel: cancel, done: make(chan struct{}), drain: make(chan struct{})}
	lim := m.shareConfig().shareLimits()
	for tag, s := range mc.Shares {
		if !s.Live() {
			continue
		}
		t := &shareTag{tag: tag, status: "detached", first: make(chan struct{})}
		if s.Mode == share.ModeRW {
			src := filepath.Clean(s.Source)
			t.quota = sup.cuotaLocked(src, lim, s.UsedBytes, s.UsedFiles)
			run.cuotas = append(run.cuotas, src)
		}
		run.tags = append(run.tags, t)
		run.wg.Add(1)
		go func(s api.ShareAttachment) {
			defer run.wg.Done()
			m.shareLoop(ctx, run.drain, id, s, t)
		}(s)
	}
	go func() {
		run.wg.Wait()
		sup.soltarCuotas(run)
		close(run.done)
	}()
	if hayCuota(run) {
		go m.puntosControlCuota(id, run, cadaPuntoControlCuota)
	}
	sup.runs[id] = run
}

// cadaPuntoControlCuota es cada cuánto se apunta en la máquina lo que lleva
// gastado la cuota de sus carpetas rw mientras corre. Variable para los tests.
var cadaPuntoControlCuota = 2 * time.Second

// hayCuota dice si alguna carpeta de run lleva cuota.
func hayCuota(run *shareRun) bool {
	for _, t := range run.tags {
		if t.quota != nil {
			return true
		}
	}
	return false
}

// puntosControlCuota apunta, una vez por intervalo cada, lo gastado en las
// carpetas rw de run (guardarUsoShares, que solo persiste si cambió) hasta que
// la ejecución acaba. Sin esto se apuntaba solo al drenar (congelar, parar,
// apagar el daemon): un kill -9 del daemon o un corte de luz perdían todo lo
// gastado desde entonces, y el daemon siguiente daba esa parte de la cuota otra
// vez. Ahora lo más que se pierde es lo de un intervalo.
func (m *Manager) puntosControlCuota(id string, run *shareRun, cada time.Duration) {
	t := time.NewTicker(cada)
	defer t.Stop()
	for {
		select {
		case <-run.done:
			return
		case <-t.C:
		}
		// Una ejecución que ya no es la de id (la pararon y hay otra) no
		// apunta: la nueva empezó desde lo último que dejó esta y sigue sola.
		sup := m.sup()
		sup.mu.Lock()
		actual := sup.runs[id] == run
		sup.mu.Unlock()
		if !actual {
			return
		}
		m.guardarUsoShares(id, run)
	}
}

// drainSharesOf cierra en orden las conexiones de id (lo que está en vuelo
// contesta; lo nuevo, el invitado lo repite con la sesión siguiente) y espera a
// que terminen, como mucho shareDrainWait; después corta a secas. Es lo que usa
// congelar: el invitado sigue vivo y vuelve a conectarse al descongelar, y un
// corte seco le daba EIO en lo que tuviera en vuelo.
func (m *Manager) drainSharesOf(id string) {
	sup := m.sup()
	sup.mu.Lock()
	run := sup.runs[id]
	delete(sup.runs, id)
	sup.mu.Unlock()
	if run == nil {
		return
	}
	run.startDrain()
	select {
	case <-run.done:
	case <-time.After(shareDrainWait):
		log.Printf("%s: live shares did not close in %s; cutting them", id, shareDrainWait)
	}
	run.cancel()
	m.esperarCorte(id, run)
}

// stopShares corta las conexiones de id y espera a que terminen. Lo que el
// invitado tuviera en vuelo recibe EIO: es para cuando la máquina muere.
func (m *Manager) stopShares(id string) {
	sup := m.sup()
	sup.mu.Lock()
	run := sup.runs[id]
	delete(sup.runs, id)
	sup.mu.Unlock()
	if run == nil {
		return
	}
	run.cancel()
	m.esperarCorte(id, run)
}

// esperarCorte espera, como mucho shareCutWait, a que terminen las goroutines
// de run ya cortadas, y apunta lo que gastó su cuota. Sin plazo, una operación
// atascada en el host (una carpeta en un NFS o un SMB que no contesta: la
// llamada al sistema no vuelve, y la sesión espera a sus operaciones en vuelo)
// dejaba colgados stop, freeze y rm. Pasado el plazo se abandonan: terminan
// solas cuando el host conteste, y su cuota la suelta la goroutine de run.done.
func (m *Manager) esperarCorte(id string, run *shareRun) {
	select {
	case <-run.done:
	case <-time.After(shareCutWait):
		log.Printf("%s: live shares still busy %s after cutting them (a host folder that does not answer?); not waiting for them", id, shareCutWait)
	}
	m.guardarUsoShares(id, run)
}

// shareCutWait es lo más que se espera a que terminen las carpetas vivas ya
// cortadas. Variable para los tests.
var shareCutWait = 5 * time.Second

// shareDrainWait es lo más que se espera a que las carpetas vivas cierren
// ordenadamente, al apagar o al congelar (el servidor corta a los 3 s como
// mucho).
const shareDrainWait = 5 * time.Second

// drainShares cierra ordenadamente todas las carpetas vivas y espera a que
// terminen, como mucho wait. Lo llama el apagado del daemon: sin él el proceso
// salía con las sesiones abiertas y el invitado recibía EIO en lo que tuviera
// en vuelo (un proceso escribiendo en la carpeta moría en cada reinicio). Con
// el cierre ordenado lo que estaba en vuelo contesta y lo nuevo se repite con
// la sesión que abra el daemon siguiente.
func (m *Manager) drainShares(wait time.Duration) {
	sup := m.sup()
	sup.mu.Lock()
	sup.drained = true
	runs := make(map[string]*shareRun, len(sup.runs))
	for id, r := range sup.runs {
		r.startDrain()
		runs[id] = r
	}
	sup.mu.Unlock()
	// La cuenta de las cuotas se guarda pase lo que pase: el daemon siguiente
	// sigue desde ahí. Lo que se escriba después de guardarla (una sesión que
	// no cerró a tiempo) no cuenta: como mucho lo de shareDrainWait.
	defer func() {
		for id, r := range runs {
			m.guardarUsoShares(id, r)
		}
	}()
	limite := time.After(wait)
	for _, r := range runs {
		select {
		case <-r.done:
		case <-limite:
			log.Printf("shutdown: live shares did not close in %s; the guest may see EIO", wait)
			return
		}
	}
}

// guardarUsoShares apunta en la máquina lo que lleva gastado la cuota de cada
// carpeta rw de run, para que la ejecución siguiente (al descongelar, arrancar
// o con otro daemon) siga desde ahí: si no, cada thaw daba la cuota entera
// otra vez, y el gateway congela por inactividad. Copia el slice: Shares no se
// modifica en su sitio (doc.go).
func (m *Manager) guardarUsoShares(id string, run *shareRun) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mc := m.byID[id]
	if mc == nil {
		return
	}
	var nuevo []api.ShareAttachment
	for _, t := range run.tags {
		if t.quota == nil || t.tag < 0 || t.tag >= len(mc.Shares) {
			continue
		}
		b, f := t.quota.Usage()
		if s := mc.Shares[t.tag]; s.UsedBytes == b && s.UsedFiles == f {
			continue
		}
		if nuevo == nil {
			nuevo = append([]api.ShareAttachment(nil), mc.Shares...)
		}
		nuevo[t.tag].UsedBytes, nuevo[t.tag].UsedFiles = b, f
	}
	if nuevo != nil {
		mc.Shares = nuevo
		m.persist()
	}
}

// holdShares impide que se vuelvan a lanzar (congelar). releaseShares lo
// levanta y, si la máquina sigue corriendo (congelar falló), las relanza.
func (m *Manager) holdShares(id string) {
	m.sup().mu.Lock()
	m.sup().held[id] = true
	m.sup().mu.Unlock()
}

func (m *Manager) releaseShares(id string) {
	m.sup().mu.Lock()
	delete(m.sup().held, id)
	m.sup().mu.Unlock()
	m.startShares(id)
}

// ensureShares lanza las que falten. Lo llama el vigilante: tras reiniciar el
// daemon, las máquinas readoptadas recuperan sus carpetas por aquí.
func (m *Manager) ensureShares() {
	m.mu.RLock()
	var ids []string
	for id, mc := range m.byID {
		if mc.State == api.StateRunning && hasLiveShares(mc) {
			ids = append(ids, id)
		}
	}
	m.mu.RUnlock()
	for _, id := range ids {
		m.startSharesIf(id, false)
	}
}

// waitShares espera al primer attach de todas las carpetas vivas de id. Un
// error permanente (agente viejo, kernel sin FUSE) se devuelve en el acto.
func (m *Manager) waitShares(ctx context.Context, id string, timeout time.Duration) error {
	m.sup().mu.Lock()
	run := m.sup().runs[id]
	m.sup().mu.Unlock()
	if run == nil {
		return nil
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for _, t := range run.tags {
		select {
		case <-t.first:
			if t.permErr != nil {
				return t.permErr
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("shared folder %d was not attached within %s (%s); does the image have a guest agent (kling-guest)?",
				t.tag, timeout, t.get())
		}
	}
	return nil
}

// shareStatus es el estado de las carpetas vivas de id, por tag.
func (m *Manager) shareStatus(id string) map[int]string {
	m.sup().mu.Lock()
	run := m.sup().runs[id]
	m.sup().mu.Unlock()
	out := map[int]string{}
	if run == nil {
		return out
	}
	for _, t := range run.tags {
		out[t.tag] = t.get()
	}
	return out
}

// shareUso es lo que lleva cada carpeta rw de id ahora, por tag.
func (m *Manager) shareUso(id string) map[int][2]int64 {
	m.sup().mu.Lock()
	run := m.sup().runs[id]
	m.sup().mu.Unlock()
	out := map[int][2]int64{}
	if run == nil {
		return out
	}
	for _, t := range run.tags {
		if t.quota != nil {
			b, f := t.quota.Usage()
			out[t.tag] = [2]int64{b, f}
		}
	}
	return out
}

// shareVias es por dónde va cada carpeta viva de id ahora (shareTag.via).
func (m *Manager) shareVias(id string) map[int]string {
	m.sup().mu.Lock()
	run := m.sup().runs[id]
	m.sup().mu.Unlock()
	out := map[int]string{}
	if run == nil {
		return out
	}
	for _, t := range run.tags {
		out[t.tag] = t.getVia()
	}
	return out
}

// decorarShares copia las carpetas de out y rellena el estado de las vivas.
// Copia porque out comparte el slice con la máquina guardada.
func (m *Manager) decorarShares(out *api.Machine) {
	if len(out.Shares) == 0 {
		return
	}
	st, via, uso := map[int]string{}, map[int]string{}, map[int][2]int64{}
	if out.State == api.StateRunning && hasLiveShares(out) {
		st, via, uso = m.shareStatus(out.ID), m.shareVias(out.ID), m.shareUso(out.ID)
	}
	sh := make([]api.ShareAttachment, len(out.Shares))
	copy(sh, out.Shares)
	for i := range sh {
		if sh[i].Live() {
			sh[i].Status = st[i]
			if sh[i].Status == "" {
				sh[i].Status = "detached"
			}
			// Con sesión, el transporte es el de verdad: un agente anterior,
			// o un kernel sin virtio-fs, la tienen por FUSE aunque el VMM
			// diera el dispositivo.
			if sh[i].Status == "attached" {
				sh[i].Transport = via[i]
			}
			if u, ok := uso[i]; ok {
				sh[i].UsedBytes, sh[i].UsedFiles = u[0], u[1]
			}
		}
	}
	out.Shares = sh
}

// isClosed dice si el canal ya está cerrado, sin esperar.
func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// errPermanente marca un fallo de attach que no se arregla reintentando.
type errPermanente struct{ error }

func (e errPermanente) Unwrap() error { return e.error }

// shareLoop mantiene conectada una carpeta viva mientras la máquina corra.
func (m *Manager) shareLoop(ctx context.Context, drain <-chan struct{}, id string, s api.ShareAttachment, t *shareTag) {
	backoff := 200 * time.Millisecond
	for ctx.Err() == nil {
		mc, ok := m.get(id)
		if !ok || mc.State != api.StateRunning {
			t.set("detached")
			return
		}
		err := m.attachOnce(ctx, drain, mc, s, t)
		if ctx.Err() != nil || isClosed(drain) {
			t.set("detached")
			return
		}
		var perm errPermanente
		if errors.As(err, &perm) {
			t.set("error: " + err.Error())
			t.settle(err)
			log.Printf("%s: shared folder %s: %v", mc.Name, s.Mount, err)
			return
		}
		if err != nil {
			t.set("error: " + err.Error())
		} else {
			t.set("detached")
			backoff = 200 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return
		case <-drain:
			t.set("detached")
			return
		case <-time.After(backoff):
		}
		if backoff < 5*time.Second {
			backoff *= 2
		}
	}
}

// shareClient hace los attach. Sin reutilizar conexiones: cada una la secuestra
// su sesión.
var shareClient = guesthttp.New(&http.Transport{
	DisableKeepAlives:     true,
	ResponseHeaderTimeout: 30 * time.Second,
}, 0)

// attachOnce conecta la carpeta s con el agente de mc y la sirve hasta que la
// sesión se corta. nil = se sirvió y se cortó (hay que reconectar).
// Con drain cerrado la sesión acaba con un cierre ordenado (share.ServeDrain).
func (m *Manager) attachOnce(ctx context.Context, drain <-chan struct{}, mc *api.Machine, s api.ShareAttachment, t *shareTag) error {
	if !mc.Reachable() {
		return errors.New("the machine is not reachable yet")
	}
	srv, err := hostshare.Open(s.Source, s.Mode == share.ModeRO, mc.ID)
	if err != nil {
		return fmt.Errorf("opening %s: %w", s.Source, err)
	}
	defer srv.Close()
	srv.SetQuota(t.quota)
	if err := m.comprobarCarpeta(s, srv); err != nil {
		return errPermanente{err}
	}

	// Por virtio-fs (kling-hv) el agente monta y contesta 200, y la sesión va
	// a kling-hv; si no puede, 501 con HeaderTransport y se repite por FUSE.
	// Al revés, un agente que ya la tiene por virtio-fs (una máquina que el
	// daemon readoptó sin saberlo) pide virtio-fs. Un agente anterior ignora
	// Transport y monta por FUSE (101): se sirve por esa conexión, como antes.
	transporte := s.Transport
	var resp *http.Response
	for intento := 0; ; intento++ {
		resp, err = m.pedirAttach(ctx, mc, share.Attach{Tag: t.tag, Mount: s.Mount, Mode: s.Mode, Transport: transporte})
		if err != nil {
			return fmt.Errorf("talking to the guest agent: %w", err)
		}
		pide := resp.Header.Get(share.HeaderTransport)
		if resp.StatusCode == http.StatusOK && transporte == share.TransportVirtioFS && pide == share.TransportVirtioFS {
			resp.Body.Close()
			rwc, err := m.attachVirtioFS(ctx, mc, t.tag)
			if err != nil {
				return fmt.Errorf("connecting the virtio-fs share to kling-hv: %w", err)
			}
			return m.servirShare(ctx, drain, mc, s, t, srv, rwc, share.TransportVirtioFS)
		}
		if resp.StatusCode == http.StatusNotImplemented && intento == 0 {
			if transporte != "" && pide == "fuse" {
				resp.Body.Close()
				transporte = ""
				continue
			}
			if transporte == "" && pide == share.TransportVirtioFS {
				resp.Body.Close()
				transporte = share.TransportVirtioFS
				continue
			}
		}
		break
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		text := strings.TrimSpace(string(msg))
		// Sin la cabecera, quien contesta no es un agente que sepa de
		// carpetas: kling-guest anterior (404) o el puente MCP (un 400 suyo).
		// Un 5xx sin ella puede ser el reenvío de macOS antes de que el agente
		// escuche, y se reintenta.
		if resp.Header.Get(share.HeaderAgent) == "" && resp.StatusCode < 500 {
			return errPermanente{fmt.Errorf("the guest agent in image %q is too old for live shares (kindling v0.10); "+
				"rebuild the image with a current agent (kling image toolchain, kling image build -builder base, "+
				"or kindling-mcp for MCP images), or use mode copy", mc.Image)}
		}
		switch resp.StatusCode {
		case http.StatusNotImplemented:
			return errPermanente{fmt.Errorf("the guest cannot mount live shares: %s", text)}
		case http.StatusBadRequest, http.StatusConflict, http.StatusForbidden:
			return errPermanente{fmt.Errorf("the guest agent refused the share: %s", text)}
		case http.StatusBadGateway, http.StatusServiceUnavailable:
			// El agente aún no escucha (macOS: el reenvío acepta igual).
			return fmt.Errorf("the guest agent is not ready: %s", resp.Status)
		}
		return fmt.Errorf("guest agent: %s: %s", resp.Status, text)
	}
	rwc, ok := resp.Body.(io.ReadWriteCloser)
	if !ok {
		resp.Body.Close()
		return errors.New("the guest connection could not be taken over")
	}
	return m.servirShare(ctx, drain, mc, s, t, srv, rwc, "")
}

// pedirAttach hace POST /share/attach al agente de mc con a.
func (m *Manager) pedirAttach(ctx context.Context, mc *api.Machine, a share.Attach) (*http.Response, error) {
	body, _ := json.Marshal(a)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://"+mc.Addr(api.GuestPort)+share.AttachPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	// También por virtio-fs, aunque el agente conteste 200: uno anterior no
	// sabe de Transport y contesta 101, y sin esto no se podría tomar la
	// conexión.
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", share.Proto)
	return shareClient.Do(req)
}

// servirShare sirve la carpeta s por rwc hasta que la sesión se corta.
func (m *Manager) servirShare(ctx context.Context, drain <-chan struct{}, mc *api.Machine, s api.ShareAttachment,
	t *shareTag, srv *hostshare.Server, rwc io.ReadWriteCloser, via string) error {
	t.attached(via)
	t.settle(nil)
	err := srv.ServeDrain(ctx, drain, rwc)
	_ = rwc.Close()
	if err != nil && ctx.Err() == nil {
		log.Printf("%s: shared folder %s: session ended: %v", mc.Name, s.Mount, err)
	}
	return nil
}

// validarShareWait acota RunRequest.ShareWait.
func validarShareWait(n int) error {
	if n < 0 || n > share.MaxShares {
		return fmt.Errorf("%w: share_wait %d: use 0 to %d", ErrShareRequest, n, share.MaxShares)
	}
	return nil
}

// shareWaitDe es cuántas carpetas vivas espera el agente antes de lanzar el
// servicio: las pedidas en ShareWait o, sin él, las vivas de la máquina.
// Sin esto el servicio arrancaba antes de que el daemon conectara la
// carpeta: `node /app/server.js` fallaba una vez y un `node --watch` sin el
// fichero no se recuperaba.
func shareWaitDe(pedido int, atts []api.ShareAttachment) int {
	if pedido > 0 {
		return pedido
	}
	n := 0
	for _, s := range atts {
		if s.Live() {
			n++
		}
	}
	return n
}

// shareWaitBootArg es kling.shares=N en la línea del kernel. Un agente
// anterior lo ignora (avisa en la consola) y arranca el servicio sin esperar.
func shareWaitBootArg(n int) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf(" %s=%d", api.ShareWaitBootParam, n)
}
