//go:build !darwin

package machine

// Lo que toca el sistema en las copias de disco (ver cow.go): FICLONE, el
// almacén XFS o Btrfs por loop y los binds de su directorio dentro del jail.
// Linux.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/juan52878911/kindling/internal/durable"
)

// ioctlFICLONE es FICLONE (_IOW(0x94, 9, int)), igual en amd64 y arm64. Sin
// golang.org/x/sys: el núcleo no tiene dependencias externas.
const ioctlFICLONE = 0x40049409

// clonarFichero crea dst como un clon de src que comparte sus bloques
// (FICLONE): no copia nada, y cada fichero se separa del otro en cuanto
// alguno escribe. Falla sin dejar dst si el sistema de ficheros no clona
// (ext4: EOPNOTSUPP; ficheros en sistemas distintos: EXDEV).
func clonarFichero(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	e := clonarDescriptor(in, out)
	cerr := out.Close()
	if e != nil {
		_ = os.Remove(dst)
		return &os.PathError{Op: "ficlone", Path: dst, Err: e}
	}
	if cerr != nil {
		_ = os.Remove(dst)
		return cerr
	}
	return nil
}

// clonarDescriptor hace de out un clon de in (FICLONE entre descriptores ya
// abiertos). Es atómico: si falla, out sigue como estaba.
func clonarDescriptor(in, out *os.File) error {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, out.Fd(), ioctlFICLONE, in.Fd())
	if e != 0 {
		return e
	}
	return nil
}

// crearDestinoOverlay crea dst (O_EXCL|O_NOFOLLOW, ver copiarOverlayDesde)
// para el overlay abierto en in y, con reflink, lo clona con FICLONE. Dice si
// ya lo tiene o hay que copiarlo.
func crearDestinoOverlay(in *os.File, dst string, reflink bool) (*os.File, bool, error) {
	out, err := os.OpenFile(dst, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, false, err
	}
	return out, reflink && clonarDescriptor(in, out) == nil, nil
}

// probarReflink clona un fichero pequeño de srcDir a dstDir: la única forma
// fiable de saber si hay reflink entre los dos (el tipo de sistema de ficheros
// no basta: un XFS formateado sin reflink=1 no clona).
func probarReflink(srcDir, dstDir string) error {
	n := fmt.Sprintf(".cow-probe-%d", time.Now().UnixNano())
	src, dst := filepath.Join(srcDir, n), filepath.Join(dstDir, n+"-clone")
	defer os.Remove(src)
	defer os.Remove(dst)
	if err := os.WriteFile(src, make([]byte, 4096), 0o600); err != nil {
		return err
	}
	return clonarFichero(src, dst)
}

// nuevoAlmacen prepara (sin crear ni montar nada) el almacén de root.
func nuevoAlmacen(root string, priv *Privileges) *almacenCoW {
	// mountinfo da rutas absolutas y sin enlaces: con una raíz relativa o con
	// symlinks la comparación textual del punto de montaje nunca coincidiría.
	root = rutaCanonica(root)
	fs, errFS := fsDelAlmacen(root)
	a := &almacenCoW{
		root: root, fs: fs, img: filepath.Join(root, imgAlmacen(fs)), dir: filepath.Join(root, "cow"), priv: priv,
		errFS:  errFS,
		clonar: clonarFichero,
		copiar: func(ctx context.Context, src, dst string) error {
			if out, err := copiarDisco(ctx, src, dst); err != nil {
				return fmt.Errorf("%s", conSalida(err, out))
			}
			return nil
		},
		libreEn:   libreEnDir,
		desmontar: desmontarAlmacen,
		candidatos: func() []string {
			b, _ := os.ReadFile("/proc/filesystems")
			return ordenCandidatos(string(b), func(mkfs string) bool { return buscarE2fs(mkfs) != "" })
		},
	}
	// Las operaciones leen a.fs al llamarlas (con a.mu tomado): el tipo puede
	// cambiar si el primero no monta (crearYMontar).
	a.estaMontado = func(dir string) (bool, error) { return estaMontadoTipo(dir, a.fs) }
	a.libreAlmacen = func(dir string) (int64, int64, error) { return libreAlmacenDir(a.fs)(dir) }
	a.crear = func(ctx context.Context, img string, bytes int64) error {
		return crearImagenAlmacen(ctx, a.fs, img, bytes)
	}
	a.montar = func(ctx context.Context, img, dir string) error {
		return montarLoopAlmacen(ctx, a.fs, img, dir)
	}
	a.agrandar = func(ctx context.Context, img, dir string, bytes int64) error {
		return agrandarAlmacen(ctx, a.fs, img, dir, bytes)
	}
	a.directo = loopDirecto
	a.reconfigurar = func(fs string) {
		a.fs, a.img, a.errFS = fs, filepath.Join(root, imgAlmacen(fs)), nil
		a.detectarCuota, a.crearDir, a.limitar, a.quitarDir, a.liberarProyectos = nil, nil, nil, nil, nil
		a.activarCuota()
	}
	a.activarCuota()
	return a
}

