package guest

// Leer los ficheros del servicio antes de congelar un snapshot por imagen.
//
// Lo que el invitado lee de su disco se queda en su caché de página, y para el
// host eso es memoria PRIVADA de esa máquina: diez máquinas de la misma imagen
// de node guardan diez copias del binario (~60 MiB cada una, medido), además
// de la que ya hay en la caché del host. En cambio lo que ya está en el
// volcado del que se restauran es una sola copia para todas, porque se mapea
// del mismo fichero. Así que la máquina de preparación lee aquí los ejecutables
// de la imagen y sus bibliotecas: entran en el volcado, las copias los
// comparten y además arrancan sin leerlos del disco.
//
// De un ELF se lee solo lo que el kernel mapea al ejecutarlo, y sin sus tablas
// de datos enormes: lo demás es disco del snapshot que nadie usa (tramosELF).
//
// Solo LEE ficheros de la imagen, los mismos que tiene cualquiera que la
// arranque: no ejecuta nada, y no entra nada de ninguna máquina.

import (
	"bufio"
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
)

const (
	// plazoPrecalentar acota la lectura: el host espera al agente de la
	// máquina de preparación 20 s.
	plazoPrecalentar = 8 * time.Second
	// maxPrecalentarMiB acota lo que se lee; es disco que ocupa el snapshot.
	maxPrecalentarMiB = 192
	// maxFicherosPrecalentar corta un árbol de dependencias disparatado.
	maxFicherosPrecalentar = 64
)

// dirsBiblioteca es donde buscan sus bibliotecas musl y glibc sin configurar.
var dirsBiblioteca = []string{"/lib", "/usr/lib", "/usr/local/lib", "/lib64", "/usr/lib64",
	"/lib/x86_64-linux-gnu", "/usr/lib/x86_64-linux-gnu", "/lib/aarch64-linux-gnu", "/usr/lib/aarch64-linux-gnu"}

// precalentador lee ficheros y lo que necesitan, cada uno una vez.
type precalentador struct {
	vistos map[string]bool
	quedan int64 // bytes que aún se pueden leer
	leido  int64
}

// precalentarServicio lee los ejecutables que nombra el servicio de la imagen
// y sus bibliotecas. Nunca falla: lo que no se pueda leer se salta.
func precalentarServicio(ctx context.Context, spec api.ServiceSpec, env []string, topeMiB int) (ficheros int, bytes int64) {
	ctx, cancel := context.WithTimeout(ctx, plazoPrecalentar)
	defer cancel()
	p := &precalentador{vistos: map[string]bool{}, quedan: int64(topeMiB) << 20}
	// Todos los argumentos, no solo el primero: lo normal en una imagen de
	// Docker es "docker-entrypoint.sh node", y el que pesa es el segundo.
	for _, a := range spec.Argv {
		if f, err := lookPathEnv(a, env, spec.WorkingDir); err == nil {
			p.fichero(ctx, f)
		}
	}
	return len(p.vistos), p.leido
}

// fichero lee f, y después lo que f necesita para ejecutarse.
func (p *precalentador) fichero(ctx context.Context, f string) {
	recorrerDependencias(ctx, f, p.vistos, func(_ string, h *os.File, tam int64) bool {
		tramos := tramosELF(h, tam)
		var total int64
		for _, t := range tramos {
			total += t.fin - t.ini
		}
		if total > p.quedan {
			return false
		}
		for _, t := range tramos {
			n, _ := io.Copy(io.Discard, lectorCtx{ctx, io.NewSectionReader(h, t.ini, t.fin-t.ini)})
			p.leido += n
			p.quedan -= n
		}
		return true
	})
}

// recorrerDependencias llama a visita con f y con lo que f necesita para
// ejecutarse: el intérprete de un script, o el cargador y las bibliotecas de
// un ELF. Cada fichero una vez (vistos, por ruta real). Si visita devuelve
// false, ese fichero no cuenta como visto ni se sigue por él.
func recorrerDependencias(ctx context.Context, f string, vistos map[string]bool, visita func(real string, h *os.File, tam int64) bool) {
	real, err := filepath.EvalSymlinks(f)
	if err != nil || vistos[real] || len(vistos) >= maxFicherosPrecalentar || ctx.Err() != nil {
		return
	}
	h, err := abrirRegular(real)
	if err != nil {
		return
	}
	defer h.Close()
	st, err := h.Stat()
	// Los de tamaño 0 incluyen los de /proc, que pueden no acabar de leerse.
	if err != nil || st.Size() == 0 || !visita(real, h, st.Size()) {
		return
	}
	vistos[real] = true
	for _, d := range dependencias(h) {
		if d == "" {
			continue
		}
		if strings.Contains(d, "/") {
			recorrerDependencias(ctx, d, vistos, visita)
			continue
		}
		for _, dir := range dirsBiblioteca {
			if c := filepath.Join(dir, d); existeRegular(c) {
				recorrerDependencias(ctx, c, vistos, visita)
				break
			}
		}
	}
}

