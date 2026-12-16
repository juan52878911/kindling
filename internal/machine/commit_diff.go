package machine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/juan52878911/kindling/pkg/api"
)

// Guardar una copia sin volcar su RAM entera.
//
// Una copia con seguimiento (diff_volcado.go) ya tiene casi toda su memoria en
// disco: es la de su base, más lo fundido en congelados anteriores, más lo que
// ha escrito desde entonces. Un commit o un fork vuelca en pausa solo eso
// último y arma el fichero después, con la plantilla ya reanudada. El
// resultado es un volcado completo como cualquier otro: no depende de la base.

// memoriaEnDisco da los ficheros que, uno sobre otro, son la RAM de la copia
// en su última carga o volcado, o nil si no los hay y toca volcarla entera.
func (m *Manager) memoriaEnDisco(mc *api.Machine) []string {
	dir := m.dir(mc.ID)
	if mc.DiffBase == "" || !congelarEnDiff() || !existe(mc.DiffBase) || !huecosFiables(filepath.Dir(dir)) {
		return nil
	}
	capas := []string{mc.DiffBase}
	if _, err := os.Lstat(filepath.Join(dir, "mem.file")); os.IsNotExist(err) {
		return capas // no se ha congelado nunca
	}
	acum, err := m.fuenteDiff(mc.ID, dir)
	if err != nil {
		return nil
	}
	return append(capas, acum)
}

// armarMemoria convierte el diferencial mem en un volcado completo: capas, de
// abajo arriba y solo en los tramos que el invitado no ha devuelto
// (ramDeSuFichero), y él encima. No sincroniza: quien necesita que sea durable
// lo hace con el resto del snapshot.
func armarMemoria(ctx context.Context, capas []string, vivos []tramo, mem string) (err error) {
	diff := filepath.Join(filepath.Dir(mem), memDiff)
	if err := os.Rename(mem, diff); err != nil {
		return err
	}
	defer func() {
		if rerr := os.Remove(diff); rerr != nil && err == nil {
			err = rerr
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
	for i, capa := range capas {
		abrir := func(p string) (*os.File, error) { return abrirPropio(p, os.O_RDONLY) }
		if i == 0 {
			// La base es del daemon, y los jails la enlazan (enlaces duros).
			abrir = os.Open
		}
		c, err := abrir(capa)
		if err != nil {
			return err
		}
		err = escribirTramos(ctx, c, mem, vivos)
		c.Close()
		if err != nil {
			return fmt.Errorf("copying the memory it started from: %w", err)
		}
	}
	if err := escribirDiff(ctx, diff, mem); err != nil {
		return fmt.Errorf("writing what changed since: %w", err)
	}
	return nil
}
