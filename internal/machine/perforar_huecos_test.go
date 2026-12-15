//go:build linux

package machine

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

// perforarHuecos deja el volcado igual al leerlo y con menos bloques, y no
// sigue un enlace plantado en lugar del mem.file.
func TestPerforarHuecosEnElDaemon(t *testing.T) {
	dir := t.TempDir()
	if !sabeDeHuecos(t, dir) {
		t.Skip("este sistema de ficheros no distingue huecos")
	}
	mem := filepath.Join(dir, "mem.file")
	want := volcadoDeMuestra(t, mem)
	antes := allocatedBytes(mem)
	if _, err := perforarHuecos(context.Background(), mem); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(mem)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("perforar cambió el contenido")
	}
	if despues := allocatedBytes(mem); despues >= antes/2 {
		t.Errorf("asignado %d -> %d: no perforó los ceros", antes, despues)
	}

	enlace := filepath.Join(dir, "enlace")
	if err := os.Symlink(mem, enlace); err != nil {
		t.Fatal(err)
	}
	if _, err := perforarHuecos(context.Background(), enlace); err == nil {
		t.Error("perforarHuecos siguió un enlace")
	}
}

// Un mem.file con un segundo enlace duro no se toca: perforarlo cambiaría
// también el otro nombre, que puede no ser del daemon.
func TestPerforarHuecosRechazaEnlaceDuro(t *testing.T) {
	dir := t.TempDir()
	mem := filepath.Join(dir, "mem.file")
	want := volcadoDeMuestra(t, mem)
	if err := os.Link(mem, filepath.Join(dir, "otro")); err != nil {
		t.Fatal(err)
	}
	if _, err := perforarHuecos(context.Background(), mem); err == nil {
		t.Error("perforarHuecos aceptó un fichero con dos enlaces")
	}
	if got, err := os.ReadFile(mem); err != nil || !bytes.Equal(got, want) {
		t.Errorf("el fichero rechazado cambió (%v)", err)
	}
}

// Cancelado, devuelve el error y el volcado se lee igual que antes.
func TestPerforarHuecosCanceladoDejaElContenido(t *testing.T) {
	dir := t.TempDir()
	mem := filepath.Join(dir, "mem.file")
	want := volcadoDeMuestra(t, mem)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := perforarHuecos(ctx, mem); err == nil {
		t.Error("perforarHuecos cancelado no devolvió error")
	}
	if got, err := os.ReadFile(mem); err != nil || !bytes.Equal(got, want) {
		t.Errorf("cancelar cambió el contenido (%v)", err)
	}
}
