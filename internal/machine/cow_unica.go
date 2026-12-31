//go:build linux

package machine

// UNA SOLA COPIA DE LA MEMORIA DE UN SNAPSHOT POR IMAGEN.
//
// Con la raíz en ext4, la memoria de un snapshot estaba dos veces en disco: el
// original, que mapean sus copias, y su espejo en el almacén, del que se clona
// la de una copia descongelada (cow_memoria.go). Aquí el original se cambia
// por un enlace al espejo, que además Btrfs guarda comprimido con zstd. El
// snapshot de node baja así de 2×110 MiB a unos 60.
//
// Solo los snapshots por imagen: si el almacén se pierde, se vuelven a hacer
// solos. Un dorado del usuario no se puede rehacer y conserva su original.
//
// El jail recibe sus ficheros por enlace duro, que no cruza de sistema de
// ficheros. Este entra como un montaje de solo lectura de ese único fichero,
// puesto en el espacio de montajes del propio VMM: se va con él, y no pasa por
// la tabla de montajes del anfitrión, que systemd relee entera a cada cambio.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"unsafe"
)

// Las llamadas de montaje por descriptor tienen el mismo número en todas las
// arquitecturas (Linux 5.2; mount_setattr, 5.12).
const (
	sysOpenTree      = 428
	sysMoveMount     = 429
	sysMountSetattr  = 442
	atFDCWD          = -100
	atEmptyPath      = 0x1000
	openTreeClone    = 1
	moveMountFEmpty  = 4
	mountAttrRDONLY  = 0x1
	mountAttrNOSUID  = 0x2
	mountAttrNODEV   = 0x4
	mountAttrNOEXEC  = 0x8
	xattrComprimir   = "btrfs.compression"
	algoritmoEspejos = "zstd"
)

// sysSetns: el número cambia con la arquitectura, y syscall no lo trae.
var sysSetns = map[string]uintptr{"amd64": 308, "arm64": 268}[runtime.GOARCH]

// atributosMontaje es struct mount_attr.
type atributosMontaje struct{ poner, quitar, propagacion, userns uint64 }

// comprimirEspejos hace que Btrfs comprima lo que se cree en dir a partir de
// ahora. Los clones de esos ficheros comparten sus bloques, y lo que se
// escriba en un clon va sin comprimir. En otro sistema de ficheros no hace nada.
func comprimirEspejos(dir string) {
	_ = syscall.Setxattr(dir, xattrComprimir, []byte(algoritmoEspejos), 0)
}

// descomprimirDespertar reescribe sin comprimir, en el espejo path, lo que el
// invitado lee casi entero al despertar (zonasDespertar): con la caché fría,
// descomprimirlo alargaba un thaw de 2 a 4 ms. Cuesta unos 12 MiB por imagen. Donde no hay compresión no hace nada.
func descomprimirDespertar(ctx context.Context, path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	// Lo pendiente de escribir se comprime o no según el atributo que haya al
	// bajarlo a disco: primero baja lo copiado.
	if err := f.Sync(); err != nil {
		return err
	}
	if err := syscall.Setxattr(path, xattrComprimir, []byte("none"), 0); err != nil {
		return nil
	}
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	b := bufsTrozo.Get().(*bufTrozo)
	defer bufsTrozo.Put(b)
	buf := b[:]
	for _, z := range zonasDespertar {
		off, hasta := z.limites(fi.Size())
		for off < hasta {
			ini, fin, err := siguientesDatosEstricto(f, off, fi.Size())
			if err != nil {
				return err
			}
			for fin = min(fin, hasta); ini < fin; {
				if err := ctx.Err(); err != nil {
					return err
				}
				b := buf[:min(int64(len(buf)), fin-ini)]
				if _, err := f.ReadAt(b, ini); err != nil {
					return err
				}
				if _, err := f.WriteAt(b, ini); err != nil {
					return err
				}
				ini += int64(len(b))
			}
			off = max(fin, ini)
		}
	}
	return nil
}

