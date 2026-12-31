package guest

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestGeneracionEnRAMSinMontaje(t *testing.T) {
	raiz := t.TempDir()
	run, dev := filepath.Join(raiz, "run"), filepath.Join(raiz, "dev")
	d, ram := filepath.Join(run, "kindling"), filepath.Join(dev, ".kindling")
	viejo := enRAM
	t.Cleanup(func() { enRAM = viejo })
	enRAM = func(p string) bool { return p == dev }
	// Lo que dejó en el disco un agente anterior.
	for _, p := range []string{d, dev} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(d, "generation"), []byte("7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	si := func() bool { return true }
	for n := uint64(1); n <= 3; n++ {
		if err := enlazarEnRAM(d, ram); err != nil {
			t.Fatal(err)
		}
		if err := writeGenerationSi(filepath.Join(d, "generation"), n, si); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(filepath.Join(ram, "generation")); err != nil || string(b) != fmt.Sprintln(n) {
			t.Fatalf("en RAM: %q %v", b, err)
		}
		// El entrypoint de una imagen vacía /run.
		if err := os.RemoveAll(d); err != nil {
			t.Fatal(err)
		}
		if es, _ := os.ReadDir(run); len(es) != 0 {
			t.Fatalf("queda %v en /run", es)
		}
	}
	// Con algo ajeno dentro se queda como está, y se escribe en el disco.
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "ajeno"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := enlazarEnRAM(d, ram); err == nil {
		t.Error("se llevó por delante un directorio con ficheros ajenos")
	}
	if err := writeGenerationSi(filepath.Join(d, "generation"), 9, si); err != nil {
		t.Error(err)
	}
	// Con /run ya en RAM no hace falta nada.
	enRAM = func(string) bool { return true }
	otro := filepath.Join(raiz, "run2", "kindling")
	if err := enlazarEnRAM(otro, ram); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(otro); !os.IsNotExist(err) {
		t.Error("enlazó sin hacer falta")
	}
}