// fsDelAlmacen es el sistema de ficheros del almacén de root: el del que ya
// existe (un almacén no cambia de tipo; si hubiera los dos, manda el XFS,
// que es el que eligiría auto) o, para uno nuevo, el que elige
// elegirFSAlmacen en este núcleo. Con error, "xfs": el almacén no se crea
// (puedeAlmacen devuelve ese error) y los mensajes hablan del de siempre.
func fsDelAlmacen(root string) (string, error) {
	for _, c := range fsAlmacen {
		if _, err := os.Lstat(filepath.Join(root, c.img)); err == nil {
			return c.fs, nil
		}
	}
	b, _ := os.ReadFile("/proc/filesystems")
	fs, err := elegirFSAlmacen(string(b), func(mkfs string) bool { return buscarE2fs(mkfs) != "" })
	if err != nil {
		return "xfs", err
	}
	return fs, nil
}

// detectarCoW decide el modo en este host (ver decidirCoW).
func (m *Manager) detectarCoW(cfg CoWConfig) (string, string) {
	if cfg.Mode == CoWOff {
		return decidirCoW(cfg.Mode, false, nil)
	}
	src := filepath.Join(m.root, "snapshots")
	if fi, err := os.Stat(src); err != nil || !fi.IsDir() {
		src = filepath.Join(m.root, "machines")
	}
	nativo := probarReflink(src, filepath.Join(m.root, "machines")) == nil
	var errAlm error
	switch {
	case m.alm == nil:
		errAlm = errors.New("no store on this platform")
	case m.alm.existe():
		m.alm.mu.Lock()
		errAlm = m.alm.asegurarMontado(context.Background())
		m.alm.mu.Unlock()
	default:
		errAlm = puedeAlmacen(m.alm)
		if errAlm == nil {
			errAlm = m.alm.comprobarEspacio(cfg.StoreGiB)
		}
	}
	modo, motivo := decidirCoW(cfg.Mode, nativo, errAlm)
	if modo == cowModoStore && !m.alm.existe() {
		b, _ := os.ReadFile("/proc/filesystems")
		motivo += notaAlmacenPendiente(m.alm.fs, soportados(string(b))[m.alm.fs])
	}
	return modo, motivo
}

