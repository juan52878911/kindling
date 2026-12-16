package lz4

import (
	"bytes"
	"math/rand/v2"
	"os"
	"testing"
)

func idaYVuelta(t *testing.T, src []byte) []byte {
	t.Helper()
	var tb Tabla
	c := Compress(make([]byte, 0, CompressBound(len(src))), src, &tb)
	if len(c) > CompressBound(len(src)) {
		t.Fatalf("%d bytes comprimidos pasan de CompressBound(%d)", len(c), len(src))
	}
	out := make([]byte, len(src))
	if err := Decompress(out, c); err != nil {
		t.Fatalf("Decompress de %d bytes: %v", len(src), err)
	}
	if !bytes.Equal(out, src) {
		t.Fatalf("la vuelta de %d bytes no coincide", len(src))
	}
	return c
}

func TestIdaYVuelta(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	azar := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(r.IntN(256))
		}
		return b
	}
	// Datos con estructura: frases repetidas con algo de ruido, como una página
	// de memoria con structs y punteros.
	estructura := func(n int) []byte {
		b := make([]byte, 0, n)
		frases := [][]byte{[]byte("kindling"), []byte{0, 0, 0, 0, 0, 0, 0, 0}, []byte("\xff\xff\x7f\x00"), azar(24)}
		for len(b) < n {
			b = append(b, frases[r.IntN(len(frases))]...)
			if r.IntN(8) == 0 {
				b = append(b, byte(r.IntN(256)))
			}
		}
		return b[:n]
	}
	for n := 0; n <= 40; n++ {
		idaYVuelta(t, azar(n))
		idaYVuelta(t, make([]byte, n))
		idaYVuelta(t, estructura(n))
	}
	for _, n := range []int{4095, 4096, 65535, 65536, 65537, 200_000, 1 << 20} {
		idaYVuelta(t, azar(n))
		if c := idaYVuelta(t, make([]byte, n)); len(c) > n/200+32 {
			t.Errorf("%d ceros comprimen a %d bytes", n, len(c))
		}
		if c := idaYVuelta(t, estructura(n)); len(c) >= n {
			t.Errorf("datos repetitivos de %d bytes no comprimen: %d", n, len(c))
		}
	}
	// Un match que llega justo hasta los últimos literales, y otro con
	// desplazamiento máximo.
	b := append(azar(70_000), azar(0)...)
	copy(b[65535+100:], b[100:600])
	idaYVuelta(t, b)
}

// Un volcado de verdad, si se le pasa uno (KLING_LZ4_MUESTRA).
func TestMuestraReal(t *testing.T) {
	p := os.Getenv("KLING_LZ4_MUESTRA")
	if p == "" {
		t.Skip("sin KLING_LZ4_MUESTRA")
	}
	src, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for i := 0; i < len(src); i += 1 << 20 {
		total += len(idaYVuelta(t, src[i:min(i+1<<20, len(src))]))
	}
	t.Logf("%d → %d bytes (%.2f×)", len(src), total, float64(len(src))/float64(total))
}

