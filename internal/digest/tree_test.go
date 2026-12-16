package digest

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// hoja es la de Tree.
const hoja = 64 << 10

// referencia hace el digest en árbol a mano, leyendo el fichero entero: lo
// que Tree tiene que dar salte huecos o no.
func referencia(t *testing.T, path, prefijo string, hoja int) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	top := sha256.New()
	top.Write([]byte("kindling " + prefijo + "\n"))
	var sz [8]byte
	binary.BigEndian.PutUint64(sz[:], uint64(len(b)))
	top.Write(sz[:])
	for off := 0; off < len(b); off += hoja {
		s := sha256.Sum256(b[off:min(off+hoja, len(b))])
		top.Write(s[:])
	}
	return prefijo + hex.EncodeToString(top.Sum(nil))
}

// disperso crea un fichero de size bytes, todo hueco salvo los datos en sus
// posiciones.
func disperso(t *testing.T, size int64, datos map[int64]string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	for off, s := range datos {
		if _, err := f.WriteAt([]byte(s), off); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func TestTreeIgualQueLaReferencia(t *testing.T) {
	casos := map[string]struct {
		size  int64
		datos map[int64]string
	}{
		"vacío":             {0, nil},
		"todo hueco":        {64 << 20, nil},
		"datos sueltos":     {64 << 20, map[int64]string{0: "ext4", 10<<20 + 7: "x", 63<<20 + 5: "fin"}},
		"cruza dos trozos":  {16 << 20, map[int64]string{hoja - 2: "abcd"}},
		"último a medias":   {10<<20 + 123, map[int64]string{10<<20 + 100: "cola"}},
		"cruza dos de 4M":   {16 << 20, map[int64]string{4<<20 - 2: "abcd"}},
		"menos de un trozo": {1000, map[int64]string{3: "hola"}},
	}
	for nombre, c := range casos {
		p := disperso(t, c.size, c.datos)
		got, err := Tree(p)
		if err != nil {
			t.Fatal(err)
		}
		if want := referencia(t, p, "sha256-tree-64k:", 64<<10); got != want {
			t.Errorf("%s: Tree = %s, reference %s", nombre, got, want)
		}
		if got, err = Tree4M(p); err != nil {
			t.Fatal(err)
		}
		if want := referencia(t, p, "sha256-tree-4m:", 4<<20); got != want {
			t.Errorf("%s: Tree4M = %s, reference %s", nombre, got, want)
		}
	}
}

// Lo que cuenta es el contenido: ceros escritos de verdad dan lo mismo que un
// hueco, y un byte distinto en lo que era hueco cambia el digest.
func TestTreeContenido(t *testing.T) {
	hueco := disperso(t, 32<<20, map[int64]string{0: "a"})
	ceros := disperso(t, 32<<20, map[int64]string{0: "a", 8 << 20: strings.Repeat("\x00", hoja)})
	otro := disperso(t, 32<<20, map[int64]string{0: "a", 20 << 20: "!"})
	h1, _ := Tree(hueco)
	h2, _ := Tree(ceros)
	h3, _ := Tree(otro)
	if h1 != h2 {
		t.Errorf("explicit zeros and a hole must hash the same: %s vs %s", h1, h2)
	}
	if h1 == h3 {
		t.Error("a byte written into a hole didn't change the digest")
	}
}

func TestMatches(t *testing.T) {
	p := disperso(t, 5<<20, map[int64]string{1: "z"})
	plano, _ := File(p)
	arbol, _ := Tree(p)
	viejo, _ := Tree4M(p)
	for _, want := range []string{plano, arbol, viejo} {
		if _, ok, err := Matches(p, want); err != nil || !ok {
			t.Errorf("Matches(%s) = %v, %v", want, ok, err)
		}
	}
	if _, ok, _ := Matches(p, TreePrefix+strings.Repeat("0", 64)); ok {
		t.Error("a wrong tree digest matched")
	}
	if _, _, err := Matches(p, "blake9:abc"); err == nil {
		t.Error("an unknown algorithm has to be an error, not a mismatch")
	}
}

// TreeFile con un gancho tiene que dar lo mismo que Tree: el gancho ve cada
// trozo con datos entero (para perforar sus páginas a cero en el mismo pase,
// C9-02), pero el hash sale del mismo contenido. Y no ve más de lo que hay.
func TestTreeFileConGanchoIgualQueTree(t *testing.T) {
	casos := map[string]struct {
		size  int64
		datos map[int64]string
	}{
		"vacío":            {0, nil},
		"todo hueco":       {32 << 20, nil},
		"datos sueltos":    {32 << 20, map[int64]string{0: "ext4", 10<<20 + 7: "x", 31<<20 + 5: "fin"}},
		"cruza dos trozos": {16 << 20, map[int64]string{hoja - 2: "abcd"}},
		"último a medias":  {10<<20 + 123, map[int64]string{10<<20 + 100: "cola"}},
		"ceros escritos":   {16 << 20, map[int64]string{4 << 20: strings.Repeat("\x00", hoja), 9 << 20: "y"}},
	}
	for nombre, c := range casos {
		p := disperso(t, c.size, c.datos)
		want, err := Tree(p)
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		var vistos atomic.Int64
		l, err := TreeFile(f, func(off int64, b []byte) error {
			if off%hoja != 0 || (len(b)%hoja != 0 && off+int64(len(b)) != c.size) {
				t.Errorf("%s: trozo en %d de %d bytes", nombre, off, len(b))
			}
			vistos.Add(int64(len(b)))
			return nil
		}, nil, nil)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if got := l.Digest(); got != want {
			t.Errorf("%s: TreeFile = %s, Tree %s", nombre, got, want)
		}
		if want != referencia(t, p, TreePrefix, hoja) {
			t.Errorf("%s: Tree no coincide con la referencia", nombre)
		}
		if vistos.Load() > c.size {
			t.Errorf("%s: el gancho vio %d bytes de %d", nombre, vistos.Load(), c.size)
		}
	}
}

// Un error del gancho corta el digest: no se devuelve el hash de un pase a
// medias.
func TestTreeFileErrorDelGancho(t *testing.T) {
	p := disperso(t, 12<<20, map[int64]string{0: "a", 5 << 20: "b", 9 << 20: "c"})
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	roto := errors.New("roto")
	if _, err := TreeFile(f, func(off int64, b []byte) error {
		if off == 5<<20 {
			return roto
		}
		return nil
	}, nil, nil); !errors.Is(err, roto) {
		t.Errorf("err = %v, quería el del gancho", err)
	}
}

// Con las hojas de otro fichero solo se lee lo que cambia, y el digest es el de
// siempre. Si lo que se dice que no cambia sí cambió, el digest no casa con el
// fichero: la siguiente comprobación lo rechaza.
func TestTreeFileConHojasPrevias(t *testing.T) {
	const tam = 8<<20 + 10
	base := map[int64]string{0: "ext4", 3 << 20: "aa", 5<<20 + 7: "x", 8<<20 + 1: "cola"}
	leer := func(p string, previas *Leaves, cambios []Range) (*Leaves, int64) {
		t.Helper()
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		var vistos atomic.Int64
		l, err := TreeFile(f, func(_ int64, b []byte) error { vistos.Add(int64(len(b))); return nil }, previas, cambios)
		if err != nil {
			t.Fatal(err)
		}
		return l, vistos.Load()
	}
	previas, _ := leer(disperso(t, tam, base), nil, nil)

	// Cambia una hoja, se vacía otra y se escribe en lo que era hueco.
	nuevo := disperso(t, tam, map[int64]string{0: "ext4", 3 << 20: "ab", 6 << 20: "y", 8<<20 + 1: "cola"})
	want, _ := Tree(nuevo)
	cambios := []Range{{3 << 20, 3<<20 + 1}, {5<<20 + 7, 5<<20 + 8}, {6<<20 - 1, 6<<20 + 1}, {9 << 20, 1 << 62}}
	l, vistos := leer(nuevo, previas, cambios)
	if l.Digest() != want {
		t.Errorf("digest con hojas previas = %s, quería %s", l.Digest(), want)
	}
	if entero, todo := leer(nuevo, nil, nil); entero.Digest() != want || vistos >= todo {
		t.Errorf("leyó %d bytes; sin hojas previas, %d", vistos, todo)
	}
	// Las de un fichero de otro tamaño no sirven.
	if l, _ := leer(disperso(t, 4<<20, nil), previas, nil); l.Digest() != referencia(t, disperso(t, 4<<20, nil), TreePrefix, hoja) {
		t.Error("usó las hojas de un fichero de otro tamaño")
	}
	callado, _ := leer(nuevo, previas, cambios[1:])
	if _, ok, err := Matches(nuevo, callado.Digest()); err != nil || ok {
		t.Errorf("un cambio sin declarar dio un digest que casa (ok=%v, err=%v)", ok, err)
	}
}

func BenchmarkTree512MiBDisperso(b *testing.B) {
	p := filepath.Join(b.TempDir(), "f")
	f, _ := os.Create(p)
	f.Truncate(512 << 20)
	buf := make([]byte, 40<<20)
	for i := range buf {
		buf[i] = byte(i)
	}
	f.WriteAt(buf, 0)
	f.Close()
	b.SetBytes(512 << 20)
	for i := 0; i < b.N; i++ {
		Tree(p)
	}
}