// abrirRegular abre f solo si es un fichero normal: abrir una tubería se
// quedaría esperando a que alguien la abra por el otro lado.
func abrirRegular(f string) (*os.File, error) {
	if !existeRegular(f) {
		return nil, os.ErrInvalid
	}
	return os.Open(f)
}

func existeRegular(f string) bool {
	st, err := os.Stat(f)
	return err == nil && st.Mode().IsRegular()
}

// dependencias son el intérprete de un script (#!) o el cargador y las
// bibliotecas (DT_NEEDED) de un ELF, hasta maxFicherosPrecalentar.
//
// Lee los segmentos a mano, y no con debug/elf, porque el fichero es de la
// imagen: debug/elf descomprime secciones y carga tablas enteras, y con un ELF
// hecho a propósito eso agota la memoria del invitado.
func dependencias(f io.ReaderAt) []string {
	_, progs, ok := cabeceraELF(f)
	if !ok {
		linea, _ := bufio.NewReader(io.NewSectionReader(f, 0, 256)).ReadString('\n')
		if c := strings.Fields(strings.TrimPrefix(linea, "#!")); strings.HasPrefix(linea, "#!") {
			return c[:min(1, len(c))]
		}
		return nil
	}
	var libs []string
	var dyn []elf.Dyn64
	for _, p := range progs {
		switch elf.ProgType(p.Type) {
		case elf.PT_INTERP:
			libs = append(libs, cadenaEn(f, int64(p.Off)))
		case elf.PT_DYNAMIC:
			dyn = make([]elf.Dyn64, min(p.Filesz/16, 1024))
			if !leerEn(f, int64(p.Off), dyn) {
				return libs
			}
		}
	}
	// La tabla de cadenas viene como dirección: hay que pasarla a posición.
	cadenas := int64(-1)
	for _, d := range dyn {
		if elf.DynTag(d.Tag) != elf.DT_STRTAB {
			continue
		}
		for _, p := range progs {
			if elf.ProgType(p.Type) == elf.PT_LOAD && d.Val >= p.Vaddr && d.Val-p.Vaddr < p.Filesz {
				cadenas = int64(p.Off + d.Val - p.Vaddr)
			}
		}
	}
	for _, d := range dyn {
		if cadenas >= 0 && elf.DynTag(d.Tag) == elf.DT_NEEDED && len(libs) < maxFicherosPrecalentar {
			libs = append(libs, cadenaEn(f, cadenas+int64(d.Val)))
		}
	}
	return libs
}

// tramoFichero es [ini, fin) de un fichero.
type tramoFichero struct{ ini, fin int64 }

const (
	// objetoEnorme es desde qué tamaño un objeto de datos de un ejecutable no
	// se lee por adelantado. Son tablas de las que cada programa mira unas
	// pocas páginas: en node, 32 de sus 108 MiB son los datos de ICU.
	objetoEnorme = 1 << 20
	// maxSimbolos acota la tabla de símbolos que se recorre (node: 90.000).
	maxSimbolos = 1 << 20
)

// tramosELF son los trozos de f que merece la pena leer: de un ELF, sus
// segmentos PT_LOAD (fuera quedan los símbolos de depuración, 16 MiB en node)
// menos los objetos de datos enormes; de lo demás, o de un ELF que no se
// entiende, el fichero entero.
func tramosELF(f io.ReaderAt, tam int64) []tramoFichero {
	entero := []tramoFichero{{0, tam}}
	h, progs, ok := cabeceraELF(f)
	if !ok {
		return entero
	}
	var cargados []tramoFichero
	for _, p := range progs {
		if elf.ProgType(p.Type) != elf.PT_LOAD || p.Filesz == 0 {
			continue
		}
		if p.Off > uint64(tam) || p.Filesz > uint64(tam)-p.Off {
			return entero
		}
		t := tramoFichero{int64(p.Off), int64(p.Off + p.Filesz)}
		if n := len(cargados); n > 0 && t.ini < cargados[n-1].fin {
			return entero // el estándar los pone en orden y sin pisarse
		}
		cargados = append(cargados, t)
	}
	if len(cargados) == 0 {
		return entero
	}
	for _, o := range objetosEnormes(f, h, progs) {
		cargados = quitarTramo(cargados, o)
	}
	return cargados
}