// puedeAlmacen comprueba lo que hace falta para crear el almacén: root, loop,
// un sistema de ficheros con reflink y su mkfs (ver fsDelAlmacen). Que el
// núcleo sepa montarlo del todo solo se sabe montando: si no, el primer run
// -from lo descubre y el daemon vuelve a copiar (con aviso).
func puedeAlmacen(a *almacenCoW) error {
	if os.Geteuid() != 0 {
		return errors.New("the store needs the daemon to run as root")
	}
	if _, err := os.Stat("/dev/loop-control"); err != nil {
		return errors.New("no loop devices (/dev/loop-control)")
	}
	if a.errFS != nil {
		return a.errFS
	}
	if mkfs := mkfsAlmacen(a.fs); buscarE2fs(mkfs) == "" {
		return fmt.Errorf("%s not found (install %s)", mkfs, paqueteAlmacen(a.fs))
	}
	if _, err := exec.LookPath("mount"); err != nil {
		if _, err := os.Stat("/bin/mount"); err != nil {
			return errors.New("mount not found")
		}
	}
	return nil
}

// argsMkfs son los argumentos del formateo de cada tipo, sin el fichero.
//
//   - XFS: reflink=1 (el defecto desde xfsprogs 5.1, pero uno más viejo no
//     clonaría).
//   - Btrfs: un solo dispositivo, así que datos y metadatos "single" (DUP
//     duplicaría los metadatos en el mismo fichero sin proteger de nada que el
//     disco de debajo no cubra ya). Sin modo mixto: el almacén mide al menos
//     1 GiB (tamAlmacen), y mixto es para los de menos. -K (sin discard): un
//     discard sobre el fichero lo agujerearía y perdería la reserva.
func argsMkfs(fs string) []string {
	switch fs {
	case "btrfs":
		return []string{"-q", "-K", "-m", "single", "-d", "single", "-L", "kling-cow"}
	}
	return []string{"-q", "-m", "reflink=1", "-L", "kling-cow"}
}

// opcionesMontaje son las del montaje por loop de cada tipo. nodev, nosuid y
// noexec: dentro solo hay discos de microVM, que ningún proceso del anfitrión
// tiene por qué ejecutar. Btrfs además con nodiscard: desde Linux 6.2 monta
// con discard=async si el dispositivo lo admite, y un loop lo admite
// agujereando el fichero de debajo; el almacén dejaría de estar reservado y
// podría quedarse sin sitio debajo (ver tamAlmacen).
func opcionesMontaje(fs string) string {
	o := "loop,nodev,nosuid,noexec"
	switch fs {
	case "btrfs":
		o += ",nodiscard"
	case "xfs":
		// Cuota de proyecto por instancia (cow_cuota.go). Una cuota se activa al
		// montar: un almacén ya montado sin ella se queda sin cuota hasta que se
		// desmonte y el daemon lo vuelva a montar.
		o += ",prjquota"
	}
	return o
}

func mkfsAlmacen(fs string) string {
	for _, c := range fsAlmacen {
		if c.fs == fs {
			return c.mkfs
		}
	}
	return "mkfs." + fs
}

func paqueteAlmacen(fs string) string {
	for _, c := range fsAlmacen {
		if c.fs == fs {
			return c.paquete
		}
	}
	return fs
}

