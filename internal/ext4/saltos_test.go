package ext4

import (
	"bytes"
	"io"
	"math/rand/v2"
	"testing"
	"time"
)

// Un tar que se puede saltar con Seek da el mismo árbol y los mismos errores
// que uno que hay que leer entero; en particular, uno cortado no pasa por
// bueno en ninguno de los dos.
func TestAddTarConSeekIgualQueSin(t *testing.T) {
	capa := capaGrande(t, 60, 1<<20)
	arbol := func(r io.Reader) (string, error) {
		root := NewDir(0o755, 0, 0, time.Unix(0, 0))
		err := root.AddTar(r, TarOptions{})
		var b bytes.Buffer
		_ = root.Walk(func(p string, n *Node) error {
			b.WriteString(p)
			b.WriteByte(byte(n.Size))
			return nil
		})
		return b.String(), err
	}
	r := rand.New(rand.NewPCG(3, 4))
	cortes := []int{len(capa), len(capa) - 512, len(capa) - 1024, len(capa) - 1025}
	for range 300 {
		cortes = append(cortes, r.IntN(len(capa)))
	}
	for _, n := range cortes {
		con, errCon := arbol(bytes.NewReader(capa[:n]))
		sin, errSin := arbol(struct{ io.Reader }{bytes.NewReader(capa[:n])})
		if (errCon == nil) != (errSin == nil) || con != sin {
			t.Fatalf("cortado en %d de %d: con Seek %v, sin él %v (mismo árbol: %v)", n, len(capa), errCon, errSin, con == sin)
		}
	}
}

// Leer varios bloques de una vez da lo mismo que ir bloque a bloque, también
// con huecos, extents desordenados y extents que se pisan.
func TestExtentReaderPorTramos(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	img := make([]byte, 64*blockSize)
	for i := range img {
		img[i] = byte(r.Uint32())
	}
	for range 200 {
		var runs []run
		for range r.IntN(6) {
			n := r.Uint64N(8)
			runs = append(runs, run{r.Uint64N(24), r.Uint64N(64 - n), n})
		}
		size := 1 + r.Int64N(30*blockSize)
		quiero := make([]byte, size)
		for i := range quiero {
			blk := uint64(i / blockSize)
			for _, e := range runs {
				if blk >= e.logical && blk < e.logical+e.n {
					if e.phys != 0 {
						quiero[i] = img[(e.phys+blk-e.logical)*blockSize+uint64(i%blockSize)]
					}
					break
				}
			}
		}
		x := &extentReader{&Extents{r: bytes.NewReader(img), runs: runs}, size}
		off := r.Int64N(size)
		got := make([]byte, 1+r.Int64N(size))
		n, err := x.ReadAt(got, off)
		if resto := size - off; int64(len(got)) > resto {
			if err != nil && err != io.EOF || int64(n) != resto {
				t.Fatalf("lectura hasta el final: %d de %d, %v", n, resto, err)
			}
		} else if err != nil || n != len(got) {
			t.Fatalf("%d de %d, %v", n, len(got), err)
		}
		if !bytes.Equal(got[:n], quiero[off:off+int64(n)]) {
			t.Fatalf("no es lo mismo que bloque a bloque: runs %v, off %d, %d bytes", runs, off, n)
		}
	}
}
