package durable

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepararPublicaODescarta(t *testing.T) {
	dir := t.TempDir()
	ruta := filepath.Join(dir, "sello")
	nombres := func() (out []string) {
		es, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range es {
			out = append(out, e.Name())
		}
		return out
	}

	p, err := Preparar(ruta, []byte("uno"), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ruta); !os.IsNotExist(err) {
		t.Fatalf("existe antes de publicarse: %v", err)
	}
	p.Descartar()
	if n := nombres(); len(n) != 0 {
		t.Fatalf("descartado, quedan %v", n)
	}
	// Publicar algo que ya no está falla y no deja nada.
	if err := p.Publicar(); err == nil {
		t.Fatal("publicó un temporal descartado")
	}

	if p, err = Preparar(ruta, []byte("dos"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.Publicar(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(ruta); err != nil || string(b) != "dos" {
		t.Fatalf("publicado: %q %v", b, err)
	}
	if n := nombres(); len(n) != 1 {
		t.Fatalf("quedan %v", n)
	}
}
