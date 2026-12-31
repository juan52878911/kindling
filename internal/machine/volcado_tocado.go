package machine

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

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
	if !ceroKB(b, "VmSwap:") {
		return false
	}
	maps, err := mapeosEscribibles(dir)
	if err != nil {
		return false
	}
	for _, v := range maps {
		// Con fichero: los datos del binario del VMM si es privado (la RAM,
		// quizá en trozos sueltos, es lo demás), y las colas de los
		// dispositivos y las vCPU, de pocas páginas, si es compartido.
		if v.deFichero() || (v.compartido && v.fin-v.ini >= ramCompartidaMin) {
			return false
		}
	}
	if len(maps) == 0 {
		return false
	}
	// VmSwap es un contador aproximado: en los kernels que lo llevan por CPU
	// puede decir 0 con unas decenas de páginas fuera. smaps_rollup recorre las
	// tablas de páginas, que es lo exacto y lo caro; por eso va al final.
	b, err = os.ReadFile(filepath.Join(dir, "smaps_rollup"))
	return err == nil && ceroKB(b, "Swap:")
}

// ceroKB dice si la línea campo de un fichero de /proc está y vale cero.
func ceroKB(b []byte, campo string) bool {
	_, resto, hay := strings.Cut(string(b), "\n"+campo)
	c := strings.Fields(resto)
	return hay && len(c) > 0 && c[0] == "0"
}

// mapeo es un tramo escribible de la memoria de un VMM.
type mapeo struct {
	ini, fin   uint64 // direcciones en el proceso
	off        int64  // dónde empieza en su fichero
	dev, ino   string // "0" en ino: anónimo
	compartido bool
	binario    bool // los datos del propio ejecutable
}

// deFichero dice si es memoria privada sacada de un fichero: la RAM de un
// invitado restaurado.
func (v mapeo) deFichero() bool { return v.ino != "0" && !v.compartido && !v.binario }

// mapeosEscribibles lee los de dir (/proc/<pid>), en orden de dirección.
func mapeosEscribibles(dir string) ([]mapeo, error) {
	exe, err := os.Readlink(filepath.Join(dir, "exe"))
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(dir, "maps"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []mapeo
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// inicio-fin permisos desplazamiento dispositivo inodo [ruta]
		c := strings.Fields(sc.Text())
		if len(c) < 5 || len(c[1]) != 4 {
			return nil, fmt.Errorf("unexpected memory map %q", sc.Text())
		}
		if !strings.HasPrefix(c[1], "rw") {
			continue
		}
		v := mapeo{dev: c[3], ino: c[4], compartido: c[1][3] == 's'}
		v.binario = v.ino != "0" && !v.compartido && len(c) > 5 && filepath.Base(c[5]) == filepath.Base(exe)
		ini, fin, _ := strings.Cut(c[0], "-")
		var e1, e2, e3 error
		v.ini, e1 = strconv.ParseUint(ini, 16, 64)
		v.fin, e2 = strconv.ParseUint(fin, 16, 64)
		v.off, e3 = strconv.ParseInt(c[2], 16, 64)
		if err := errors.Join(e1, e2, e3); err != nil || v.fin <= v.ini {
			return nil, fmt.Errorf("unexpected memory map %q", sc.Text())
		}
		out = append(out, v)
	}
	return out, sc.Err()
}

// tramo es [ini, fin) de un fichero.
type tramo struct{ ini, fin int64 }

var todoElFichero = []tramo{{0, math.MaxInt64}}

// ramDeSuFichero da los tramos del fichero de memoria que el VMM pid sigue viendo como RAM del invitado. Los demás los ha devuelto (el
// globo, el aviso de páginas libres): Firecracker pone ahí memoria anónima y se
// leen a ceros, digan lo que digan el fichero. Lo que no se sepa seguro sale como
// que sigue ahí. Con el invitado en pausa.
func ramDeSuFichero(pid int) []tramo {
	maps, err := mapeosEscribibles(filepath.Join(procRaiz, strconv.Itoa(pid)))
	if err != nil || pid <= 0 {
		return todoElFichero
	}
	var out []tramo
	var pend *mapeo   // el último tramo del fichero visto
	anon := uint64(0) // hasta dónde llega sin cortes lo anónimo desde pend.fin
	for i := range maps {
		v := &maps[i]
		if !v.deFichero() {
			if v.ino == "0" && v.ini == anon {
				anon = v.fin
			}
			continue
		}
		if pend != nil && (v.dev != pend.dev || v.ino != pend.ino) {
			return todoElFichero
		}
		t := tramo{v.off, v.off + int64(v.fin-v.ini)}
		switch {
		case pend == nil:
			// Lo de antes del primero no se puede medir desde aquí.
			t.ini = 0
		case t.ini < out[len(out)-1].fin:
			return todoElFichero
		default:
			// Devuelto solo si en el proceso hay, en su sitio justo,
			// memoria anónima.
			hueco := uint64(t.ini - out[len(out)-1].fin)
			if v.ini-pend.fin != hueco || anon != v.ini {
				t.ini = out[len(out)-1].fin
			}
		}
		out = append(out, t)
		pend, anon = v, v.fin
	}
	if len(out) == 0 {
		return todoElFichero
	}
	// Ni lo de después del último.
	out[len(out)-1].fin = math.MaxInt64
	return out
}

// tramosConDatos son los tramos de ruta que no son huecos; nil si no se sabe.
func tramosConDatos(ruta string) []tramo {
	f, err := abrirPropio(ruta, os.O_RDONLY)
	if err != nil {
		return nil
	}
	defer f.Close()
	ts, err := tramosDe(f)
	if err != nil {
		return nil
	}
	return ts
}

func tramosDe(f *os.File) ([]tramo, error) {
	ts := []tramo{}
	for off := int64(0); ; {
		data, err := f.Seek(off, seekData)
		if errors.Is(err, syscall.ENXIO) {
			return ts, nil
		}
		if err != nil {
			return nil, err
		}
		if off, err = f.Seek(data, seekHole); err != nil {
			return nil, err
		}
		ts = append(ts, tramo{data, off})
	}
}

func tamTramos(ts []tramo) (n int64) {
	for _, t := range ts {
		n += t.fin - t.ini
	}
	return n
}
