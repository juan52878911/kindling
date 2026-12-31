package ext4

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// capaGrande es un tar parecido al de una imagen de node: muchos ficheros
// pequeños en directorios anidados, unos cuantos grandes con tramos a cero y
// enlaces. El mismo n da siempre los mismos bytes.
func capaGrande(tb testing.TB, ficheros int, grandes int64) []byte {
	tb.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	r := rand.New(rand.NewPCG(1, 2))
	hora := time.Unix(1700000000, 0)
	datos := make([]byte, 1<<20)
	for i := range datos {
		datos[i] = byte(r.Uint32())
	}
	poner := func(h *tar.Header, d []byte) {
		h.ModTime = hora
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if err := tw.WriteHeader(h); err != nil {
			tb.Fatal(err)
		}
		if _, err := tw.Write(d); err != nil {
			tb.Fatal(err)
		}
	}
	dir := ""
	for i := range ficheros {
		if i%12 == 0 {
			dir = fmt.Sprintf("usr/lib/node_modules/paquete-%03d/lib/modulo-%d/", i/240, i/12)
			poner(&tar.Header{Typeflag: tar.TypeDir, Name: dir, Mode: 0o755}, nil)
		}
		n := 200 + r.IntN(1<<(8+r.IntN(8)))
		off := r.IntN(len(datos) - n)
		h := &tar.Header{Typeflag: tar.TypeReg, Name: fmt.Sprintf("%sfichero-%05d.js", dir, i), Size: int64(n)}
		if i%500 == 0 {
			h.PAXRecords = map[string]string{"SCHILY.xattr.security.capability": "\x01\x00\x00\x02\x00\x04\x00\x00"}
		}
		poner(h, datos[off:off+n])
		if i%50 == 0 {
			poner(&tar.Header{Typeflag: tar.TypeSymlink, Name: fmt.Sprintf("%senlace-%d", dir, i), Linkname: fmt.Sprintf("fichero-%05d.js", i)}, nil)
			poner(&tar.Header{Typeflag: tar.TypeLink, Name: fmt.Sprintf("%sduro-%d", dir, i), Linkname: fmt.Sprintf("%sfichero-%05d.js", dir, i)}, nil)
		}
	}
	for i := int64(0); grandes > 0 && i < 4; i++ {
		tam := grandes / 4
		h := &tar.Header{Typeflag: tar.TypeReg, Name: fmt.Sprintf("usr/bin/grande-%d", i), Mode: 0o755, Size: tam, ModTime: hora}
		if err := tw.WriteHeader(h); err != nil {
			tb.Fatal(err)
		}
		ceros := make([]byte, 64<<10)
		for tam > 0 {
			d := datos[:min(tam, int64(len(datos)))]
			if r.IntN(4) == 0 {
				d = ceros[:min(tam, int64(len(ceros)))]
			}
			if _, err := tw.Write(d); err != nil {
				tb.Fatal(err)
			}
			tam -= int64(len(d))
		}
	}
	if err := tw.Close(); err != nil {
		tb.Fatal(err)
	}
	return b.Bytes()
}

func opcionesFijas() Options {
	t := time.Unix(1700000000, 0)
	return Options{Time: t, UUID: [16]byte{1, 2, 3}, LostFound: true, ZeroHoles: true, SlackBlocks: 8192, SlackInodes: 1024}
}

func arbolDe(tb testing.TB, capa string) *Node {
	tb.Helper()
	t := time.Unix(1700000000, 0)
	root := NewDir(0o755, 0, 0, t)
	f, err := os.Open(capa)
	if err != nil {
		tb.Fatal(err)
	}
	defer f.Close()
	if err := root.AddTar(f, TarOptions{Whiteouts: true, Time: t}); err != nil {
		tb.Fatal(err)
	}
	return root
}

func BenchmarkImportar(b *testing.B) {
	for _, m := range []struct {
		nombre   string
		ficheros int
		grandes  int64
	}{{"27000-ficheros", 27000, 64 << 20}, {"grandes-1GiB", 200, 1 << 30}} {
		d := b.TempDir()
		capa := filepath.Join(d, "capa.tar")
		tam := func() int64 {
			c := capaGrande(b, m.ficheros, m.grandes)
			if err := os.WriteFile(capa, c, 0o600); err != nil {
				b.Fatal(err)
			}
			return int64(len(c))
		}()
		b.Run(m.nombre+"/arbol", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				arbolDe(b, capa)
			}
		})
		b.Run(m.nombre+"/ext4", func(b *testing.B) {
			b.SetBytes(tam)
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				root := arbolDe(b, capa)
				f, err := os.Create(filepath.Join(d, "img"))
				if err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if _, err := Write(f, root, []Stream{TarStream(func() (io.ReadCloser, error) { return os.Open(capa) })}, opcionesFijas()); err != nil {
					b.Fatal(err)
				}
				f.Close()
			}
		})
		// La imagen escrita, leída entera como cuando es la base de otra.
		b.Run(m.nombre+"/base", func(b *testing.B) {
			b.SetBytes(tam)
			b.ReportAllocs()
			f, err := os.Open(filepath.Join(d, "img"))
			if err != nil {
				b.Skip(err)
			}
			defer f.Close()
			buf := make([]byte, 1<<20)
			for b.Loop() {
				root, err := Read(f)
				if err != nil {
					b.Fatal(err)
				}
				err = root.Walk(func(_ string, n *Node) error {
					if !n.IsReg() {
						return nil
					}
					r, err := n.Open()
					if err != nil {
						return err
					}
					defer r.Close()
					_, err = io.CopyBuffer(struct{ io.Writer }{io.Discard}, r, buf)
					return err
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
