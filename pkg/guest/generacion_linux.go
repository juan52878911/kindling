package guest

import (
	"log"
	"os"
	"path/filepath"
	"syscall"
)

// montarDirGeneracion pone en RAM el directorio de generationFile. En una imagen
// de Docker /run está en el disco de la máquina: el agente lo ensuciaba en cada
// thaw, y el siguiente freeze pagaba por ello un fsync del overlay entero. Lo que
// guarda es de este arranque y no tiene que sobrevivirle. Solo dentro de una
// microVM (kling.* en su línea de comandos): el agente también corre en los tests del anfitrión.
func montarDirGeneracion() {
	if os.Geteuid() != 0 || len(cmdlineParams().values) == 0 {
		return
	}
	d := filepath.Dir(generationFile)
	var st syscall.Statfs_t
	const tmpfsMagic = 0x01021994
	if err := os.MkdirAll(d, 0o755); err != nil {
		return
	}
	if err := syscall.Statfs(d, &st); err == nil && int64(st.Type) == tmpfsMagic {
		return
	}
	if err := syscall.Mount("tmpfs", d, "tmpfs", syscall.MS_NOSUID|syscall.MS_NODEV|syscall.MS_NOEXEC, "mode=755,size=64k"); err != nil {
		log.Printf("resync: %s stays on disk: %v", d, err)
	}
}
