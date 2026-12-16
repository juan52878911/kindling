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
// abajo arriba, y él encima. No sincroniza: quien necesita que sea durable lo
// hace con el resto del snapshot.
func armarMemoria(ctx context.Context, capas []string, mem string) (err error) {
	diff := filepath.Join(filepath.Dir(mem), memDiff)
	if err := os.Rename(mem, diff); err != nil {
		return err
	}
	defer func() {
		if rerr := os.Remove(diff); rerr != nil && err == nil {
			err = rerr
		}
	}()
	if err := clonarFichero(capas[0], mem); err != nil {
		if err := copiarFicheroDisperso(ctx, capas[0], mem); err != nil {
			return fmt.Errorf("copying the memory it started from: %w", err)
		}
	}
	// Del mismo dueño y con los mismos permisos que el que escribió el VMM.
	d, err := abrirPropio(diff, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer d.Close()
	f, err := abrirPropio(mem, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := d.Stat()
	if err != nil {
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
	for _, capa := range append(capas[1:len(capas):len(capas)], diff) {
		if err := escribirDiff(ctx, capa, mem); err != nil {
			return fmt.Errorf("writing what changed since: %w", err)
		}
	}
	return nil
}
