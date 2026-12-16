package machine

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const (
	sysProcessMadvise = 440
	madvPageout       = 21
)

type iovec struct {
	base uintptr
	len  uintptr
}

// soltarBinarioVMM saca de RAM el ejecutable del VMM pid. jailer le da a cada
// uno su copia, así que no la comparte nadie: 2,7 MiB por máquina, de los que
// sigue usando 0,8 después de arrancar. Son páginas limpias de un fichero: la
// que haga falta se vuelve a leer sola.
func soltarBinarioVMM(pid int) error {
	// El pidfd antes que los mapas: si el PID pasa a otro proceso, la llamada
	// falla en vez de caerle a él.
	fd, _, e := syscall.Syscall(sysPidfdOpen, uintptr(pid), 0, 0)
	if e != 0 {
		return fmt.Errorf("pidfd_open: %w", e)
	}
	defer syscall.Close(int(fd))
	dir := "/proc/" + strconv.Itoa(pid)
	var st syscall.Stat_t
	if err := syscall.Stat(dir+"/exe", &st); err != nil {
		return err
	}
	b, err := os.ReadFile(dir + "/maps")
	if err != nil {
		return err
	}
	trozos := mapasDe(string(b), st.Ino)
	if len(trozos) == 0 {
		return errors.New("the executable is not mapped")
	}
	_, _, e = syscall.Syscall6(sysProcessMadvise, fd, uintptr(unsafe.Pointer(&trozos[0])), uintptr(len(trozos)), madvPageout, 0, 0)
	runtime.KeepAlive(trozos)
	if e != 0 {
		return fmt.Errorf("process_madvise: %w", e)
	}
	return nil
}

// mapasDe da los tramos de /proc/<pid>/maps del fichero con ese inodo, sin los
// que se pueden escribir: esos ya son memoria del proceso.
func mapasDe(maps string, ino uint64) []iovec {
	var out []iovec
	quiere := strconv.FormatUint(ino, 10)
	for l := range strings.Lines(maps) {
		f := strings.Fields(l)
		if len(f) < 6 || f[4] != quiere || strings.Contains(f[1], "w") {
			continue
		}
		a, b, _ := strings.Cut(f[0], "-")
		ini, err1 := strconv.ParseUint(a, 16, 64)
		fin, err2 := strconv.ParseUint(b, 16, 64)
		if err1 == nil && err2 == nil && fin > ini {
			out = append(out, iovec{uintptr(ini), uintptr(fin - ini)})
		}
	}
	return out
}
