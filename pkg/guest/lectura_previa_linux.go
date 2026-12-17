package guest

import (
	"os"
	"syscall"
	"unsafe"
)

const paginaCache = 4096

// tramosEnCache son los trozos de f (de tam bytes) que están en la caché de
// página, según mincore: solo mira, no lee el fichero.
func tramosEnCache(f *os.File, tam int64) []tramoFichero {
	if tam <= 0 {
		return nil
	}
	b, err := syscall.Mmap(int(f.Fd()), 0, int(tam), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil
	}
	defer syscall.Munmap(b)
	v := make([]byte, (tam+paginaCache-1)/paginaCache)
	if _, _, e := syscall.Syscall(syscall.SYS_MINCORE, uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), uintptr(unsafe.Pointer(&v[0]))); e != 0 {
		return nil
	}
	var out []tramoFichero
	for i := range v {
		if v[i]&1 == 0 {
			continue
		}
		ini := int64(i) * paginaCache
		if n := len(out); n > 0 && out[n-1].fin == ini {
			out[n-1].fin += paginaCache
		} else {
			out = append(out, tramoFichero{ini, ini + paginaCache})
		}
	}
	return out
}

// leerPorAdelantado pide al kernel que traiga t a la caché. Que falle da
// igual: el programa lo leerá cuando lo toque.
func leerPorAdelantado(f *os.File, t tramoFichero) {
	// readahead(2) trae como mucho lo que cabe en una ventana (la mayor entre
	// read_ahead_kb y la petición máxima del disco), así que se pide a trozos.
	const trozo = 1 << 20
	for a := t.ini; a < t.fin; a += trozo {
		_, _, _ = syscall.Syscall(syscall.SYS_READAHEAD, f.Fd(), uintptr(a), uintptr(min(trozo, t.fin-a)))
	}
}
