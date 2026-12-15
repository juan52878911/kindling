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

// fichero lee f, y después lo que f necesita para ejecutarse: el intérprete de
// un script, o el cargador y las bibliotecas de un ELF.
func (p *precalentador) fichero(ctx context.Context, f string) {
	real, err := filepath.EvalSymlinks(f)
	if err != nil || p.vistos[real] || len(p.vistos) >= maxFicherosPrecalentar || ctx.Err() != nil {
		return
	}
	st, err := os.Stat(real)
	// Los de tamaño 0 incluyen los de /proc, que pueden no acabar de leerse.
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 || st.Size() > p.quedan {
		return
	}
	p.vistos[real] = true
	h, err := os.Open(real)
	if err != nil {
		return
	}
	defer h.Close()
	necesita := dependencias(h)
	n, _ := io.Copy(io.Discard, lectorCtx{ctx, io.NewSectionReader(h, 0, st.Size())})
	p.leido += n
	p.quedan -= n
	for _, d := range necesita {
		if d == "" {
			continue
		}
		if strings.Contains(d, "/") {
			p.fichero(ctx, d)
			continue
		}
		for _, dir := range dirsBiblioteca {
			if c := filepath.Join(dir, d); existeRegular(c) {
				p.fichero(ctx, c)
				break
			}
		}
	}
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
	var h elf.Header64
	if !leerEn(f, 0, &h) || string(h.Ident[:4]) != elf.ELFMAG {
		linea, _ := bufio.NewReader(io.NewSectionReader(f, 0, 256)).ReadString('\n')
		if c := strings.Fields(strings.TrimPrefix(linea, "#!")); strings.HasPrefix(linea, "#!") {
			return c[:min(1, len(c))]
		}
		return nil
	}
	if h.Ident[elf.EI_CLASS] != byte(elf.ELFCLASS64) || h.Ident[elf.EI_DATA] != byte(elf.ELFDATA2LSB) {
		return nil
	}
	progs := make([]elf.Prog64, min(h.Phnum, 64))
	if !leerEn(f, int64(h.Phoff), progs) {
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
