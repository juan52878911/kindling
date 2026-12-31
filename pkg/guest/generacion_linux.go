package guest

import (
	"log"
	"os"
	"path/filepath"
	"syscall"
)

// dirGeneracionRAM es dónde vive de verdad el directorio de generationFile: en
// el devtmpfs del invitado.
const dirGeneracionRAM = "/dev/.kindling"

// dirGeneracionEnRAM deja el directorio de generationFile como un enlace a la
// RAM. En una imagen de Docker /run está en el disco de la máquina: el agente lo
// ensuciaba en cada thaw, y el siguiente freeze pagaba por ello un fsync del
// overlay entero. Lo que guarda es de este arranque y no tiene que sobrevivirle.
//
// Un enlace y no un montaje: el entrypoint de una imagen puede vaciar /run, y un
// punto de montaje no se deja borrar. Si se lleva el enlace, el siguiente resync
// lo repone. Solo dentro de una microVM (kling.* en su línea de comandos): el
// agente también corre en los tests del anfitrión.
func dirGeneracionEnRAM() {
	if os.Geteuid() != 0 || len(cmdlineParams().values) == 0 {
		return
	}
	if err := enlazarEnRAM(filepath.Dir(generationFile), dirGeneracionRAM); err != nil {
		log.Printf("resync: %s stays on disk: %v", filepath.Dir(generationFile), err)
	}
}

func enlazarEnRAM(d, ram string) error {
	if enRAM(filepath.Dir(d)) {
		return nil // /run ya es un tmpfs
	}
	if !enRAM(filepath.Dir(ram)) {
		return &os.PathError{Op: "link", Path: ram, Err: syscall.ENOTSUP}
	}
	if err := os.Mkdir(ram, 0o755); err != nil && !os.IsExist(err) {
		return err
	}
	if a, err := os.Readlink(d); err == nil && a == ram {
		return nil
	}
	// Lo que dejara un agente anterior. Con algo más dentro, no se toca.
	_ = os.Remove(filepath.Join(d, filepath.Base(generationFile)))
	if err := os.Remove(d); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(d), 0o755); err != nil {
		return err
	}
	return os.Symlink(ram, d)
}

// enRAM dice si d está en un tmpfs (devtmpfs lo es). Variable para los tests.
var enRAM = func(d string) bool {
	const tmpfsMagic = 0x01021994
	var st syscall.Statfs_t
	return syscall.Statfs(d, &st) == nil && int64(st.Type) == tmpfsMagic
}
