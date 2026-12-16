package machine

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"syscall"

	"github.com/juan52878911/kindling/pkg/api"
)

// Volcados completos sin volcar la RAM entera.
//
// Con seguimiento de páginas sucias (diff_volcado.go), casi toda la memoria de
// una máquina restaurada ya está en disco: es la del fichero del que cargó más
// lo que ha escrito desde entonces. Un save, un fork, o el freeze de una
// máquina que despertó de su propio volcado, vuelcan en pausa solo lo escrito y
// arman el fichero después, sobre una copia de lo que ya había. El resultado es
// un volcado completo como cualquier otro, que no depende de nada más.

// memoriaCargada apunta desde qué volcado completo cuenta el VMM pid sus
// páginas sucias: el que cargó (mapeada) o el último que hizo. Solo en memoria:
// tras reiniciarse el daemon, el siguiente volcado es entero.
type memoriaCargada struct {
	pid     int
	ruta    string
	fi      os.FileInfo
	mapeada bool
}

// mirarMemoria prepara el apunte de ruta. Quien va a lanzar un VMM sobre ella
// lo llama antes: después, un VMM comprometido podría haberla cambiado en el
// directorio de su máquina por un enlace a otro sitio.
func (m *Manager) mirarMemoria(id, ruta string) memoriaCargada {
	if m.alm != nil && nombreSeguro(id) == nil {
		if dst, err := os.Readlink(ruta); err == nil && dst == filepath.Join(m.alm.dirInstancia(id), memFull) {
			ruta = dst
		}
	}
	c := memoriaCargada{ruta: ruta, mapeada: true}
	if fi, err := os.Lstat(ruta); err == nil && fi.Mode().IsRegular() {
		c.fi = fi
	}
	return c
}

func (m *Manager) apuntarMemoriaCargada(id string, pid int, c memoriaCargada) {
	if c.fi != nil && pid > 0 {
		c.pid = pid
		m.memoriaCargada.Store(id, c)
	}
}

// memoriaPrevia es el volcado completo desde el que cuenta el VMM de una
// máquina, abierto.
type memoriaPrevia struct {
	memoriaCargada
	f *os.File
}

// volcadoPrevio abre el volcado completo desde el que cuenta el VMM de mc, o
// da nil si no lo hay o ya no es el mismo fichero.
func (m *Manager) volcadoPrevio(mc *api.Machine) *memoriaPrevia {
	v, ok := m.memoriaCargada.Load(mc.ID)
	if !ok || !congelarEnDiff() {
		return nil
	}
	c := v.(memoriaCargada)
	if c.pid != mc.PID || !huecosFiables(filepath.Dir(m.dir(mc.ID))) {
		return nil
	}
	fd, err := syscall.Open(c.ruta, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	f := os.NewFile(uintptr(fd), c.ruta)
	if fi, err := f.Stat(); err != nil || !os.SameFile(fi, c.fi) {
		f.Close()
		return nil
	}
	return &memoriaPrevia{c, f}
}

// vivos son los tramos del volcado que siguen siendo RAM del invitado, con su
// VMM en pausa.
func (p *memoriaPrevia) vivos() []tramo {
	if !p.mapeada {
		return todoElFichero
	}
	return ramDeSuFichero(p.pid)
}

// armarMemoria crea mem, un volcado completo: previa, solo en los tramos vivos
// (los que el invitado no ha devuelto), y encima diff, que borra.
// No sincroniza: quien necesita que sea durable lo hace con el resto.
func armarMemoria(ctx context.Context, previa *os.File, vivos []tramo, diff, mem string) (err error) {
	defer func() {
		if rerr := os.Remove(diff); rerr != nil && err == nil {
			err = rerr
		}
		if err != nil {
			_ = os.Remove(mem)
		}
	}()
	// Del mismo dueño y con los mismos permisos que el que escribió el VMM.
	d, err := abrirPropio(diff, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer d.Close()
	fi, err := d.Stat()
	if err != nil {
		return err
	}
	f, err := os.OpenFile(mem, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(fi.Size()); err != nil {
		return err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
		if err := f.Chown(int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
	}
	if err := f.Chmod(fi.Mode().Perm()); err != nil {
		return err
	}
	if err := escribirTramos(ctx, previa, mem, vivos); err != nil {
		return fmt.Errorf("copying the memory it started from: %w", err)
	}
	if err := escribirDiff(ctx, diff, mem); err != nil {
		return fmt.Errorf("writing what changed since: %w", err)
	}
	return nil
}

// actualizarFull pone al día mem.full en el almacén tras un freeze en
// diferencial: es la misma memoria que tenía mapeada el VMM, y solo le falta lo
// escrito desde entonces (los tramos nuevos del diff acumulado). Frente a
// rehacerla (materializarFull), lo demás sigue en la caché de páginas y el
// siguiente thaw no lo lee del disco. Solo con el volcado ya a salvo: el VMM,
// en pausa y sin vuelta atrás, la tiene aún mapeada. "" si no se pudo: hay que
// rehacerla.
func (m *Manager) actualizarFull(ctx context.Context, mc *api.Machine, dir string, previa *memoriaPrevia, nuevos []tramo) string {
	if previa == nil || m.alm == nil || m.cow.actual() != cowModoStore ||
		previa.ruta != filepath.Join(m.alm.dirInstancia(mc.ID), memFull) {
		return ""
	}
	acum, err := m.fuenteDiff(mc.ID, dir)
	if err != nil {
		return ""
	}
	f, err := abrirPropio(acum, os.O_RDONLY)
	if err != nil {
		return ""
	}
	defer f.Close()
	if err := m.alm.actualizarMemoria(ctx, mc.ID, f, nuevos); err != nil {
		log.Printf("warning: freeze %s: could not bring its memory for the next thaw up to date, building it again: %v", mc.Name, err)
		return ""
	}
	return m.sellarFull(mc, previa.ruta, acum)
}
