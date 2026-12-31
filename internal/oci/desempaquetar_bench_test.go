package oci

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// BenchmarkDesempaquetar descomprime en Go una capa de 256 MiB que se
// comprime a un tercio, más o menos, comprobando su diff_id.
func BenchmarkDesempaquetar(b *testing.B) {
	b.Setenv("KLING_UNPACK", "0")
	r := rand.New(rand.NewPCG(1, 2))
	palabras := make([][]byte, 1500)
	for i := range palabras {
		palabras[i] = make([]byte, 3+r.IntN(12))
		for j := range palabras[i] {
			palabras[i][j] = byte('a' + r.IntN(26))
		}
	}
	var plano bytes.Buffer
	for plano.Len() < 256<<20 {
		plano.Write(palabras[r.IntN(len(palabras))])
	}
	h := sha256.Sum256(plano.Bytes())
	d := b.TempDir()
	comprimir := map[string]func(string) error{
		"gzip": func(p string) error {
			var c bytes.Buffer
			zw := gzip.NewWriter(&c)
			_, _ = zw.Write(plano.Bytes())
			_ = zw.Close()
			return os.WriteFile(p, c.Bytes(), 0o600)
		},
		"zstd": func(p string) error {
			cmd := exec.Command("zstd", "-q", "-3", "-o", p)
			cmd.Stdin = bytes.NewReader(plano.Bytes())
			return cmd.Run()
		},
	}
	for _, f := range []string{"gzip", "zstd"} {
		p := filepath.Join(d, "capa."+f)
		if err := comprimir[f](p); err != nil {
			b.Logf("%s: %v", f, err)
			continue
		}
		l := Layer{Path: p, DiffID: "sha256:" + hex.EncodeToString(h[:])}
		l.MediaType = "application/vnd.oci.image.layer.v1.tar+" + f
		b.Run(f, func(b *testing.B) {
			b.SetBytes(int64(plano.Len()))
			b.ReportAllocs()
			dst := filepath.Join(d, "capa.tar")
			for b.Loop() {
				if err := unpack(context.Background(), l, dst, nil, 0); err != nil {
					b.Fatal(err)
				}
				os.Remove(dst)
			}
		})
	}
}
