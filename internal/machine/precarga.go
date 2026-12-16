package machine

import (
	"context"
	"os"
	"sync/atomic"
)

// precargar trae un fichero a la caché de página leyéndolo entero, en
// segundo plano. Es la otra mitad de dropCache: Freeze saca de la caché el
// mem.file de una máquina congelada, y Thaw lo vuelve a pedir en cuanto sabe
// que lo va a cargar, antes de montar la red y lanzar el VMM. Así la lectura
// del disco corre a la vez que eso, y no a golpe de fallo de página cuando el
// invitado despierta (medido: 55 ms de resync y 12 ms de primera petición que
// se iban en eso; ver docs/despertar.md).
//
// Se lee de verdad y no con POSIX_FADV_WILLNEED: el kernel acota ese
// readahead a su ventana (unos cientos de KiB), y medido no cambió nada.
// SEEK_DATA/SEEK_HOLE saltan los huecos del perforado, que no cuestan E/S.
// Si algo falla, no pasa nada: el invitado leerá lo que le falte al tocarlo.
//
// En macOS igual: kling-hv mapea el mem.file con MAP_PRIVATE y la RAM del
// invitado entra al primer toque, desde la caché unificada o, si el fichero
// salió de ella (presión de memoria, un reinicio), desde el SSD. Medido en un
// M4 con alpine de 256 MiB (52 MiB asignados) y el fichero fuera de la caché:
// resync de 80 ms sin precarga frente a 2,3 ms con ella (medianas de 7).
//
// Lee de trozo en trozo (precargaTrozo) y mira ctx entre uno y otro: un thaw
// que aborta deja de leer en el acto, en vez de seguir trayendo hasta
// precargaMaxBytes de un volcado que ya nadie va a cargar. Devuelve cuántos
// bytes leyó: los que ya estaban en la caché no cuentan (faltanEnCache).
func precargar(ctx context.Context, path string) int64 {
	return precargarComo(ctx, path, path)
}

// precargarComo trae a la caché los tramos de path que en mapa son datos.
func precargarComo(ctx context.Context, path, mapa string) int64 {
	g, err := os.Open(mapa)
	if err != nil {
		return 0
	}
	defer g.Close()
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0
	}
	size := fi.Size()
	buf := make([]byte, precargaTrozo)
	var leidos int64
	for off := int64(0); off < size; {
		data, err := g.Seek(off, seekData)
		if err != nil {
			return leidos // ENXIO: no quedan datos
		}
		hole, err := g.Seek(data, seekHole)
		if err != nil {
			hole = size
		}
		for p := data; p < hole; p += precargaVentana {
			for _, t := range faltanEnCache(f, p, min(p+precargaVentana, hole)) {
				n, seguir := leerTramo(ctx, f, t, buf)
				leidos += n
				if !seguir {
					return leidos
				}
			}
		}
		off = hole
	}
	return leidos
}

// faltanEnCache son los tramos de f, dentro de [ini, fin), que no están en la
// caché de páginas; todo, si no se sabe. Leer lo que ya está solo lo copia:
// decenas de ms de CPU por despertar, justo mientras arranca el VMM.
func faltanEnCache(f *os.File, ini, fin int64) (faltan []tramo) {
	pag := int64(os.Getpagesize())
	ini -= ini % pag
	vec := paginasEnCache(f, ini, fin)
	if vec == nil {
		return []tramo{{ini, fin}}
	}
	for i, v := range vec {
		if v&1 != 0 {
			continue
		}
		p := ini + int64(i)*pag
		if n := len(faltan); n > 0 && faltan[n-1].fin == p {
			faltan[n-1].fin = min(p+pag, fin)
		} else {
			faltan = append(faltan, tramo{p, min(p+pag, fin)})
		}
	}
	return faltan
}

// leerTramo lee t de f, para traerlo a la caché; false si hay que parar.
func leerTramo(ctx context.Context, f *os.File, t tramo, buf []byte) (leidos int64, seguir bool) {
	for p := t.ini; p < t.fin; {
		if ctx.Err() != nil {
			return leidos, false
		}
		n := min(int64(len(buf)), t.fin-p)
		k, err := f.ReadAt(buf[:n], p)
		leidos += int64(max(k, 0))
		if k <= 0 || (err != nil && int64(k) < n) {
			return leidos, false
		}
		p += int64(k)
	}
	return leidos, true
}

// precargaTrozo es lo que precargar lee de una vez, y precargaVentana de
// cuánto en cuánto mira qué falta.
const (
	precargaTrozo   = 1 << 20
	precargaVentana = 32 << 20
)

// precargasMax es cuántas precargas de thaw corren a la vez en el daemon.
// Antes cada thaw lanzaba la suya sin tope: una tormenta de thaws (el gateway
// despertando a la vez lo que congeló) eran decenas de lecturas secuenciales
// de hasta precargaMaxBytes cada una peleándose por el mismo disco, y ninguna
// terminaba antes de que su invitado despertara, que es para lo que sirven.
// Con el tope, las que no caben no se lanzan: el invitado de esas lee lo que
// toque al tocarlo, como sin precarga, y las que corren acaban a tiempo.
const precargasMax = 4

// precargasEnCurso cuenta las precargas de thaw que corren (precargarEnFondo).
var precargasEnCurso atomic.Int32

// precargarEnFondo lanza precargar de path en segundo plano si hay turno
// (precargasMax), y dice si lo lanzó. La precarga para cuando ctx se cancela:
// quien la lanza lo cancela si el thaw aborta.
func precargarEnFondo(ctx context.Context, path string) bool {
	if precargasEnCurso.Add(1) > precargasMax {
		precargasEnCurso.Add(-1)
		return false
	}
	go func() {
		defer precargasEnCurso.Add(-1)
		precargar(ctx, path)
	}()
	return true
}
