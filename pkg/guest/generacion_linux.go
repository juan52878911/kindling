package guest

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// dirGeneracionRAM es dónde vive de verdad la generación: en el devtmpfs del
// invitado, en un directorio donde solo escribe root.
const dirGeneracionRAM = "/dev/.kindling"

// ficheroGeneracion es dónde escribe el agente la generación. generationFile
// queda como un nombre más para llegar a ella.
//
// Nunca se escribe a través de ese nombre: en una imagen con /run escribible
// por otro usuario, ese usuario cambia el enlace por un directorio suyo, y el
// agente, que es root, escribiría donde él apuntara. Y en una imagen de Docker
// /run está en el disco de la máquina: cada thaw lo ensuciaba, y el siguiente
// freeze pagaba por ello un fsync del overlay entero.
//
// Solo dentro de una microVM (kling.* en su línea de comandos): el agente
// también corre en los tests del anfitrión.
func ficheroGeneracion() string {
	if os.Geteuid() != 0 || len(cmdlineParams().values) == 0 {
		return generationFile
	}
	return generacionEnRAM(generationFile, dirGeneracionRAM)
}

func generacionEnRAM(publico, ram string) string {
	if err := dirPropioEnRAM(ram); err != nil {
		log.Printf("resync: %s stays on disk: %v", publico, err)
		return publico
	}
	if err := enlazarDir(filepath.Dir(publico), ram, filepath.Base(publico)); err != nil {
		log.Printf("resync: %s does not lead to %s: %v", publico, ram, err)
	}
	return filepath.Join(ram, filepath.Base(publico))
}

// dirPropioEnRAM crea ram si falta y comprueba que nadie más escribe en él.
func dirPropioEnRAM(ram string) error {
	if !enRAM(filepath.Dir(ram)) {
		return fmt.Errorf("%s is not in RAM", filepath.Dir(ram))
	}
	if err := os.Mkdir(ram, 0o755); err != nil && !os.IsExist(err) {
		return err
	}
	fi, err := os.Lstat(ram)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || fi.Mode().Perm()&0o022 != 0 || !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s is not a directory of its own", ram)
	}
	return nil
}

// enlazarDir deja d como un enlace a ram. Un enlace y no un montaje: el
// entrypoint de una imagen puede vaciar /run, y un punto de montaje no se deja
// borrar. Si se lleva el enlace, el siguiente resync lo repone. Del directorio
// que dejara un agente anterior quita su fichero y los temporales que dejó a
// medias (un disco lleno); con algo más dentro, no lo toca.
func enlazarDir(d, ram, fichero string) error {
	if a, err := os.Readlink(d); err == nil && a == ram {
		return nil
	}
	if fd, err := syscall.Open(d, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0); err == nil {
		viejo := os.NewFile(uintptr(fd), d)
		nombres, _ := viejo.Readdirnames(-1)
		for _, n := range nombres {
			if n == fichero || strings.HasPrefix(n, fichero+".") && strings.HasSuffix(n, ".tmp") {
				_ = syscall.Unlinkat(fd, n)
			}
		}
		viejo.Close()
	}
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
