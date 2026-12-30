//go:build linux

package machine

// EL VMM VUELCA EN RAM Y EL DAEMON ESCRIBE EN DISCO.
//
// Firecracker hace fsync de cada fichero que vuelca, con el invitado en pausa, y
// el daemon tiene que repetirlo igualmente sobre los definitivos antes de
// sellar: el diff se funde con el anterior y el snap.file cambia de sitio. Aquí
// el diferencial pequeño va a un tmpfs, donde ese primer fsync no cuesta nada, y
// de ahí el daemon lo escribe en su sitio. Lo que dice si llegó al disco sigue
// siendo el fsync de sincronizarVolcado.
//
// El tmpfs se monta solo en el espacio de montajes del VMM, como la memoria de
// cow_unica.go: ni el anfitrión ni systemd lo ven, y muere con el proceso. El
// daemon lo lee por el descriptor del montaje, sin rutas que el VMM controle.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"github.com/juan52878911/kindling/pkg/api"
)

const (
	sysFsopen   = 430
	sysFsconfig = 431
	sysFsmount  = 432

	fsopenCloexec     = 1
	fsmountCloexec    = 1
	fsconfigSetString = 1
	fsconfigCmdCreate = 6

	// dirVolcadoRAM es dónde ve el VMM el tmpfs dentro de su jaula.
	dirVolcadoRAM = "/volcado"

	// volcadoRAMMax es lo más que se vuelca en RAM de lo que la máquina tiene
	// escrito. Un diferencial mayor ocuparía dos veces la memoria del host justo
	// cuando se quiere liberar.
	volcadoRAMMax = 48 << 20
	// volcadoRAMDevueltaMax es lo más que puede ocupar además, a ceros, la RAM que
	// el invitado escribió y luego devolvió. Cuánta es no se sabe hasta volcarla:
	// solo que no pasa de la devuelta.
	volcadoRAMDevueltaMax = 512 << 20
	// volcadoRAMHolgura cubre lo que no se ve en la memoria del VMM: snap.file
	// (unos KiB) y el redondeo de los contadores del kernel, que van por CPU.
	volcadoRAMHolgura = 8 << 20
)

// volcadoRAM es el tmpfs de un volcado, montado ya en la jaula del VMM.
type volcadoRAM struct {
	dir *os.File
	pid int
}

// abrirVolcadoRAM monta en el VMM de mc un tmpfs para su próximo volcado
// diferencial, o da nil si no compensa o no se puede: se vuelca a disco.
func (m *Manager) abrirVolcadoRAM(mc *api.Machine) *volcadoRAM {
	tope, ok := topeVolcadoRAM(mc)
	if !ok {
		return nil
	}
	v, err := montarVolcadoRAM(mc.PID, m.jailRoot(mc.ID), m.uidJail(), m.gidJail(), tope)
	if err != nil {
		log.Printf("warning: freeze %s: dumping straight to disk: %v", mc.Name, err)
		return nil
	}
	return v
}

// topeVolcadoRAM es lo que hay que darle al tmpfs para que el diferencial quepa
// seguro, con el invitado en pausa. Lo que ha escrito es memoria anónima del VMM
// (la RAM restaurada es un mapeo privado de su fichero), y lo que escribió y
// luego devolvió ya no lo es pero se vuelca igual, a ceros: esa RAM es la que ya
// no sale mapeada de un fichero. Con la suma, el volcado no se puede quedar sin
// sitio a medias.
func topeVolcadoRAM(mc *api.Machine) (int64, bool) {
	anon, ok := memoriaAnonima(mc.PID)
	if !ok {
		return 0, false
	}
	maps, err := mapeosEscribibles(filepath.Join(procRaiz, strconv.Itoa(mc.PID)))
	if err != nil {
		return 0, false
	}
	devuelta := int64(memoriaCgroup(mc)) << 20
	for i := range maps {
		if maps[i].deFichero() {
			devuelta -= int64(maps[i].fin - maps[i].ini)
		}
	}
	devuelta = max(devuelta, 0)
	tope := anon + devuelta + volcadoRAMHolgura
	// Las páginas del tmpfs cuentan en el cgroup del VMM.
	ram := memoriaCgroup(mc)
	techo := int64(ram+margenMemoriaVMM(ram)) << 20
	cabe := anon+volcadoRAMHolgura <= volcadoRAMMax && anon+tope+32<<20 <= techo
	if cabe && tope > volcadoRAMMax {
		// Casi nunca se llena, pero si se llena tiene que caber en el host.
		cabe = devuelta <= volcadoRAMDevueltaMax && int64(availableMiB())<<20 >= 2*tope
	}
	return tope, cabe
}