// puedeUnica dice si la memoria de un snapshot por imagen se puede guardar una
// sola vez, en el almacén.
func (m *Manager) puedeUnica() bool {
	return m.alm != nil && m.cow.actual() == cowModoStore && m.jailerJailed && m.JailerBlocked == "" &&
		congelarEnDiff() && !m.sinUnica.Load()
}

// unicaCopia deja la memoria del snapshot por imagen name solo en el almacén.
// Si no puede, el original sigue donde estaba.
func (m *Manager) unicaCopia(ctx context.Context, name string) error {
	if !m.puedeUnica() {
		return nil
	}
	src := filepath.Join(m.snapDir(name), "mem.file")
	hecho, err := m.alm.espejarMemoria(ctx, name, src, m.cow.gibs())
	if err != nil || !hecho {
		return err
	}
	fi, err := os.Lstat(src)
	if err != nil || !fi.Mode().IsRegular() {
		return err
	}
	espejo := filepath.Join(m.alm.dirBases(name), claveBase(fi)+sufijoBaseMemoria)
	fd, err := abrirMontaje(espejo, mountAttrRDONLY)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			m.sinUnica.Store(true)
		}
		return fmt.Errorf("this kernel can't hand one file to a running VMM (keeping both copies): %w", err)
	}
	_ = syscall.Close(fd)
	if m.priv.Enabled {
		darLecturaVMM(espejo, m.priv)
	}
	tmp := src + ".enlace"
	_ = os.Remove(tmp)
	if err := os.Symlink(espejo, tmp); err != nil {
		return err
	}
	// Con el cerrojo del almacén: barrer y baseMemoria miran dos veces qué es
	// src, y entre las dos no puede cambiar.
	m.alm.mu.Lock()
	err = os.Rename(tmp, src)
	m.alm.mu.Unlock()
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// prepararUnica deja en el jail de id el punto de montaje de la memoria del
// snapshot snap, si está solo en el almacén, y devuelve cuál es. El enlace lo
// pone prepareJail, y esto va después: si snap se convierte entre medias, en el
// jail está el original y montar el espejo sobra, pero no estorba.
func (m *Manager) prepararUnica(id, snap string) (string, error) {
	espejo := m.memoriaUnica(snap)
	if espejo == "" {
		return "", nil
	}
	dst := filepath.Join(m.jailRoot(id), espejo)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", err
	}
	return espejo, os.WriteFile(dst, nil, 0o444)
}

// montarUnica monta en el VMM pid la memoria de un snapshot que está solo en el
// almacén: lo que devolvió prepararUnica. Con su API ya abierta: antes, jailer puede no haber acabado de
// encerrarlo.
func (m *Manager) montarUnica(id string, pid int, espejo string) error {
	if espejo == "" {
		return nil
	}
	if err := montarEnVMM(pid, m.jailRoot(id), espejo, mountAttrRDONLY); err != nil {
		// Los próximos snapshots conservan su original.
		if !errors.Is(err, os.ErrNotExist) {
			m.sinUnica.Store(true)
		}
		return fmt.Errorf("mounting %s into the jail: %w", filepath.Base(espejo), err)
	}
	return nil
}

// abrirMontaje da un montaje suelto de ruta, con atributos de más.
func abrirMontaje(ruta string, atributos uint64) (int, error) {
	p, err := syscall.BytePtrFromString(ruta)
	if err != nil {
		return -1, err
	}
	fdcwd := atFDCWD
	fd, _, e := syscall.Syscall(sysOpenTree, uintptr(fdcwd), uintptr(unsafe.Pointer(p)), openTreeClone|syscall.O_CLOEXEC)
	if e != 0 {
		return -1, fmt.Errorf("open_tree: %w", e)
	}
	vacio := [1]byte{}
	at := atributosMontaje{poner: atributos | mountAttrNOSUID | mountAttrNODEV | mountAttrNOEXEC}
	if _, _, e := syscall.Syscall6(sysMountSetattr, fd, uintptr(unsafe.Pointer(&vacio)), atEmptyPath,
		uintptr(unsafe.Pointer(&at)), unsafe.Sizeof(at), 0); e != 0 {
		_ = syscall.Close(int(fd))
		return -1, fmt.Errorf("mount_setattr: %w", e)
	}
	return int(fd), nil
}