// crearImagenAlmacen reserva el fichero entero (fallocate: sin sobreasignar,
// ver tamAlmacen) y lo formatea (argsMkfs). Se hace en un temporal y se
// renombra: una imagen a medias no puede quedar con su nombre.
func crearImagenAlmacen(ctx context.Context, fs, img string, bytes int64) error {
	nombre := mkfsAlmacen(fs)
	mkfs := buscarE2fs(nombre)
	if mkfs == "" {
		return fmt.Errorf("%s not found (install %s)", nombre, paqueteAlmacen(fs))
	}
	tmp := img + ".tmp"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Fallocate(int(f.Fd()), 0, 0, bytes); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("reserving %d MiB for the store: %w", bytes>>20, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	out, err := exec.CommandContext(ctx, mkfs, append(argsMkfs(fs), tmp)...).CombinedOutput()
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("%s: %s", nombre, conSalida(err, out))
	}
	if err := durable.Renombrar(tmp, img); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// montarLoopAlmacen monta el almacén (opcionesMontaje).
func montarLoopAlmacen(ctx context.Context, fs, img, dir string) error {
	out, err := exec.CommandContext(ctx, "mount", "-t", fs, "-o", opcionesMontaje(fs), img, dir).CombinedOutput()
	if err != nil {
		return fmt.Errorf("mounting %s: %s", img, conSalida(err, out))
	}
	return nil
}

// desmontarAlmacen desmonta el almacén (solo uno recién creado que no sirve,
// o uno que ninguna instancia usa: ver desechar).
func desmontarAlmacen(dir string) error {
	return syscall.Unmount(dir, 0)
}

// ioctlLoopSetCapacity es LOOP_SET_CAPACITY: el loop relee el tamaño de su
// fichero (lo que hace `losetup -c`).
const ioctlLoopSetCapacity = 0x4C07

// agrandarAlmacen amplía el almacén montado en dir hasta bytes: reserva el
// fichero entero (fallocate, como al crearlo: sin sobreasignar), hace que su
// loop relea el tamaño y agranda el sistema de ficheros en caliente
// (xfs_growfs, o `btrfs filesystem resize max`). Las instancias siguen
// corriendo: los dos crecen montados.
func agrandarAlmacen(ctx context.Context, fs, img, dir string, bytes int64) error {
	bin, args := argsCrecerFS(fs, dir)
	ruta := buscarE2fs(bin)
	if ruta == "" {
		return fmt.Errorf("%s not found (install %s)", bin, paqueteAlmacen(fs))
	}
	loop, err := loopDelAlmacen(dir, img)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(img, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err == nil && fi.Size() < bytes {
		if err = syscall.Fallocate(int(f.Fd()), 0, fi.Size(), bytes-fi.Size()); err != nil {
			err = fmt.Errorf("reserving %d MiB more for the store: %w", (bytes-fi.Size())>>20, err)
		}
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := ioctlLoop(loop, ioctlLoopSetCapacity, 0); err != nil {
		return fmt.Errorf("refreshing the size of %s: %w", loop, err)
	}
	if out, err := exec.CommandContext(ctx, ruta, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %s", bin, conSalida(err, out))
	}
	return nil
}

// ioctlLoopSetDirectIO es LOOP_SET_DIRECT_IO (lo que hace `losetup --direct-io`).
const ioctlLoopSetDirectIO = 0x4C08

// loopDirecto hace que el loop del almacén lea y escriba su fichero sin pasar
// por la caché de páginas. Pasando, cada bloque está dos veces en la RAM del
// host (en el fichero del almacén y en el que hay dentro) y leerlo en frío
// cuesta una copia más. fsync llega al disco igual de los dos modos. Si el
// sistema de ficheros de debajo no puede, el loop sigue como estaba.
func loopDirecto(dir, img string) error {
	loop, err := loopDelAlmacen(dir, img)
	if err != nil {
		return err
	}
	return ioctlLoop(loop, ioctlLoopSetDirectIO, 1)
}

func ioctlLoop(loop string, orden, arg uintptr) error {
	l, err := os.OpenFile(loop, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer l.Close()
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, l.Fd(), orden, arg); e != 0 {
		return e
	}
	return nil
}

// loopDelAlmacen es el dispositivo loop montado en dir, comprobando que es un
// loop y que su fichero es img (/sys/block/loopN/loop/backing_file): lo que se
// va a agrandar tiene que ser el almacén y no otra cosa montada ahí.
func loopDelAlmacen(dir, img string) (string, error) {
	mt, ok := montajeDe(dir)
	if !ok {
		return "", fmt.Errorf("%s is not mounted", dir)
	}
	nombre, ok := nombreLoop(mt.fuente)
	if !ok {
		return "", fmt.Errorf("%s is mounted from %q, not from a loop device", dir, mt.fuente)
	}
	b, err := os.ReadFile(filepath.Join("/sys/block", nombre, "loop", "backing_file"))
	if err != nil {
		return "", fmt.Errorf("reading the backing file of %s: %w", mt.fuente, err)
	}
	if rutaCanonica(strings.TrimSpace(string(b))) != rutaCanonica(img) {
		return "", fmt.Errorf("%s is backed by %s, not by the store %s", mt.fuente, strings.TrimSpace(string(b)), img)
	}
	return "/dev/" + nombre, nil
}

// estaMontadoTipo dice si dir es un punto de montaje, y exige que sea del tipo
// del almacén: si alguien montó otra cosa encima, no es el almacén.
func estaMontadoTipo(dir, fs string) (bool, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return false, err
	}
	defer f.Close()
	ms, err := parsearMountinfo(f)
	if err != nil {
		return false, err
	}
	return montadoConTipo(ms, rutaCanonica(dir), fs)
}

func libreEnDir(dir string) (total, libre int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Blocks) * st.Bsize, int64(st.Bavail) * st.Bsize, nil
}

// ── el almacén dentro del jail ────────────────────────────────────────────────

// dirBindJail es dónde cae, dentro del jail de id, el directorio de su
// overlay en el almacén: en su misma ruta absoluta, como todo en el jail.
func (m *Manager) dirBindJail(id string) string {
	return filepath.Join(m.jailRoot(id), m.alm.dirInstancia(id))
}

// prepararBindsJail monta, dentro del chroot de id y ANTES de lanzar jailer,
// el directorio de su overlay en el almacén.
//
// El jail recibe sus ficheros por hardlink (linkAbs), y un hardlink no cruza
// de sistema de ficheros: el overlay del almacén no puede entrar así. Entra el
// enlace simbólico de machines/<id>, que apunta a la ruta absoluta del
// almacén, y esa ruta resuelve dentro del chroot a este bind. Solo el
// directorio de ESTA instancia: el almacén entero expondría los discos de
// todas a un VMM comprometido.
//
// Antes de lanzar jailer y no después: jailer entra en su propio espacio de
// montajes y hace un bind RECURSIVO del chroot sobre sí mismo antes del
// pivot_root, así que se lleva los montajes que ya haya debajo. Uno hecho
// después dependería de la propagación del montaje del anfitrión.
//
// Si se puede, aquí solo deja el punto de montaje: el directorio entra después,
// en el espacio de montajes del propio VMM (montarAlmacenEnVMM). Un montaje en
// la tabla del anfitrión, que cada systemd relee entera, eran ~50 ms de CPU por
// ciclo de vida de una máquina.
//
// despues dice si queda por montar así.
func (m *Manager) prepararBindsJail(id string) (despues bool, err error) {
	src, dst := m.bindAlmacen(id)
	if src == "" {
		return false, nil
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return false, err
	}
	if m.montaEnVMM() {
		return true, nil
	}
	if err := syscall.Mount(src, dst, "", syscall.MS_BIND, ""); err != nil {
		return false, fmt.Errorf("binding the overlay of %s from the copy-on-write store into its jail: %w", shortID(id), err)
	}
	return false, nil
}

// bindAlmacen dice qué directorio del almacén ve la máquina id y dónde cae en su
// jail; "" si su overlay no está en él.
func (m *Manager) bindAlmacen(id string) (src, dst string) {
	if m.alm == nil {
		return "", ""
	}
	src = m.alm.dirInstancia(id)
	if fi, err := os.Lstat(src); err != nil || !fi.IsDir() {
		return "", ""
	}
	return src, m.dirBindJail(id)
}

// montarAlmacenEnVMM mete en la jaula del VMM pid, recién lanzado, el directorio
// de su overlay en el almacén. Se va con él, y nadie más lo ve.
func (m *Manager) montarAlmacenEnVMM(id string, pid int) error {
	src, _ := m.bindAlmacen(id)
	if src == "" {
		return nil
	}
	if err := meterAlmacen(pid, m.jailRoot(id), src, 0); err != nil {
		// Que falte el VMM no dice nada del kernel; que no deje montar, sí, y
		// entonces fallarían todos los que vinieran detrás.
		for _, e := range []error{syscall.ENOSYS, syscall.EPERM, syscall.EACCES, syscall.EINVAL, syscall.EOPNOTSUPP} {
			if errors.Is(err, e) {
				if !m.sinMontajes.Swap(true) {
					log.Printf("warning: can't mount into a running VMM (%v); from now on overlays enter the jails through the host's mount table", err)
				}
				err = fmt.Errorf("%w (%w)", err, errSinMontajes)
				break
			}
		}
		return fmt.Errorf("mounting the overlay of %s from the copy-on-write store into its jail: %w", shortID(id), err)
	}
	return nil
}

// meterAlmacen, variable para que un test la haga fallar.
var meterAlmacen = montarEnVMM

// montaEnVMM dice si el almacén entra en la jaula con el VMM ya lanzado.
func (m *Manager) montaEnVMM() bool { return !m.sinMontajes.Load() && montajesPropios() }

// montajesPropios dice si este kernel sabe montar en el espacio de otro proceso
// (Linux 5.12). Es una variable por los tests.
var montajesPropios = sync.OnceValue(func() bool {
	if sysSetns == 0 {
		return false
	}
	fd, err := abrirMontaje("/", 0)
	if err != nil {
		return false
	}
	syscall.Close(fd)
	return true
})

// borrarJail borra el chroot de id, desmontando antes lo que haya montado
// dentro (el bind del almacén). Si algo sigue montado NO se borra: RemoveAll
// no se para en los puntos de montaje y se llevaría por delante el overlay de
// la instancia.
//
// Los montajes se buscan en mountinfo en TODO el árbol del jail, no solo en
// la ruta del bind: la raíz del chroot es del VMM, y renombrar un directorio
// que contiene un punto de montaje se lleva el montaje con él. Mirar solo
// dirBindJail(id) daría "no montado" y el borrado entraría en el almacén por
// el nombre nuevo. Y el borrado mismo (borrarArbolSinCruzar) no sigue enlaces
// ni entra en otro sistema de ficheros, por si algo se montó entre medias.
func (m *Manager) borrarJail(id string) error {
	base := filepath.Join(m.jailBase(), "firecracker", id)
	// Sin directorio no hay nada montado dentro: un punto de montaje no se puede
	// borrar. Es lo normal al despertar, y la tabla de montajes crece con las
	// máquinas.
	if _, err := os.Lstat(base); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	canon := rutaCanonica(base)
	for i := 0; ; i++ {
		f, err := os.Open("/proc/self/mountinfo")
		if err != nil {
			return fmt.Errorf("checking the mounts in the jail of %s: %w", shortID(id), err)
		}
		ms, err := parsearMountinfo(f)
		f.Close()
		if err != nil {
			return fmt.Errorf("checking the mounts in the jail of %s: %w", shortID(id), err)
		}
		quedan := montajesBajo(ms, canon)
		if len(quedan) == 0 {
			break
		}
		if i == 8 {
			return fmt.Errorf("%s is still mounted in the jail of %s: not removing the jail", quedan[0], shortID(id))
		}
		for _, p := range quedan {
			if err := syscall.Unmount(p, syscall.MNT_DETACH); err != nil && !errors.Is(err, syscall.EINVAL) {
				return fmt.Errorf("unmounting %s in the jail of %s: %w", p, shortID(id), err)
			}
		}
	}
	m.soltarEnlacesBase(base)
	return borrarArbolSinCruzar(base)
}

// soltarEnlacesBase borra, cada uno bajo enlaceEstable, los enlaces duros del
// jail que apuntan a un disco base con digest cacheado. Borrarlos a pelo con el
// resto del árbol cambia el ctime de la imagen y la siguiente creación la
// rehashea entera (la fase checks). Lo que falle aquí lo borra el árbol igual.
func (m *Manager) soltarEnlacesBase(jail string) {
	type ino struct{ dev, ino uint64 }
	cacheados := map[ino]string{}
	m.discosBase.Range(func(k, _ any) bool {
		if p, ok := k.(string); ok {
			var st syscall.Stat_t
			if syscall.Stat(p, &st) == nil {
				cacheados[ino{uint64(st.Dev), st.Ino}] = p
			}
		}
		return true
	})
	if len(cacheados) == 0 {
		return
	}
	_ = filepath.WalkDir(jail, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		var st syscall.Stat_t
		if syscall.Lstat(p, &st) != nil || st.Nlink < 2 {
			return nil
		}
		if src, ok := cacheados[ino{uint64(st.Dev), st.Ino}]; ok {
			_ = m.enlaceEstable(src, func() error { return os.Remove(p) })
		}
		return nil
	})
}