// memoriaAnonima es la memoria privada del proceso pid, en RAM y en swap.
func memoriaAnonima(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	b, err := os.ReadFile(filepath.Join(procRaiz, strconv.Itoa(pid), "status"))
	if err != nil {
		return 0, false
	}
	var total int64
	vistos := 0
	for _, l := range strings.Split(string(b), "\n") {
		clave, valor, _ := strings.Cut(l, ":")
		if clave != "RssAnon" && clave != "VmSwap" {
			continue
		}
		kb, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(valor), " kB"), 10, 64)
		if err != nil {
			return 0, false
		}
		total += kb << 10
		vistos++
	}
	return total, vistos == 2
}

func montarVolcadoRAM(pid int, jaula string, uid, gid int, tope int64) (*volcadoRAM, error) {
	fd, err := nuevoTmpfs(map[string]string{
		"size": strconv.FormatInt(tope, 10), "nr_inodes": "8", "mode": "0700",
		"uid": strconv.Itoa(uid), "gid": strconv.Itoa(gid),
	})
	if err != nil {
		return nil, err
	}
	dir := os.NewFile(uintptr(fd), dirVolcadoRAM)
	punto, err := abrirDirSinEnlaces(jaula, dirVolcadoRAM, true)
	if err == nil {
		punto.Close()
		err = moverMontajeAVMM(fd, pid, jaula, dirVolcadoRAM)
	}
	if err != nil {
		dir.Close()
		return nil, fmt.Errorf("mounting a tmpfs in the jail: %w", err)
	}
	return &volcadoRAM{dir: dir, pid: pid}, nil
}

// nuevoTmpfs da un tmpfs suelto, que no está en la tabla de montajes de nadie.
func nuevoTmpfs(opciones map[string]string) (int, error) {
	tipo, _ := syscall.BytePtrFromString("tmpfs")
	fs, _, e := syscall.Syscall(sysFsopen, uintptr(unsafe.Pointer(tipo)), fsopenCloexec, 0)
	if e != 0 {
		return -1, fmt.Errorf("fsopen: %w", e)
	}
	defer syscall.Close(int(fs))
	for k, v := range opciones {
		clave, err := syscall.BytePtrFromString(k)
		if err != nil {
			return -1, err
		}
		valor, err := syscall.BytePtrFromString(v)
		if err != nil {
			return -1, err
		}
		if _, _, e := syscall.Syscall6(sysFsconfig, fs, fsconfigSetString,
			uintptr(unsafe.Pointer(clave)), uintptr(unsafe.Pointer(valor)), 0, 0); e != 0 {
			return -1, fmt.Errorf("fsconfig %s=%s: %w", k, v, e)
		}
	}
	if _, _, e := syscall.Syscall6(sysFsconfig, fs, fsconfigCmdCreate, 0, 0, 0, 0); e != 0 {
		return -1, fmt.Errorf("fsconfig: %w", e)
	}
	mnt, _, e := syscall.Syscall(sysFsmount, fs, fsmountCloexec, mountAttrNOSUID|mountAttrNODEV|mountAttrNOEXEC)
	if e != 0 {
		return -1, fmt.Errorf("fsmount: %w", e)
	}
	return int(mnt), nil
}

