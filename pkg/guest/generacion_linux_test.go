package guest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// raizDeGeneracion da /run/kindling/generation y /dev/.kindling de una raíz
// falsa en la que solo /dev está en RAM.
func raizDeGeneracion(t *testing.T) (publico, ram string) {
	t.Helper()
	raiz := t.TempDir()
	dev := filepath.Join(raiz, "dev")
	for _, p := range []string{filepath.Join(raiz, "run"), dev} {
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	viejo := enRAM
	t.Cleanup(func() { enRAM = viejo })
	enRAM = func(p string) bool { return p == dev }
	return filepath.Join(raiz, "run", "kindling", "generation"), filepath.Join(dev, ".kindling")
}

func siempre() bool { return true }

func TestGeneracionEnRAMSinMontaje(t *testing.T) {
	publico, ram := raizDeGeneracion(t)
	d := filepath.Dir(publico)
	// Lo que dejó en el disco un agente anterior.
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{publico, tmpGeneracion(publico, 7), tmpGeneracion(publico, 8)} {
		if err := os.WriteFile(p, []byte("7\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for n := uint64(1); n <= 3; n++ {
		p := generacionEnRAM(publico, ram)
		if p != filepath.Join(ram, "generation") {
			t.Fatalf("escribe en %s", p)
		}
		if err := writeGenerationSi(p, n, siempre); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(publico); err != nil || string(b) != fmt.Sprintln(n) {
			t.Fatalf("por el nombre público: %q %v", b, err)
		}
		// El entrypoint de una imagen vacía /run.
		if err := os.RemoveAll(d); err != nil {
			t.Fatal(err)
		}
		if es, _ := os.ReadDir(filepath.Dir(d)); len(es) != 0 {
			t.Fatalf("queda %v en /run", es)
		}
	}
	// Con algo ajeno dentro se queda como está, y la generación va a la RAM.
	if err := os.Mkdir(d, 0o755); err != nil {
		t.Fatal(err)
	}
	ajeno := filepath.Join(d, "ajeno")
	if err := os.WriteFile(ajeno, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if p := generacionEnRAM(publico, ram); p != filepath.Join(ram, "generation") {
		t.Errorf("escribe en %s", p)
	}
	if _, err := os.Stat(ajeno); err != nil {
		t.Error("se llevó por delante un fichero ajeno")
	}
}

// Quien pueda escribir en /run no lleva al agente, que es root, a escribir en
// otro fichero.
func TestGeneracionNoSigueLoPlantadoEnRun(t *testing.T) {
	publico, ram := raizDeGeneracion(t)
	d := filepath.Dir(publico)
	generacionEnRAM(publico, ram)
	victima := filepath.Join(t.TempDir(), "passwd")
	if err := os.WriteFile(victima, []byte("root"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(d); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(d, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victima, tmpGeneracion(publico, 5)); err != nil {
		t.Fatal(err)
	}
	if err := writeGenerationSi(generacionEnRAM(publico, ram), 5, siempre); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(filepath.Join(ram, "generation")); string(b) != "5\n" {
		t.Errorf("en RAM: %q", b)
	}
	// Sin RAM se escribe en el disco, y tampoco ahí se sigue el enlace.
	enRAM = func(string) bool { return false }
	if err := errors.Join(os.Remove(d), os.Mkdir(d, 0o777), os.Symlink(victima, tmpGeneracion(publico, 5))); err != nil {
		t.Fatal(err)
	}
	if err := writeGenerationSi(generacionEnRAM(publico, ram), 5, siempre); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(publico); string(b) != "5\n" {
		t.Errorf("en disco: %q", b)
	}
	if b, _ := os.ReadFile(victima); string(b) != "root" {
		t.Errorf("el agente escribió en el destino del enlace: %q", b)
	}
}

// Un directorio en RAM en el que escribe alguien más no sirve.
func TestGeneracionExigeUnDirectorioPropio(t *testing.T) {
	publico, ram := raizDeGeneracion(t)
	if err := os.Mkdir(ram, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ram, 0o777); err != nil {
		t.Fatal(err)
	}
	if p := generacionEnRAM(publico, ram); p != publico {
		t.Errorf("escribe en %s", p)
	}
	if err := os.Remove(ram); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), ram); err != nil {
		t.Fatal(err)
	}
	if p := generacionEnRAM(publico, ram); p != publico {
		t.Errorf("escribe en %s", p)
	}
}
