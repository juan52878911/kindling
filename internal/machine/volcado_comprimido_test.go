package machine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/juan52878911/kindling/internal/esquema"
	"github.com/juan52878911/kindling/pkg/api"
)

// volcadoDePrueba deja en dir un snap.file y un mem.file disperso de 8 MiB
// con lo que tiene un volcado de verdad: huecos, texto que comprime, un
// bloque aleatorio que no comprime (va crudo) y un tramo de ceros escrito.
// Devuelve el contenido de mem.file.
func volcadoDePrueba(t *testing.T, dir string) []byte {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "snap.file"), []byte("estado de la vm"), 0o640); err != nil {
		t.Fatal(err)
	}
	const tam = 8 << 20
	mem := make([]byte, tam)
	texto := []byte(strings.Repeat("páginas de un proceso node con su heap y sus cadenas ", 40))
	for off := 1 << 20; off < 3<<20+12345; off += len(texto) {
		copy(mem[off:min(off+len(texto), 3<<20+12345)], texto)
	}
	r := rand.New(rand.NewPCG(1, 2))
	for i := 5 << 20; i < 6<<20; i++ {
		mem[i] = byte(r.Uint32())
	}
	f, err := os.Create(filepath.Join(dir, "mem.file"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(tam); err != nil {
		t.Fatal(err)
	}
	// Los datos, y además un MiB de ceros escritos (no hueco) en 7 MiB.
	for _, tramo := range [][2]int{{1 << 20, 3<<20 + 12345}, {5 << 20, 6 << 20}, {7 << 20, 8 << 20}} {
		if _, err := f.WriteAt(mem[tramo[0]:tramo[1]], int64(tramo[0])); err != nil {
			t.Fatal(err)
		}
	}
	return mem
}

// sellarPrueba sella dir como un freeze: con la marca en curso puesta antes.
func sellarPrueba(dir string, sinAgente bool) error {
	if err := volcadoEnCurso(dir); err != nil {
		return err
	}
	return sellarVolcado(dir, "", "", "", sinAgente)
}

// comprimirEnDir comprime el mem.file de dir a mem.lz4, sella como lo haría el
// barrido y borra mem.file.
func comprimirEnDir(t *testing.T, dir string) sello {
	t.Helper()
	if err := sellarPrueba(dir, false); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(filepath.Join(dir, "mem.file"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	fi, _ := src.Stat()
	out, err := os.Create(filepath.Join(dir, memComprimida))
	if err != nil {
		t.Fatal(err)
	}
	c, err := comprimirVolcado(context.Background(), src, out, fi.Size())
	if err != nil {
		t.Fatal(err)
	}
	out.Close()
	sl := leerSello(dir)
	sl.Schema, sl.Comprimido = versionSelloComprimido, &c
	if err := escribirSello(dir, sl); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(dir, "mem.file"), 0); err != nil {
		t.Fatal(err)
	}
	return sl
}

func restos(t *testing.T, dir string) []string {
	t.Helper()
	var r []string
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			r = append(r, e.Name())
		}
	}
	return r
}

func TestVolcadoComprimidoIdaYVuelta(t *testing.T) {
	dir := t.TempDir()
	mem := volcadoDePrueba(t, dir)
	original := allocatedBytes(filepath.Join(dir, "mem.file"))
	sl := comprimirEnDir(t, dir)
	if sl.Comprimido.Bytes >= int64(len(mem))/2 {
		t.Errorf("el comprimido ocupa %d bytes de %d", sl.Comprimido.Bytes, len(mem))
	}
	// 2 MiB + 12345 de texto en 3 bloques y el aleatorio; los ceros, no.
	if sl.Comprimido.Bloques != 4 {
		t.Errorf("%d bloques, se esperaban 4 (los ceros y los huecos no se guardan)", sl.Comprimido.Bloques)
	}
	if err := volcadoValido(dir, nil); err != nil {
		t.Fatalf("un volcado comprimido sellado no valía: %v", err)
	}
	if err := descomprimirVolcado(context.Background(), dir, sl.Comprimido, sl.MemBytes); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "mem.file"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, mem) {
		t.Fatal("el mem.file reconstruido no es el original")
	}
	snap, _ := os.Stat(filepath.Join(dir, "snap.file"))
	fi, _ := os.Stat(filepath.Join(dir, "mem.file"))
	if fi.Mode().Perm() != snap.Mode().Perm() {
		t.Errorf("permisos %v, los de snap.file son %v", fi.Mode().Perm(), snap.Mode().Perm())
	}
	if a, o := allocatedBytes(filepath.Join(dir, "mem.file")), original; a > o {
		t.Errorf("el reconstruido ocupa %d bytes y el original %d: los huecos y los ceros debían quedar dispersos", a, o)
	}
	if r := restos(t, dir); len(r) > 0 {
		t.Errorf("quedaron temporales: %v", r)
	}
}