// abrir abre un fichero que dejó el VMM en el tmpfs, con lo mismo que se le
// exige a uno que sale de su jaula (recuperarDelJail).
func (v *volcadoRAM) abrir(nombre string, uid int) (*os.File, error) {
	fd, err := jOpenat(int(v.dir.Fd()), nombre, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("opening %s in the jail: %w", nombre, err)
	}
	f := os.NewFile(uintptr(fd), nombre)
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.Mode().IsRegular() || !ok || st.Nlink != 1 || int(st.Uid) != uid {
		f.Close()
		return nil, fmt.Errorf("%s in the jail is not a file written by its VMM", nombre)
	}
	return f, nil
}

// recuperar escribe en su sitio lo volcado: snap.file en dir, y el diferencial
// sobre acum o, si aún no hay, en nuevo, que pasa a serlo (fusionarDiff), sin las
// páginas vacías (escribirSinVacias). Da los tramos que traía, con ellas. No sincroniza: lo hace sincronizarVolcado, y sin él no
// hay sello.
func (v *volcadoRAM) recuperar(ctx context.Context, uid, gid int, dir, nuevo, acum, dorado string) ([]tramo, error) {
	snap, err := v.abrir("snap.file", uid)
	if err != nil {
		return nil, err
	}
	defer snap.Close()
	diff, err := v.abrir(memDiff, uid)
	if err != nil {
		return nil, err
	}
	defer diff.Close()
	if err := copiarDelVMM(ctx, snap, filepath.Join(dir, "snap.file"), uid, gid); err != nil {
		return nil, fmt.Errorf("saving the state of the VMM: %w", err)
	}
	ts, err := tramosDe(diff)
	if err != nil {
		return nil, fmt.Errorf("finding the diff's data: %w", err)
	}
	base, err := os.Open(dorado)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	if fi, err := os.Lstat(acum); err == nil {
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", acum)
		}
		if err := escribirSinVacias(ctx, diff, base, acum, ts); err != nil {
			return nil, fmt.Errorf("merging the diff onto the previous one: %w", err)
		}
		if err := os.Remove(nuevo); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return ts, enlazarAcumulado(dir, acum)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if _, err := os.Lstat(nuevo); errors.Is(err, os.ErrNotExist) {
		if err := crearDelVMM(nuevo, uid, gid); err != nil {
			return nil, err
		}
	}
	if err := escribirSinVacias(ctx, diff, base, nuevo, ts); err != nil {
		return nil, fmt.Errorf("keeping the diff: %w", err)
	}
	return ts, fusionarDiff(ctx, dir, nuevo, acum)
}

// crearDelVMM crea ruta vacía y del usuario del VMM, como si la hubiera escrito
// él.
func crearDelVMM(ruta string, uid, gid int) error {
	f, err := os.OpenFile(ruta, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if os.Geteuid() != 0 {
		return nil
	}
	return f.Chown(uid, gid)
}

// copiarDelVMM deja en dst, en lugar de lo que hubiera, una copia de in.
func copiarDelVMM(ctx context.Context, in *os.File, dst string, uid, gid int) error {
	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := crearDelVMM(dst, uid, gid); err != nil {
		return err
	}
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	return escribirTramos(ctx, in, dst, []tramo{{0, fi.Size()}})
}

// cerrar devuelve la RAM del volcado. Si el VMM va a seguir, desmontar quita
// además el tmpfs de su jaula; si no, se va con él.
func (v *volcadoRAM) cerrar(desmontar bool, jaula string) {
	defer v.dir.Close()
	for _, n := range []string{"snap.file", memDiff} {
		_ = jUnlinkat(int(v.dir.Fd()), n, false)
	}
	if !desmontar {
		return
	}
	if err := enMontajesDelVMM(v.pid, jaula, func() error {
		p, err := syscall.BytePtrFromString(dirVolcadoRAM)
		if err != nil {
			return err
		}
		const umountNoFollow = 8
		if _, _, e := syscall.RawSyscall(syscall.SYS_UMOUNT2, uintptr(unsafe.Pointer(p)), syscall.MNT_DETACH|umountNoFollow, 0); e != 0 {
			return e
		}
		return nil
	}); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("warning: pid %d: couldn't unmount the tmpfs of its last dump: %v", v.pid, err)
	}
}
