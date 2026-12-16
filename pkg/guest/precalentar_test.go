package guest

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/juan52878911/kindling/pkg/api"
)

func escribirEjecutable(t *testing.T, p, contenido string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(contenido), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// Lee los ejecutables que nombra el servicio y el intérprete de los scripts,
// cada fichero una vez aunque se llegue por un enlace.
func TestPrecalentarServicio(t *testing.T) {
	d := t.TempDir()
	interprete := escribirEjecutable(t, filepath.Join(d, "lib", "sh"), strings.Repeat("i", 1000))
	escribirEjecutable(t, filepath.Join(d, "bin", "entrada.sh"), "#!"+interprete+" -e\nexec \"$@\"\n")
	escribirEjecutable(t, filepath.Join(d, "bin", "programa"), strings.Repeat("p", 5000))
	if err := os.Symlink("programa", filepath.Join(d, "bin", "alias")); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + filepath.Join(d, "bin")}
	spec := api.ServiceSpec{Argv: []string{"entrada.sh", "programa", "alias", "--opcion", "no-existe"}}
	n, b := precalentarServicio(context.Background(), spec, env, 1)
	entrada, _ := os.Stat(filepath.Join(d, "bin", "entrada.sh"))
	if n != 3 || b != 6000+entrada.Size() {
		t.Fatalf("%d ficheros y %d bytes", n, b)
	}
	// Sin sitio para el programa, lo demás se lee igual.
	escribirEjecutable(t, filepath.Join(d, "bin", "programa"), strings.Repeat("p", 2<<20))
	if n, b := precalentarServicio(context.Background(), spec, env, 1); n != 2 || b > 2000 {
		t.Fatalf("con 1 MiB de tope: %d ficheros y %d bytes", n, b)
	}
	// Y con el contexto acabado, nada.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if n, b := precalentarServicio(ctx, spec, env, 10); n != 0 || b != 0 {
		t.Fatalf("cancelado: %d ficheros y %d bytes", n, b)
	}
}

// Un script que se nombra a sí mismo de intérprete no da vueltas, y una FIFO
// con permiso de ejecución no deja al agente colgado leyéndola.
func TestPrecalentarServicioRaros(t *testing.T) {
	d := t.TempDir()
	bucle := filepath.Join(d, "bucle")
	escribirEjecutable(t, bucle, "#!"+bucle+"\n")
	fifo := filepath.Join(d, "fifo")
	if err := syscall.Mkfifo(fifo, 0o755); err != nil {
		t.Fatal(err)
	}
	escribirEjecutable(t, filepath.Join(d, "a-la-fifo"), "#!"+fifo+"\n")
	escribirEjecutable(t, filepath.Join(d, "vacio"), "")
	escribirEjecutable(t, filepath.Join(d, "sin-nombre"), "#!\n")
	env := []string{"PATH=" + d}
	n, _ := precalentarServicio(context.Background(), api.ServiceSpec{
		Argv: []string{"bucle", "fifo", "a-la-fifo", "vacio", "sin-nombre", d}}, env, 10)
	if n != 3 {
		t.Fatalf("%d ficheros, quería los 3 regulares con contenido", n)
	}
}

// Un ELF dinámico trae su cargador y sus bibliotecas.
func TestDependenciasELF(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("no hay un ELF del sistema a mano")
	}
	for _, p := range []string{"/bin/ls", "/usr/bin/env"} {
		h, err := os.Open(p)
		if err != nil {
			continue
		}
		deps := dependencias(h)
		_ = h.Close()
		if len(deps) == 0 {
			continue // estático
		}
		if !strings.Contains(strings.Join(deps, " "), "libc") && !strings.Contains(strings.Join(deps, " "), "ld-") {
			t.Fatalf("%s: %v", p, deps)
		}
		return
	}
	t.Skip("todo es estático aquí")
}

// elfCon es un ELF de 64 bits con un PT_LOAD, un PT_INTERP y un PT_DYNAMIC que
// pide las bibliotecas libs veces.
func elfCon(libs int, retocar func(*elf.Header64, []elf.Prog64)) []byte {
	const cadenas, dinamica = 0x200, 0x300
	h := elf.Header64{Phoff: 64, Phnum: 3}
	copy(h.Ident[:], elf.ELFMAG+"\x02\x01\x01")
	fin := uint64(dinamica + 16*(libs+1))
	progs := []elf.Prog64{
		{Type: uint32(elf.PT_LOAD), Vaddr: 0x400000, Filesz: fin},
		{Type: uint32(elf.PT_INTERP), Off: cadenas + 9, Filesz: 7},
		{Type: uint32(elf.PT_DYNAMIC), Off: dinamica, Filesz: fin - dinamica},
	}
	if retocar != nil {
		retocar(&h, progs)
	}
	b := make([]byte, fin)
	poner := func(pos int, v any) { _, _ = binary.Encode(b[pos:], binary.LittleEndian, v) }
	poner(0, h)
	poner(64, progs)
	copy(b[cadenas:], "\x00libx.so\x00/ld.so")
	poner(dinamica, elf.Dyn64{Tag: int64(elf.DT_STRTAB), Val: 0x400000 + cadenas})
	for i := range libs {
		poner(dinamica+16*(i+1), elf.Dyn64{Tag: int64(elf.DT_NEEDED), Val: 1})
	}
	return b
}