// barrerBindsJail desmonta, al arrancar, los binds del almacén que quedaron en
// jails de máquinas que ya no existen (un daemon que murió a medias). Los de
// máquinas que siguen existiendo se quedan: su VMM puede estar vivo, y
// desmontar en el anfitrión se propagaría a su jail.
func (m *Manager) barrerBindsJail() {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return
	}
	ms, err := parsearMountinfo(f)
	f.Close()
	if err != nil {
		return
	}
	prefijo := filepath.Join(m.jailBase(), "firecracker") + "/"
	for _, mt := range ms {
		resto, ok := strings.CutPrefix(mt.punto, prefijo)
		if !ok {
			continue
		}
		id, _, _ := strings.Cut(resto, "/")
		if nombreSeguro(id) != nil {
			continue
		}
		if _, err := os.Lstat(m.dir(id)); !os.IsNotExist(err) {
			continue
		}
		if err := syscall.Unmount(mt.punto, syscall.MNT_DETACH); err != nil {
			log.Printf("warning: couldn't unmount the leftover %s: %v", mt.punto, err)
		}
	}
}

// ioctlBtrfsSpaceInfo es BTRFS_IOC_SPACE_INFO (_IOWR(0x94, 20, 16 bytes)),
// igual en amd64 y arm64.
const ioctlBtrfsSpaceInfo = 0xC0109414

