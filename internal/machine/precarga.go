package machine

import (
	"context"
	"os"
	"slices"
	"sync"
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

// bufTrozo es por dónde pasan los volcados al copiarlos o leerlos por delante.
// Se reutilizan: un freeze pedía cuatro, y esos 4 MiB eran una vuelta entera del
// recolector de basura cada vez.
type bufTrozo [precargaTrozo]byte

var bufsTrozo = sync.Pool{New: func() any { return new(bufTrozo) }}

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
	b := bufsTrozo.Get().(*bufTrozo)
	defer bufsTrozo.Put(b)
	buf := b[:]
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
		n, seguir := leerFaltan(ctx, f, tramo{data, hole}, buf)
		leidos += n
		if !seguir {
			return leidos
		}
		off = hole
	}
	return leidos
}

// precargarTramos trae a la caché ts de path, huecos incluidos: son páginas a
// cero que el invitado devolvió y que volverá a pedir en cuanto lance algo.
func precargarTramos(ctx context.Context, path string, ts []tramo) (leidos int64) {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	b := bufsTrozo.Get().(*bufTrozo)
	defer bufsTrozo.Put(b)
	buf := b[:]
	for _, t := range ts {
		n, seguir := leerFaltan(ctx, f, t, buf)
		leidos += n
		if !seguir {
			break
		}
	}
	return leidos
}

// leerFaltan lee lo de t que no esté ya en la caché; false si hay que parar.
func leerFaltan(ctx context.Context, f *os.File, t tramo, buf []byte) (leidos int64, seguir bool) {
	for p := t.ini; p < t.fin; p += precargaVentana {
		for _, falta := range faltanEnCache(f, p, min(p+precargaVentana, t.fin)) {
			n, seguir := leerTramo(ctx, f, falta, buf)
			leidos += n
			if !seguir {
				return leidos, false
			}
		}
	}
	return leidos, true
}

// faltanEnCache son los tramos de f, dentro de [ini, fin), que no están en la
// caché de páginas; todo, si no se sabe. Leer lo que ya está solo lo copia:
// decenas de ms de CPU por despertar, justo mientras arranca el VMM.
func faltanEnCache(f *os.File, ini, fin int64) (faltan []tramo) {
	pag := int64(os.Getpagesize())
	ini -= ini % pag
	if ini >= fin {
		return nil
	}
	// Casi siempre está todo o no hay nada, y saberlo es mucho más barato que
	// preguntar página a página.
	if n, ok := contarEnCache(f, ini, fin); ok && n == (fin-ini+pag-1)/pag {
		return nil
	} else if ok && n == 0 {
		return []tramo{{ini, fin}}
	}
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
		if q := p + precargaAdelanto; q < t.fin {
			pedirLectura(f, q, min(precargaTrozo, t.fin-q))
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

// precargaTrozo es lo que precargar lee de una vez, precargaVentana de cuánto
// en cuánto mira qué falta y precargaAdelanto lo que va pidiendo por delante de
// lo que espera. Con más adelanto no se lee antes.
const (
	precargaTrozo    = 1 << 20
	precargaAdelanto = 2 * precargaTrozo
	precargaVentana  = 32 << 20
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

// precargarEnFondo lanza leer (precargar, precargarThaw…) sobre path en segundo
// plano si hay turno (precargasMax), y dice si lo lanzó. La precarga para
// cuando ctx se cancela: quien la lanza lo cancela si el thaw aborta.
func precargarEnFondo(ctx context.Context, path string, leer func(context.Context, string) int64) bool {
	if precargasEnCurso.Add(1) > precargasMax {
		precargasEnCurso.Add(-1)
		return false
	}
	go func() {
		defer precargasEnCurso.Add(-1)
		leer(ctx, path)
	}()
	return true
}

// zonasDespertar es lo que un invitado toca al despertar, en MiB desde el
// principio de su memoria o, en negativo, desde el final: abajo el núcleo y lo
// primero que repartió, arriba del todo sus tablas. Lo de en medio es sobre
// todo caché de ejecutables, que hará falta más tarde o nunca.
//
// Lo fija el núcleo del invitado y no la imagen: medido con 6.1 y 256 MiB, en
// alpine, node y python sale lo mismo, 18-20 MiB. Con otro núcleo se pediría de
// más o de menos, y solo costaría tiempo: lo que falte lo lee quien lo toque.
var (
	zonasDespertar = []zonaMemoria{{-8, -5}, {-2, 0}, {0, 10}, {16, 21}, {24, 35}}
	// zonasSueltas son las que toca solo en parte: se leen por delante, pero
	// guardarlas sin comprimir cuesta más disco del que ahorra en tiempo.
	zonasSueltas = []zonaMemoria{{-5, -2}, {10, 16}, {21, 24}, {35, 40}}
)

// zonaMemoria es [desde, hasta) en MiB; en negativo, contando desde el final.
type zonaMemoria [2]int64

// limites es la zona, en bytes, en un fichero de tam.
func (z zonaMemoria) limites(tam int64) (off, hasta int64) {
	off, hasta = z[0]<<20, z[1]<<20
	if z[0] < 0 {
		off, hasta = tam+off, tam+hasta
	}
	return max(off, 0), min(hasta, tam)
}

// precargarDespertar pide de golpe esas zonas, sin esperar a que lleguen:
// tienen que estar antes de que el VMM acabe de arrancar, y leídas una tras
// otra no llegan (en el almacén comprimido, ~100 µs cada 128 KiB). Devuelve los
// bytes pedidos. Donde no se puede pedir sin esperar, es precargar.
func precargarDespertar(ctx context.Context, path string) int64 {
	if !lecturaAsincrona {
		return precargar(ctx, path)
	}
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0
	}
	tam := fi.Size()
	var pedidos int64
	for _, z := range slices.Concat(zonasDespertar, zonasSueltas) {
		off, hasta := z.limites(tam)
		for off < hasta {
			ini, fin := siguientesDatos(f, off, tam)
			fin = min(fin, hasta)
			for p := ini; p < fin; p += precargaTrozo {
				if ctx.Err() != nil {
					return pedidos
				}
				n := min(precargaTrozo, fin-p)
				pedirLectura(f, p, n)
				pedidos += n
			}
			off = max(fin, ini)
		}
	}
	return pedidos
}

// precargaJuntaMax: hasta aquí el volcado entero se lee seguido de lo del
// despertar. Por encima, lo demás espera a que la máquina conteste.
const precargaJuntaMax = 64 << 20

// precargarThaw es precargarDespertar y, seguido, el resto.
func precargarThaw(ctx context.Context, path string) int64 {
	if !lecturaAsincrona {
		return precargar(ctx, path)
	}
	precargarDespertar(ctx, path)
	return precargar(ctx, path)
}
