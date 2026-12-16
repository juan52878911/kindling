package machine

import (
	"context"
	"fmt"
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

// memoriaPrevia es lo que hay en disco de la RAM de una máquina en su última
// carga o volcado: ficheros abiertos, de abajo arriba.
type memoriaPrevia struct {
	capas []*os.File
	// mapeada: el VMM tiene mapeado justo eso, y por sus mapeos se sabe qué
	// tramos ha devuelto desde entonces (ramDeSuFichero).
	mapeada bool
}

func (p *memoriaPrevia) cerrar() {
	for _, f := range p.capas {
		f.Close()
	}
}

// vivos son los tramos de las capas que siguen siendo RAM del invitado, con el
// VMM pid en pausa.
func (p *memoriaPrevia) vivos(pid int) []tramo {
	if !p.mapeada {
		return todoElFichero
	}
	return ramDeSuFichero(pid)
}

// memoriaCargada apunta desde qué volcado completo cuenta el VMM pid sus
// páginas sucias: el que cargó (mapeada) o el último que hizo. Solo en memoria:
// tras reiniciarse el daemon, el siguiente volcado es entero.
type memoriaCargada struct {
	pid     int
	ruta    string
	fi      os.FileInfo
	mapeada bool
}

func (m *Manager) apuntarMemoriaCargada(id string, pid int, ruta string, mapeada bool) {
	if fi, err := os.Lstat(ruta); err == nil && fi.Mode().IsRegular() {
		m.memoriaCargada.Store(id, memoriaCargada{pid, ruta, fi, mapeada})
	}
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
	return &memoriaPrevia{capas: []*os.File{f}, mapeada: c.mapeada}
}

// memoriaEnDisco es volcadoPrevio también para una copia: su base más lo
// fundido en congelados anteriores.
func (m *Manager) memoriaEnDisco(mc *api.Machine) *memoriaPrevia {
	if mc.DiffBase == "" {
		return m.volcadoPrevio(mc)
	}
	dir := m.dir(mc.ID)
	if !congelarEnDiff() || !huecosFiables(filepath.Dir(dir)) {
		return nil
	}
	base, err := os.Open(mc.DiffBase)
	if err != nil {
		return nil
	}
	p := &memoriaPrevia{capas: []*os.File{base}, mapeada: true}
	if _, err := os.Lstat(filepath.Join(dir, "mem.file")); os.IsNotExist(err) {
		return p // no se ha congelado nunca
	}
	acum, err := m.fuenteDiff(mc.ID, dir)
	if err == nil {
		var f *os.File
		if f, err = abrirPropio(acum, os.O_RDONLY); err == nil {
			p.capas = append(p.capas, f)
			return p
		}
	}
	p.cerrar()
	return nil
}

// armarMemoria crea mem, un volcado completo: las capas de previa, solo en los
// tramos vivos (los que el invitado no ha devuelto), y encima diff, que borra.
// No sincroniza: quien necesita que sea durable lo hace con el resto.
func armarMemoria(ctx context.Context, previa *memoriaPrevia, vivos []tramo, diff, mem string) (err error) {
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
	for _, capa := range previa.capas {
		if err := escribirTramos(ctx, capa, mem, vivos); err != nil {
			return fmt.Errorf("copying the memory it started from: %w", err)
		}
	}
	if err := escribirDiff(ctx, diff, mem); err != nil {
		return fmt.Errorf("writing what changed since: %w", err)
	}
	return nil
}
