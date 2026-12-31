package oci

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"testing"
	"testing/iotest"
)

// escritorCorto falla al pasar de tope bytes, como un disco lleno.
type escritorCorto struct {
	bytes.Buffer
	tope int
}

var errLleno = errors.New("no space left")

func (e *escritorCorto) Write(p []byte) (int, error) {
	if k := e.tope - e.Len(); len(p) > k {
		n, _ := e.Buffer.Write(p[:k])
		return n, errLleno
	}
	return e.Buffer.Write(p)
}

// contador cuenta lo que se le ha leído.
type contador struct {
	io.Reader
	n int
}

func (c *contador) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.n += n
	return n, err
}

func TestVolcar(t *testing.T) {
	datos := make([]byte, 5*trozoVolcado+123)
	for i := range datos {
		datos[i] = byte(i * i >> 7)
	}
	for _, tam := range []int{0, 1, trozoVolcado, trozoVolcado + 1, len(datos)} {
		var w bytes.Buffer
		h := sha256.New()
		n, err := volcar(&w, h, iotest.HalfReader(bytes.NewReader(datos[:tam])))
		if err != nil || n != int64(tam) || !bytes.Equal(w.Bytes(), datos[:tam]) {
			t.Fatalf("%d bytes: escribió %d, %v", tam, n, err)
		}
		if got, want := h.Sum(nil), sha256.Sum256(datos[:tam]); !bytes.Equal(got, want[:]) {
			t.Fatalf("%d bytes: el hash no es el de lo escrito", tam)
		}
	}

	// Un error de lectura sale tal cual, con lo leído antes ya escrito: unpack
	// devuelve esa cuenta al presupuesto si reintenta la capa.
	roto := errors.New("roto")
	var w bytes.Buffer
	n, err := volcar(&w, nil, io.MultiReader(bytes.NewReader(datos[:trozoVolcado+7]), iotest.ErrReader(roto)))
	if !errors.Is(err, roto) || n != trozoVolcado+7 || w.Len() != trozoVolcado+7 {
		t.Fatalf("error de lectura: n = %d, %v", n, err)
	}

	// Un error de escritura corta la descompresión en vez de seguir hasta el
	// final de la capa.
	src := &contador{Reader: io.LimitReader(ceros{}, 1<<40)}
	if n, err := volcar(&escritorCorto{tope: trozoVolcado + 5}, sha256.New(), src); !errors.Is(err, errLleno) || n != trozoVolcado+5 {
		t.Fatalf("error de escritura: n = %d, %v", n, err)
	}
}

type ceros struct{}

func (ceros) Read(p []byte) (int, error) { clear(p); return len(p), nil }