// libreAlmacenDir es libreEnDir para el punto de montaje del almacén: en un
// Btrfs, lo de verdad asignable (ver cow_asignable.go); en XFS, statfs, que
// ahí es exacto.
func libreAlmacenDir(fs string) func(dir string) (int64, int64, error) {
	return func(dir string) (int64, int64, error) {
		total, libre, err := libreEnDir(dir)
		if err != nil || fs != "btrfs" {
			return total, libre, err
		}
		grupos, err := espacioBtrfs(dir)
		if err != nil {
			return total, libre, nil // sin el ioctl, al menos statfs
		}
		return total, asignableBtrfs(total, libre, grupos), nil
	}
}

// espacioBtrfs lee los grupos de BTRFS_IOC_SPACE_INFO del Btrfs montado en dir.
func espacioBtrfs(dir string) ([]grupoBtrfs, error) {
	// Sin os.Open, que lo apuntaría en el epoll: esto corre varias veces por
	// segundo.
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: dir, Err: err}
	}
	defer syscall.Close(fd)
	// struct btrfs_ioctl_space_args: space_slots, total_spaces y luego las
	// entradas (flags, total_bytes, used_bytes). Hay como mucho una por tipo y
	// perfil más la reserva global: 16 sobran.
	const huecos = 16
	var buf [2 + 3*huecos]uint64
	buf[0] = huecos
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), ioctlBtrfsSpaceInfo, uintptr(unsafe.Pointer(&buf[0]))); e != 0 {
		return nil, e
	}
	n := min(int(buf[1]), huecos)
	grupos := make([]grupoBtrfs, n)
	for i := range grupos {
		grupos[i] = grupoBtrfs{flags: buf[2+3*i], total: buf[3+3*i], usado: buf[4+3*i]}
	}
	return grupos, nil
}