func TestDependenciasELFHechoAMano(t *testing.T) {
	de := func(b []byte) []string { return dependencias(bytes.NewReader(b)) }
	if v := de(elfCon(1, nil)); !slices.Equal(v, []string{"/ld.so", "libx.so"}) {
		t.Fatalf("%q", v)
	}
	if n := len(de(elfCon(5000, nil))); n > maxFicherosPrecalentar {
		t.Fatalf("%d bibliotecas sin tope", n)
	}
	for nombre, f := range map[string]func(*elf.Header64, []elf.Prog64){
		"cabeceras fuera":     func(h *elf.Header64, _ []elf.Prog64) { h.Phoff = 1 << 63 },
		"muchas cabeceras":    func(h *elf.Header64, _ []elf.Prog64) { h.Phnum = 65535 },
		"dinámica fuera":      func(_ *elf.Header64, p []elf.Prog64) { p[2].Off = 1<<64 - 8 },
		"dinámica enorme":     func(_ *elf.Header64, p []elf.Prog64) { p[2].Filesz = 1<<64 - 1 },
		"intérprete fuera":    func(_ *elf.Header64, p []elf.Prog64) { p[1].Off = 1 << 63 },
		"cadenas sin memoria": func(_ *elf.Header64, p []elf.Prog64) { p[0].Off = 1<<63 - 1 },
	} {
		for _, d := range de(elfCon(2, f)) {
			if d != "" && d != "/ld.so" && d != "libx.so" {
				t.Errorf("%s: %q", nombre, d)
			}
		}
	}
}

// De un ELF se leen sus segmentos cargables, sin los objetos de datos enormes
// ni lo que el kernel no mapea; lo que no se entiende se lee entero.
func TestTramosELF(t *testing.T) {
	const mib = 1 << 20
	crear := func(retocar func(*elf.Header64, []elf.Prog64, *elf.Section64, *elf.Sym64)) (*bytes.Reader, int64) {
		h := elf.Header64{Phoff: 64, Phnum: 2, Shoff: 512, Shnum: 1, Shentsize: 64}
		copy(h.Ident[:], elf.ELFMAG+"\x02\x01\x01")
		progs := []elf.Prog64{
			{Type: uint32(elf.PT_LOAD), Vaddr: 0x400000, Filesz: 8192},
			{Type: uint32(elf.PT_LOAD), Off: 8192, Vaddr: 0x800000, Filesz: 3 * mib},
		}
		sec := elf.Section64{Type: uint32(elf.SHT_DYNSYM), Off: 1024, Size: elf.Sym64Size, Entsize: elf.Sym64Size}
		sim := elf.Sym64{Info: byte(elf.STT_OBJECT), Value: 0x800000 + 100, Size: 2 * mib}
		if retocar != nil {
			retocar(&h, progs, &sec, &sim)
		}
		b := make([]byte, 5*mib)
		for pos, v := range map[int]any{0: h, 64: progs, 512: sec, 1024: sim} {
			_, _ = binary.Encode(b[pos:], binary.LittleEndian, v)
		}
		return bytes.NewReader(b), int64(len(b))
	}
	fin := int64(8192 + 3*mib)
	sinObjeto := []tramoFichero{{0, 8192}, {8192, fin}}
	entero := []tramoFichero{{0, 5 * mib}}
	for _, c := range []struct {
		nombre  string
		retocar func(*elf.Header64, []elf.Prog64, *elf.Section64, *elf.Sym64)
		quiere  []tramoFichero
	}{
		{"con un objeto enorme", nil, []tramoFichero{{0, 8192}, {8192, 12288}, {8192 + 2*mib, fin}}},
		{"con un objeto pequeño", func(_ *elf.Header64, _ []elf.Prog64, _ *elf.Section64, y *elf.Sym64) { y.Size = 1000 }, sinObjeto},
		{"con una función enorme", func(_ *elf.Header64, _ []elf.Prog64, _ *elf.Section64, y *elf.Sym64) { y.Info = byte(elf.STT_FUNC) }, sinObjeto},
		{"objeto que se sale", func(_ *elf.Header64, _ []elf.Prog64, _ *elf.Section64, y *elf.Sym64) { y.Size = 1 << 63 }, sinObjeto},
		{"secciones fuera", func(h *elf.Header64, _ []elf.Prog64, _ *elf.Section64, _ *elf.Sym64) { h.Shoff = 1 << 63 }, sinObjeto},
		{"tabla que miente", func(_ *elf.Header64, _ []elf.Prog64, s *elf.Section64, _ *elf.Sym64) { s.Off, s.Size = 1<<62, 1<<64-1 }, sinObjeto},
		{"segmento fuera", func(_ *elf.Header64, p []elf.Prog64, _ *elf.Section64, _ *elf.Sym64) { p[1].Filesz = 1 << 62 }, entero},
		{"segmentos pisándose", func(_ *elf.Header64, p []elf.Prog64, _ *elf.Section64, _ *elf.Sym64) { p[1].Off = 4096 }, entero},
		{"no es un ELF", func(h *elf.Header64, _ []elf.Prog64, _ *elf.Section64, _ *elf.Sym64) { h.Ident[0] = 0 }, entero},
	} {
		if v := tramosELF(crear(c.retocar)); !slices.Equal(v, c.quiere) {
			t.Errorf("%s: %v, quería %v", c.nombre, v, c.quiere)
		}
	}
}