// quitarTramo devuelve ts sin las páginas que caen enteras dentro de o.
func quitarTramo(ts []tramoFichero, o tramoFichero) []tramoFichero {
	const pagina = 4096
	o.ini, o.fin = (o.ini+pagina-1)&^(pagina-1), o.fin&^(pagina-1)
	var out []tramoFichero
	for _, t := range ts {
		if a := (tramoFichero{t.ini, min(t.fin, o.ini)}); a.ini < a.fin {
			out = append(out, a)
		}
		if b := (tramoFichero{max(t.ini, o.fin), t.fin}); b.ini < b.fin && o.ini < o.fin {
			out = append(out, b)
		}
	}
	return out
}

// objetosEnormes son los objetos de datos de objetoEnorme o más que nombra la
// tabla de símbolos dinámica, como posiciones del fichero.
func objetosEnormes(f io.ReaderAt, h elf.Header64, progs []elf.Prog64) []tramoFichero {
	secs := make([]elf.Section64, min(h.Shnum, 256))
	if h.Shentsize != uint16(binary.Size(elf.Section64{})) || !leerEn(f, int64(h.Shoff), secs) {
		return nil
	}
	var out []tramoFichero
	for _, s := range secs {
		if elf.SectionType(s.Type) != elf.SHT_DYNSYM || s.Entsize != elf.Sym64Size || s.Off > 1<<62 {
			continue
		}
		n := min(s.Size/s.Entsize, maxSimbolos)
		r := bufio.NewReaderSize(io.NewSectionReader(f, int64(s.Off), int64(n)*elf.Sym64Size), 256<<10)
		var b [elf.Sym64Size]byte
		for range n {
			if _, err := io.ReadFull(r, b[:]); err != nil {
				return out
			}
			valor, tam := binary.LittleEndian.Uint64(b[8:]), binary.LittleEndian.Uint64(b[16:])
			if tam < objetoEnorme || elf.ST_TYPE(b[4]) != elf.STT_OBJECT {
				continue
			}
			for _, p := range progs {
				if elf.ProgType(p.Type) == elf.PT_LOAD && valor >= p.Vaddr && valor-p.Vaddr < p.Filesz &&
					tam <= p.Filesz-(valor-p.Vaddr) && len(out) < maxFicherosPrecalentar {
					out = append(out, tramoFichero{int64(p.Off + valor - p.Vaddr), int64(p.Off + valor - p.Vaddr + tam)})
				}
			}
		}
	}
	return out
}

// cabeceraELF lee la cabecera y los segmentos de un ELF de 64 bits little
// endian; ok es false si f no lo es.
func cabeceraELF(f io.ReaderAt) (h elf.Header64, progs []elf.Prog64, ok bool) {
	if !leerEn(f, 0, &h) || string(h.Ident[:4]) != elf.ELFMAG ||
		h.Ident[elf.EI_CLASS] != byte(elf.ELFCLASS64) || h.Ident[elf.EI_DATA] != byte(elf.ELFDATA2LSB) {
		return h, nil, false
	}
	progs = make([]elf.Prog64, min(h.Phnum, 64))
	return h, progs, leerEn(f, int64(h.Phoff), progs)
}

func leerEn(f io.ReaderAt, pos int64, v any) bool {
	return pos >= 0 && binary.Read(io.NewSectionReader(f, pos, int64(binary.Size(v))), binary.LittleEndian, v) == nil
}

// cadenaEn es la cadena acabada en cero de la posición pos, o "" si pasa de lo
// que mide un nombre.
func cadenaEn(f io.ReaderAt, pos int64) string {
	b := make([]byte, 256)
	n, _ := f.ReadAt(b, max(pos, 0))
	c, _, ok := bytes.Cut(b[:n], []byte{0})
	if pos < 0 || !ok {
		return ""
	}
	return string(c)
}

// lectorCtx deja de leer cuando acaba su contexto.
type lectorCtx struct {
	ctx context.Context
	r   io.Reader
}

func (l lectorCtx) Read(b []byte) (int, error) {
	if err := l.ctx.Err(); err != nil {
		return 0, err
	}
	return l.r.Read(b)
}

// precalentarImagen es precalentarServicio con el servicio de la imagen y un
// tope que deja libre un tercio de la memoria del invitado: pasado de ahí se
// estaría echando de la caché lo leído antes.
func (a *Agent) precalentarImagen() {
	s, err := servicioDeclarado()
	if err != nil || s == nil {
		return
	}
	f, err := os.Open(meminfoPath)
	if err != nil {
		return
	}
	mi, ok := parseMeminfo(f)
	_ = f.Close()
	if !ok {
		return
	}
	t0 := time.Now()
	n, b := precalentarServicio(context.Background(), s.spec, a.Env, min(maxPrecalentarMiB, mi.AvailableMiB*2/3))
	log.Printf("image snapshot: read %d file(s) of the service (%d MiB) in %v", n, b>>20, time.Since(t0).Round(time.Millisecond))
}
