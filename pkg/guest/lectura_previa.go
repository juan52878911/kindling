package guest

// Devolver a la caché, al lanzar un programa, lo que tenía antes de soltarla.
//
// POST /drop-caches deja sin sus páginas a todo lo que no esté corriendo: el
// primer `node` después la vuelve a leer del disco, 48 MiB a golpe de fallo de
// página, con el vCPU parado en cada uno. Aquí se apunta, justo antes de
// soltar, qué tramos tenían en memoria los programas que ha lanzado el agente;
// y cuando uno se vuelve a lanzar se piden todos de una vez, para que el disco
// los vaya trayendo mientras el proceso arranca.
//
// Lo apuntado son posiciones de fichero, no contenido. No se lee nada hasta
// que el programa se lanza, así que una máquina que despierta y no lo usa no
// gasta memoria en él. Si el fichero cambió, se lee de más o de menos.

import (
	"context"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// maxLanzados es cuántas órdenes distintas se recuerdan, las últimas.
	maxLanzados = 8
	// maxPalabras acota las palabras de una orden que se buscan en el PATH.
	maxPalabras = 32
	// maxLecturaPrevia acota lo que se pide por adelantado en un lanzamiento.
	maxLecturaPrevia = 96 << 20
)

// plazoApuntar es lo que /drop-caches espera a que se apunte lo que hay; si no
// llega, esta vez no se apunta. Variable para los tests.
var plazoApuntar = 200 * time.Millisecond

// ordenLanzada es lo que hace falta para volver a encontrar sus programas.
type ordenLanzada struct {
	palabras []string
	path     string // "PATH=…", o vacío
	dir      string
}

func (o ordenLanzada) igual(p ordenLanzada) bool {
	return o.path == p.path && o.dir == p.dir && slices.Equal(o.palabras, p.palabras)
}

// tramosFichero son los tramos de un fichero que estaban en la caché.
type tramosFichero struct {
	ruta   string
	tramos []tramoFichero
}

// lecturaPrevia guarda las últimas órdenes y lo apuntado de cada programa.
type lecturaPrevia struct {
	mu       sync.Mutex
	ordenes  []ordenLanzada
	apuntado map[string][]tramosFichero // por ruta real del programa; se gasta al usarlo
}

var previa lecturaPrevia

// nuevaOrden separa una orden en palabras: `sh -c "node a.js"` también lanza
// node.
func nuevaOrden(argv, env []string, dir string) ordenLanzada {
	o := ordenLanzada{dir: dir}
	for _, a := range argv {
		for _, p := range strings.Fields(a) {
			if len(o.palabras) < maxPalabras && len(p) < 256 {
				o.palabras = append(o.palabras, p)
			}
		}
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			o.path = kv
		}
	}
	return o
}

// programas son las rutas reales de los programas que nombra la orden.
func (o ordenLanzada) programas() []string {
	var env, out []string
	if o.path != "" {
		env = []string{o.path}
	}
	for _, p := range o.palabras {
		f, err := lookPathEnv(p, env, o.dir)
		if err != nil {
			continue
		}
		if real, err := filepath.EvalSymlinks(f); err == nil && !slices.Contains(out, real) {
			out = append(out, real)
		}
	}
	return out
}

// lanza apunta la orden que se va a lanzar y, si sus programas se quedaron sin
// caché, la pide. No retrasa el lanzamiento: lo hace todo aparte.
func (l *lecturaPrevia) lanza(argv, env []string, dir string) {
	o := nuevaOrden(argv, env, dir)
	l.mu.Lock()
	l.ordenes = slices.DeleteFunc(l.ordenes, o.igual)
	l.ordenes = append(l.ordenes, o)
	if len(l.ordenes) > maxLanzados {
		l.ordenes = slices.Delete(l.ordenes, 0, 1)
	}
	pendiente := len(l.apuntado) > 0
	l.mu.Unlock()
	if pendiente {
		go l.pedir(o)
	}
}

func (l *lecturaPrevia) pedir(o ordenLanzada) {
	quedan := int64(maxLecturaPrevia)
	for _, p := range o.programas() {
		l.mu.Lock()
		fs := l.apuntado[p]
		delete(l.apuntado, p)
		l.mu.Unlock()
		for _, f := range fs {
			pedirTramos(f, &quedan)
		}
	}
}

func pedirTramos(f tramosFichero, quedan *int64) {
	h, err := abrirRegular(f.ruta)
	if err != nil {
		return
	}
	defer h.Close()
	for _, t := range f.tramos {
		if n := t.fin - t.ini; n <= *quedan {
			*quedan -= n
			leerPorAdelantado(h, t)
		}
	}
}

// apuntar mira qué tienen en la caché los programas de las órdenes recordadas.
// Lo que se apuntó y no se ha vuelto a lanzar se conserva: sigue sin estar en
// la caché.
func (l *lecturaPrevia) apuntar() {
	l.mu.Lock()
	ordenes, antes := slices.Clone(l.ordenes), maps.Clone(l.apuntado)
	l.mu.Unlock()
	if len(ordenes) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), plazoApuntar)
	defer cancel()
	hecho := make(chan map[string][]tramosFichero, 1)
	go func() {
		nuevo := map[string][]tramosFichero{}
		for _, o := range ordenes {
			for _, p := range o.programas() {
				if fs := antes[p]; len(fs) > 0 {
					nuevo[p] = fs
				}
				if len(nuevo[p]) > 0 || ctx.Err() != nil {
					continue
				}
				recorrerDependencias(ctx, p, map[string]bool{}, func(real string, h *os.File, tam int64) bool {
					if t := tramosEnCache(h, tam); len(t) > 0 {
						nuevo[p] = append(nuevo[p], tramosFichero{real, t})
					}
					return true
				})
			}
		}
		hecho <- nuevo
	}()
	select {
	case nuevo := <-hecho:
		l.mu.Lock()
		l.apuntado = nuevo
		l.mu.Unlock()
	case <-ctx.Done():
		log.Printf("drop-caches: no list of the cached programs after %v", plazoApuntar)
	}
}