// montarEnVMM monta ruta, en esa misma ruta, en el espacio de montajes de pid,
// cuya raíz tiene que ser ya jaula.
func montarEnVMM(pid int, jaula, ruta string, atributos uint64) error {
	fd, err := abrirMontaje(ruta, atributos)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	return moverMontajeAVMM(fd, pid, jaula, ruta)
}

// moverMontajeAVMM pone el montaje suelto fd en ruta, dentro de la jaula de pid.
func moverMontajeAVMM(fd, pid int, jaula, ruta string) error {
	p, err := syscall.BytePtrFromString(ruta)
	if err != nil {
		return err
	}
	return enMontajesDelVMM(pid, jaula, func() error {
		vacio := [1]byte{}
		fdcwd := atFDCWD
		if _, _, e := syscall.RawSyscall6(sysMoveMount, uintptr(fd), uintptr(unsafe.Pointer(&vacio)),
			uintptr(fdcwd), uintptr(unsafe.Pointer(p)), moveMountFEmpty, 0); e != 0 {
			return fmt.Errorf("move_mount: %w", e)
		}
		return nil
	})
}

// enMontajesDelVMM ejecuta f en el espacio de montajes de pid, cuya raíz tiene
// que ser ya jaula.
func enMontajesDelVMM(pid int, jaula string, f func() error) error {
	if sysSetns == 0 {
		return errors.New("setns is not known on this architecture")
	}
	ns, err := syscall.Open(filepath.Join("/proc", strconv.Itoa(pid), "ns/mnt"), syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(ns)
	var suya, raiz syscall.Stat_t
	if err := syscall.Stat(jaula, &suya); err != nil {
		return err
	}
	return enHiloDesechable(func() error {
		if err := syscall.Unshare(syscall.CLONE_FS); err != nil {
			return fmt.Errorf("unshare: %w", err)
		}
		if _, _, e := syscall.RawSyscall(sysSetns, uintptr(ns), syscall.CLONE_NEWNS, 0); e != 0 {
			return fmt.Errorf("setns: %w", e)
		}
		if err := syscall.Stat("/", &raiz); err != nil || raiz.Dev != suya.Dev || raiz.Ino != suya.Ino {
			return errors.New("the VMM is not inside its jail")
		}
		return f()
	})
}

// enHiloDesechable ejecuta f en un hilo del SO que muere con ella. Nunca en el
// principal: ese no puede morir, y /proc/self es el suyo, así que el daemon
// entero pasaría a ver los montajes de la jaula.
func enHiloDesechable(f func() error) error {
	c := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if syscall.Gettid() == syscall.Getpid() {
			// Retenido aquí, la gorutina nueva cae en otro.
			c <- enHiloDesechable(f)
			runtime.UnlockOSThread()
			return
		}
		c <- f()
	}()
	return <-c
}

// precargarUnica lee por delante el resto de la memoria del snapshot snap si
// está solo en el almacén y salió de la caché. Comprimida, cada fallo de página
// del invitado descomprime 128 KiB y lo hace él solo; aquí, varios hilos a la
// vez. Con la máquina ya contestando: lo que toca al despertar ya lo trajo
// precargarDespertar, y esto competiría con ello.
func (m *Manager) precargarUnica(snap string) {
	espejo := m.memoriaUnica(snap)
	if espejo == "" {
		return
	}
	go func() {
		if bytesEnCache(espejo) < allocatedBytes(espejo)/4*3 {
			m.precargarDoradoEnFondo(espejo)
		}
	}()
}

// avisarUnica es unicaCopia con su fallo en el log, y comprueba la copia que
// queda: si no, lo paga la primera máquina que la use.
func (m *Manager) avisarUnica(ctx context.Context, name string) {
	if err := m.unicaCopia(ctx, name); err != nil && ctx.Err() == nil {
		log.Printf("image snapshot %s keeps two copies of its memory on disk: %v", name, err)
	}
	if snap, err := m.Snapshot(name); err == nil {
		if err := m.verifyIntegrity(snap, m.snapDir(name)); err != nil {
			log.Printf("image snapshot %s: %v", name, err)
		}
	}
}
