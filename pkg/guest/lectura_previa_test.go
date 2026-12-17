package guest

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

func TestNuevaOrdenMiraDentroDeUnaShell(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"sh", "node"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/true\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("node", filepath.Join(dir, "nodejs")); err != nil {
		t.Fatal(err)
	}
	o := nuevaOrden([]string{"sh", "-c", "cd /x && nodejs a.js | node -"}, []string{"A=1", "PATH=" + dir}, "")
	real, _ := filepath.EvalSymlinks(dir)
	if got := o.programas(); !slices.Equal(got, []string{filepath.Join(real, "sh"), filepath.Join(real, "node")}) {
		t.Errorf("programas = %v", got)
	}
	if got := nuevaOrden(slices.Repeat([]string{"a b"}, 100), nil, ""); len(got.palabras) != maxPalabras {
		t.Errorf("una orden larga guarda %d palabras", len(got.palabras))
	}
}

func TestLecturaPreviaRecuerdaLasUltimas(t *testing.T) {
	var l lecturaPrevia
	for i := range maxLanzados + 3 {
		l.lanza([]string{"p", string(rune('a' + i))}, nil, "")
	}
	l.lanza([]string{"p", "e"}, nil, "")
	if len(l.ordenes) != maxLanzados || l.ordenes[maxLanzados-1].palabras[1] != "e" || l.ordenes[0].palabras[1] != "d" {
		t.Errorf("%+v", l.ordenes)
	}
}

// Una orden que nombra una tubería no puede dejar colgado a /drop-caches.
func TestApuntarNoSeCuelgaEnUnaTuberia(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(p, 0o755); err != nil {
		t.Skip(err)
	}
	var l lecturaPrevia
	l.lanza([]string{p}, nil, "")
	t0 := time.Now()
	l.apuntar()
	if d := time.Since(t0); d > 5*time.Second {
		t.Errorf("tardó %v", d)
	}
}