// descomprimirVolcado es la descompresión entera, sin nada en paralelo.
func descomprimirVolcado(ctx context.Context, dir string, c *comprimido, memBytes int64) error {
	d, err := empezarDescompresion(ctx, dir, c, memBytes)
	if err != nil {
		return err
	}
	return d.esperar()
}

// La identidad que se apunta para el siguiente freeze es la del fichero ya
// entero: con la de cuando se creó, volcadoPrevio lo daría por cambiado.
func TestDescompresionDaElFicheroAcabado(t *testing.T) {
	dir := t.TempDir()
	volcadoDePrueba(t, dir)
	sl := comprimirEnDir(t, dir)
	d, err := empezarDescompresion(context.Background(), dir, sl.Comprimido, sl.MemBytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.esperar(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(filepath.Join(dir, "mem.file"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(fi, d.fi) || !fi.ModTime().Equal(d.fi.ModTime()) || fi.Size() != d.fi.Size() {
		t.Fatalf("apuntado %v %d, en disco %v %d", d.fi.ModTime(), d.fi.Size(), fi.ModTime(), fi.Size())
	}
	d.cortar() // ya acabada: no la toca
	if fi, err := os.Lstat(filepath.Join(dir, "mem.file")); err != nil || fi.Size() != sl.MemBytes {
		t.Fatalf("cortar una acabada la estropeó: %v", err)
	}
}

// Un thaw que falla a medias la corta: al volver de cortar nadie escribe ya,
// el mem.file está vacío y mem.lz4 sigue valiendo para el siguiente.
func TestDescompresionCortada(t *testing.T) {
	dir := t.TempDir()
	volcadoDePrueba(t, dir)
	sl := comprimirEnDir(t, dir)
	ctx, cancelar := context.WithCancel(context.Background())
	cancelar()
	d, err := empezarDescompresion(ctx, dir, sl.Comprimido, sl.MemBytes)
	if err != nil {
		t.Fatal(err)
	}
	d.cortar()
	if err := d.esperar(); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, se esperaba context.Canceled", err)
	}
	if fi, err := os.Lstat(filepath.Join(dir, "mem.file")); err != nil || fi.Size() != 0 {
		t.Fatalf("mem.file a medias: %v %v", fi, err)
	}
	if err := descomprimirVolcado(context.Background(), dir, sl.Comprimido, sl.MemBytes); err != nil {
		t.Fatalf("después de cortarla: %v", err)
	}
}

// Un mem.lz4 dañado en cualquier byte no despierta: cada cambio sale como
// errVolcadoIncompleto y no deja ni mem.file ni temporales.
func TestDescomprimirRechazaCualquierDaño(t *testing.T) {
	dir := t.TempDir()
	volcadoDePrueba(t, dir)
	sl := comprimirEnDir(t, dir)
	ruta := filepath.Join(dir, memComprimida)
	bueno, err := os.ReadFile(ruta)
	if err != nil {
		t.Fatal(err)
	}
	probar := func(nombre string, datos []byte, c comprimido, memBytes int64) {
		t.Helper()
		if err := os.WriteFile(ruta, datos, 0o600); err != nil {
			t.Fatal(err)
		}
		err := descomprimirVolcado(context.Background(), dir, &c, memBytes)
		if !errors.Is(err, errVolcadoIncompleto) {
			t.Errorf("%s: err = %v, se esperaba errVolcadoIncompleto", nombre, err)
		}
		if fi, err := os.Stat(filepath.Join(dir, "mem.file")); err != nil || fi.Size() != 0 {
			t.Fatalf("%s: tocó el mem.file vacío (%v)", nombre, err)
		}
		if r := restos(t, dir); len(r) > 0 {
			t.Fatalf("%s: quedaron temporales: %v", nombre, r)
		}
	}
	c := *sl.Comprimido
	r := rand.New(rand.NewPCG(3, 4))
	for range 400 {
		d := bytes.Clone(bueno)
		i := r.IntN(len(d))
		d[i] ^= 1 << r.IntN(8)
		probar("bit cambiado", d, c, sl.MemBytes)
	}
	probar("truncado", bueno[:len(bueno)-1], c, sl.MemBytes)
	cc := c
	cc.Bytes = int64(len(bueno) - 100)
	probar("truncado con el sello de acuerdo", bueno[:len(bueno)-100], cc, sl.MemBytes)
	probar("basura al final", append(bytes.Clone(bueno), 0, 0, 0), c, sl.MemBytes)
	cc = c
	cc.Bytes += 3
	probar("basura al final con el sello de acuerdo", append(bytes.Clone(bueno), 0, 0, 0), cc, sl.MemBytes)
	cc = c
	cc.Bloques--
	probar("un bloque menos en el sello", bueno, cc, sl.MemBytes)
	cc = c
	cc.Bloques = 1 << 30
	probar("bloques imposibles", bueno, cc, sl.MemBytes)
	cc = c
	cc.Formato = "zstd"
	probar("formato desconocido", bueno, cc, sl.MemBytes)
	probar("otro tamaño de memoria", bueno, c, sl.MemBytes+4096)
	probar("vacío", nil, comprimido{Formato: formatoComprimido}, sl.MemBytes)
}

func TestVolcadoValidoComprimido(t *testing.T) {
	dir := t.TempDir()
	volcadoDePrueba(t, dir)
	sl := comprimirEnDir(t, dir)
	ruta := filepath.Join(dir, memComprimida)

	if err := os.Truncate(ruta, sl.Comprimido.Bytes-1); err != nil {
		t.Fatal(err)
	}
	if err := volcadoValido(dir, nil); !errors.Is(err, errVolcadoIncompleto) {
		t.Errorf("con mem.lz4 truncado: %v", err)
	}
	if err := os.Remove(ruta); err != nil {
		t.Fatal(err)
	}
	if err := volcadoValido(dir, nil); !errors.Is(err, errVolcadoIncompleto) {
		t.Errorf("sin mem.lz4: %v", err)
	}

	// Un sello de esquema 1 con el campo no vale: lo habría escrito alguien
	// que no sabe que un kling anterior buscaría mem.file.
	viejo := sl
	viejo.Schema = versionSello
	if err := escribirSello(dir, viejo); err != nil {
		t.Fatal(err)
	}
	if err := volcadoValido(dir, nil); !errors.Is(err, errVolcadoIncompleto) {
		t.Errorf("esquema 1 con compressed: %v", err)
	}

	// Uno más nuevo no se toca.
	b, _ := json.Marshal(map[string]any{"schema": versionSelloComprimido + 1, "snap_sha256": sl.SnapSHA256})
	if err := os.WriteFile(filepath.Join(dir, marcaOK), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := volcadoValido(dir, nil); !esquema.EsMasNuevo(err) {
		t.Errorf("esquema %d: %v", versionSelloComprimido+1, err)
	}

	// Y un kling que solo sabe del esquema 1 rechaza el comprimido como más
	// nuevo, en vez de buscar su mem.file.
	b, _ = json.Marshal(sl)
	if _, err := esquema.Comprobar("volcado.ok", b, versionSello); !esquema.EsMasNuevo(err) {
		t.Errorf("un kling anterior no lo vería como más nuevo: %v", err)
	}
}

// Sellar un volcado nuevo retira el mem.lz4 que quedó de un corte entre su
// rename y su sello: ya no es de este volcado.
func TestSellarRetiraComprimidoViejo(t *testing.T) {
	dir := t.TempDir()
	volcadoDePrueba(t, dir)
	if err := os.WriteFile(filepath.Join(dir, memComprimida), []byte("viejo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sellarPrueba(dir, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, memComprimida)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("mem.lz4 seguía tras sellar: %v", err)
	}
	// Y con el sello de esquema 1 y un mem.lz4 al lado, vale mem.file.
	if err := os.WriteFile(filepath.Join(dir, memComprimida), []byte("viejo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := volcadoValido(dir, nil); err != nil {
		t.Errorf("un mem.lz4 sin sello que lo nombre invalidó el volcado: %v", err)
	}
}

// warmComprimible deja en m una warm sellada con un volcado de prueba.
func warmComprimible(t *testing.T, m *Manager) (string, []byte) {
	t.Helper()
	id := newID()
	dir := m.dir(id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "overlay.ext4"), []byte("disco"), 0o600); err != nil {
		t.Fatal(err)
	}
	mem := volcadoDePrueba(t, dir)
	// El sello, después del overlay: diskSinTocarDesdeVolcado compara mtimes.
	viejo := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(filepath.Join(dir, "overlay.ext4"), viejo, viejo)
	if err := sellarPrueba(dir, false); err != nil {
		t.Fatal(err)
	}
	congelada := time.Now().Add(-time.Hour)
	m.mu.Lock()
	m.byID[id] = &api.Machine{ID: id, Name: "dormida-" + id[:4], State: api.StateWarm, FrozenAt: &congelada}
	m.mu.Unlock()
	return id, mem
}

func TestBarridoComprimeYDescongelaIgual(t *testing.T) {
	m := newTestManager(t)
	id, mem := warmComprimible(t, m)
	dir := m.dir(id)
	selloAntes, _ := os.Stat(filepath.Join(dir, marcaOK))

	ok, err := m.comprimirVolcadoDe(context.Background(), id)
	if err != nil || !ok {
		t.Fatalf("comprimirVolcadoDe = %v, %v", ok, err)
	}
	// Vacío y no borrado: un kling anterior busca mem.file antes de leer el
	// esquema del sello.
	if fi, err := os.Stat(filepath.Join(dir, "mem.file")); err != nil || fi.Size() != 0 {
		t.Errorf("mem.file debía quedar vacío: %v", err)
	}
	sl := leerSello(dir)
	if sl.Schema != versionSelloComprimido || sl.Comprimido == nil {
		t.Fatalf("sello %+v", sl)
	}
	if fi, _ := os.Stat(filepath.Join(dir, marcaOK)); !fi.ModTime().Equal(selloAntes.ModTime()) {
		t.Errorf("la mtime del sello cambió (%v -> %v): diskSinTocarDesdeVolcado perdería la referencia", selloAntes.ModTime(), fi.ModTime())
	}
	if err := volcadoValido(dir, nil); err != nil {
		t.Fatal(err)
	}
	if err := diskSinTocarDesdeVolcado(dir); err != nil {
		t.Errorf("tras comprimir: %v", err)
	}
	// Una segunda pasada no hace nada.
	if ok, err := m.comprimirVolcadoDe(context.Background(), id); ok || err != nil {
		t.Errorf("segunda pasada: %v, %v", ok, err)
	}
	if err := descomprimirVolcado(context.Background(), dir, sl.Comprimido, sl.MemBytes); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "mem.file")); !bytes.Equal(got, mem) {
		t.Fatal("la memoria descomprimida no es la del freeze")
	}
	// Con mem.file reconstruido y el sello comprimido (un thaw que abortó),
	// el barrido vacía el mem.file que sobra.
	if ok, err := m.comprimirVolcadoDe(context.Background(), id); ok || err != nil {
		t.Errorf("con mem.file sobrante: %v, %v", ok, err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "mem.file")); err != nil || fi.Size() != 0 {
		t.Errorf("el mem.file sobrante seguía lleno: %v", err)
	}
	if r := restos(t, dir); len(r) > 0 {
		t.Errorf("quedaron temporales: %v", r)
	}
	m.borrarVolcado(id)
	if _, err := os.Stat(filepath.Join(dir, memComprimida)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("borrarVolcado dejó mem.lz4: %v", err)
	}
}

func TestBarridoNoComprimeLoQueNoToca(t *testing.T) {
	casos := map[string]func(t *testing.T, m *Manager, id string){
		"diferencial": func(t *testing.T, m *Manager, id string) {
			sl := leerSello(m.dir(id))
			sl.DiffBase = "/var/lib/kindling/snapshots/x/mem.file"
			if err := escribirSello(m.dir(id), sl); err != nil {
				t.Fatal(err)
			}
		},
		"enlace al almacén": func(t *testing.T, m *Manager, id string) {
			mem := filepath.Join(m.dir(id), "mem.file")
			otro := filepath.Join(t.TempDir(), "almacen")
			if err := os.Rename(mem, otro); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(otro, mem); err != nil {
				t.Fatal(err)
			}
		},
		"dos nombres": func(t *testing.T, m *Manager, id string) {
			if err := os.Link(filepath.Join(m.dir(id), "mem.file"), filepath.Join(m.dir(id), "otro")); err != nil {
				t.Fatal(err)
			}
		},
		"sin sello": func(t *testing.T, m *Manager, id string) {
			if err := os.Remove(filepath.Join(m.dir(id), marcaOK)); err != nil {
				t.Fatal(err)
			}
		},
		"disco tocado tras el volcado": func(t *testing.T, m *Manager, id string) {
			futuro := time.Now().Add(time.Hour)
			_ = os.Chtimes(filepath.Join(m.dir(id), "overlay.ext4"), futuro, futuro)
		},
		"running": func(t *testing.T, m *Manager, id string) {
			m.mu.Lock()
			m.byID[id].State = api.StateRunning
			m.mu.Unlock()
		},
		"cerrojo tomado": func(t *testing.T, m *Manager, id string) {
			t.Cleanup(m.lock(id))
		},
	}
	for nombre, preparar := range casos {
		t.Run(nombre, func(t *testing.T) {
			m := newTestManager(t)
			id, _ := warmComprimible(t, m)
			preparar(t, m, id)
			if ok, err := m.comprimirVolcadoDe(context.Background(), id); ok || err != nil {
				t.Errorf("comprimirVolcadoDe = %v, %v", ok, err)
			}
			if _, err := os.Stat(filepath.Join(m.dir(id), memComprimida)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("dejó mem.lz4: %v", err)
			}
			if r := restos(t, m.dir(id)); len(r) > 0 {
				t.Errorf("quedaron temporales: %v", r)
			}
		})
	}
}

// Si la máquina se descongela y se vuelve a congelar mientras se comprime
// (sin el cerrojo), el resultado se tira: el sello ya no es el mismo.
func TestBarridoDescartaSiCambioMientrasComprimia(t *testing.T) {
	m := newTestManager(t)
	id, _ := warmComprimible(t, m)
	dir := m.dir(id)
	m.pruebasTrasComprimir = func() {
		if err := sellarPrueba(dir, true); err != nil {
			t.Error(err)
		}
	}
	if ok, err := m.comprimirVolcadoDe(context.Background(), id); ok || err != nil {
		t.Errorf("comprimirVolcadoDe = %v, %v", ok, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "mem.file")); err != nil {
		t.Errorf("mem.file: %v", err)
	}
	if leerSello(dir).Comprimido != nil {
		t.Error("el sello nuevo acabó comprimido")
	}
	if r := restos(t, dir); len(r) > 0 {
		t.Errorf("quedaron temporales: %v", r)
	}
}

// Cerrar el daemon a media compresión la corta y no deja nada.
func TestBarridoCortadoNoDejaNada(t *testing.T) {
	m := newTestManager(t)
	id, _ := warmComprimible(t, m)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if ok, err := m.comprimirVolcadoDe(ctx, id); ok || !errors.Is(err, context.Canceled) {
		t.Errorf("comprimirVolcadoDe = %v, %v", ok, err)
	}
	if _, err := os.Stat(filepath.Join(m.dir(id), memComprimida)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dejó mem.lz4: %v", err)
	}
	if r := restos(t, m.dir(id)); len(r) > 0 {
		t.Errorf("quedaron temporales: %v", r)
	}
}

func TestComprimirTrasSoloLinux(t *testing.T) {
	t.Setenv("KLING_COMPRESS_FROZEN_AFTER", "1h")
	if d := comprimirTras(); (d > 0) != (runtime.GOOS == "linux") {
		t.Errorf("comprimirTras = %v en %s", d, runtime.GOOS)
	}
	t.Setenv("KLING_COMPRESS_FROZEN_AFTER", "")
	if d := comprimirTras(); d != 0 {
		t.Errorf("sin la variable: %v", d)
	}
	t.Setenv("KLING_COMPRESS_FROZEN_AFTER", "basura")
	if d := comprimirTras(); d != 0 {
		t.Errorf("con basura: %v", d)
	}
}