func TestDecompressRechazaBasura(t *testing.T) {
	var tb Tabla
	src := bytes.Repeat([]byte("hola, volcado "), 500)
	bueno := Compress(nil, src, &tb)
	casos := map[string]struct {
		c   []byte
		len int
	}{
		"vacío":                 {nil, 10},
		"destino corto":         {bueno, len(src) - 1},
		"destino largo":         {bueno, len(src) + 1},
		"truncado":              {bueno[:len(bueno)-1], len(src)},
		"truncado a la mitad":   {bueno[:len(bueno)/2], len(src)},
		"desplazamiento cero":   {[]byte{0x10, 'a', 0, 0, 0x50, 'b', 'c', 'd', 'e', 'f'}, 20},
		"desplazamiento lejano": {[]byte{0x10, 'a', 9, 0, 0x50, 'b', 'c', 'd', 'e', 'f'}, 20},
		"largo sin fin":         {[]byte{0xf0, 255, 255, 255}, 2000},
		"literales de más":      {[]byte{0x50, 'a', 'b', 'c', 'd', 'e'}, 4},
	}
	for nombre, c := range casos {
		if err := Decompress(make([]byte, c.len), c.c); err != ErrCorrupto {
			t.Errorf("%s: err = %v, quiero ErrCorrupto", nombre, err)
		}
	}
	// Bytes al azar o un bloque bueno con bytes cambiados: error o éxito, pero
	// nunca un pánico.
	r := rand.New(rand.NewPCG(3, 4))
	for i := 0; i < 20000; i++ {
		var c []byte
		if i%2 == 0 {
			c = make([]byte, r.IntN(64))
			for j := range c {
				c[j] = byte(r.IntN(256))
			}
		} else {
			c = bytes.Clone(bueno)
			for k := 0; k < 1+r.IntN(4); k++ {
				c[r.IntN(len(c))] = byte(r.IntN(256))
			}
		}
		_ = Decompress(make([]byte, r.IntN(len(src)+16)), c)
	}
}

func FuzzDecompress(f *testing.F) {
	var tb Tabla
	f.Add(Compress(nil, bytes.Repeat([]byte("abc"), 100), &tb), 300)
	f.Add([]byte{0xf0, 255, 0}, 300)
	f.Fuzz(func(t *testing.T, c []byte, n int) {
		if n < 0 || n > 1<<20 {
			return
		}
		_ = Decompress(make([]byte, n), c)
	})
}

func FuzzIdaYVuelta(f *testing.F) {
	f.Add([]byte("kindling kindling kindling"))
	f.Fuzz(func(t *testing.T, src []byte) { idaYVuelta(t, src) })
}

func BenchmarkMuestra(b *testing.B) {
	p := os.Getenv("KLING_LZ4_MUESTRA")
	if p == "" {
		b.Skip("sin KLING_LZ4_MUESTRA")
	}
	src, err := os.ReadFile(p)
	if err != nil {
		b.Fatal(err)
	}
	const bloque = 1 << 20
	var tb Tabla
	comp := make([][]byte, 0, len(src)/bloque+1)
	for i := 0; i < len(src); i += bloque {
		comp = append(comp, Compress(nil, src[i:min(i+bloque, len(src))], &tb))
	}
	b.Run("comprimir", func(b *testing.B) {
		b.SetBytes(int64(len(src)))
		buf := make([]byte, 0, CompressBound(bloque))
		for b.Loop() {
			for i := 0; i < len(src); i += bloque {
				buf = Compress(buf[:0], src[i:min(i+bloque, len(src))], &tb)
			}
		}
	})
	b.Run("descomprimir", func(b *testing.B) {
		b.SetBytes(int64(len(src)))
		out := make([]byte, len(src))
		for b.Loop() {
			for k, i := 0, 0; i < len(src); k, i = k+1, i+bloque {
				if err := Decompress(out[i:min(i+bloque, len(src))], comp[k]); err != nil {
					b.Fatal(err)
				}
			}
		}
	})
}

// Compress no emite repeticiones de menos de minUtil bytes, y Decompress las
// sigue admitiendo (los volcados de antes las llevan).
func TestRepeticionesCortas(t *testing.T) {
	src := []byte("0123abcd4567abcd89..................................")
	var tb Tabla
	if z := Compress(nil, src[:24], &tb); !bytes.Contains(z, src[:24]) {
		t.Errorf("emitió una repetición de 4 bytes: %q", z)
	}
	corta := []byte{0x40, 'a', 'b', 'c', 'd', 4, 0, 0x50, 'v', 'w', 'x', 'y', 'z'}
	dst := make([]byte, 13)
	if err := Decompress(dst, corta); err != nil || string(dst) != "abcdabcdvwxyz" {
		t.Errorf("%q, %v", dst, err)
	}
}
