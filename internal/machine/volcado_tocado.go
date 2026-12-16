package machine

import (
	"bufio"
	"context"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/juan52878911/kindling/internal/fc"
)

// Volcar solo la memoria que existe.
//
// Un volcado completo de Firecracker escribe la RAM entera, también las
// páginas que el invitado no ha tocado nunca, y después perforarHuecos la
// relee para quitarlas. Sin seguimiento de páginas sucias, en cambio, su
// volcado "Diff" escribe solo las páginas residentes (mincore) y deja huecos
// en las demás. En un invitado arrancado en frío es el mismo contenido: su RAM
// es memoria anónima, y lo que no está residente se lee a ceros.
//
// Deja de serlo en dos casos, y entonces se pide el completo:
//
//   - La RAM sale de un fichero (una copia, o cualquiera tras un thaw): lo no
//     residente está en ese fichero, no a ceros.
//   - Parte de la RAM está en el swap del host: tampoco es residente. Se mira
//     también DESPUÉS de volcar: el invitado está en pausa y el VMM no lee lo
//     que se saltó, así que una página que el host se llevara entre medias
//     sigue en el swap al acabar.

// ramCompartidaMin separa la RAM del invitado en un memfd de los demás mapeos
// compartidos del VMM.
const ramCompartidaMin = 1 << 20

// volcarEntera deja en memPath la RAM entera del invitado, en pausa, sin
// escribir la que no existe si se puede.
func volcarEntera(ctx context.Context, c *fc.Client, pid int, snapPath, memPath string) error {
	if backendVMM == BackendFirecracker && ramAnonimaSinSwap(pid) {
		err := c.SnapshotDiff(ctx, snapPath, memPath)
		if err == nil && ramAnonimaSinSwap(pid) {
			return nil
		}
		if err != nil {
			log.Printf("pid %d: couldn't dump only the memory in use, dumping all of it: %v", pid, err)
		}
	}
	return c.Snapshot(ctx, snapPath, memPath)
}

// ramAnonimaSinSwap dice si toda la RAM del invitado del VMM pid es anónima y
// está en la RAM del host. Ante la duda, no.
func ramAnonimaSinSwap(pid int) bool {
	if pid <= 0 {
		return false
	}
	dir := filepath.Join(procRaiz, strconv.Itoa(pid))
	b, err := os.ReadFile(filepath.Join(dir, "status"))
	if err != nil {
		return false
	}
	_, resto, hay := strings.Cut(string(b), "\nVmSwap:")
	if campos := strings.Fields(resto); !hay || len(campos) == 0 || campos[0] != "0" {
		return false
	}
	exe, err := os.Readlink(filepath.Join(dir, "exe"))
	if err != nil {
		return false
	}
	f, err := os.Open(filepath.Join(dir, "maps"))
	if err != nil {
		return false
	}
	defer f.Close()
	lineas := 0
	sc := bufio.NewScanner(f)
	for ; sc.Scan(); lineas++ {
		// inicio-fin permisos desplazamiento dispositivo inodo [ruta]
		c := strings.Fields(sc.Text())
		if len(c) < 5 {
			return false
		}
		if !strings.HasPrefix(c[1], "rw") || c[4] == "0" {
			continue
		}
		if strings.HasSuffix(c[1], "p") {
			// Privado y de un fichero: los datos del binario del VMM, o la
			// RAM, quizá en trozos sueltos (devolver memoria la parte).
			if len(c) < 6 || filepath.Base(c[5]) != filepath.Base(exe) {
				return false
			}
			continue
		}
		// Compartido: las colas de los dispositivos y las vCPU, de pocas
		// páginas, o la RAM en un memfd.
		ini, fin, _ := strings.Cut(c[0], "-")
		a, errA := strconv.ParseUint(ini, 16, 64)
		z, errZ := strconv.ParseUint(fin, 16, 64)
		if errA != nil || errZ != nil || z-a >= ramCompartidaMin {
			return false
		}
	}
	return sc.Err() == nil && lineas > 0
}
