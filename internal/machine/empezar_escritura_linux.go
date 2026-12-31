package machine

import (
	"os"
	"syscall"
)

// empezarEscritura pide al kernel que vaya escribiendo ruta en disco, sin
// esperar. No dice si llegó: eso lo hace el fsync de después.
func empezarEscritura(ruta string) {
	const syncFileRangeWrite = 2
	f, err := os.Open(ruta)
	if err != nil {
		return
	}
	defer f.Close()
	_ = syscall.SyncFileRange(int(f.Fd()), 0, 0, syncFileRangeWrite)
}
