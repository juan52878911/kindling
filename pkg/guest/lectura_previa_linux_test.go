package guest

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Se apunta lo que estaba en la caché, se conserva entre dos sueltas si nadie
// lo lanza, y al lanzarlo vuelve a la caché y se gasta.
func TestLecturaPreviaDevuelveLoQueHabia(t *testing.T) {
	// No en /tmp: en tmpfs no hay caché que soltar.
	dir, err := os.MkdirTemp(".", "previa")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	dir, _ = filepath.Abs(dir)
	p := filepath.Join(dir, "programa")
	// Cabe en los 128 KiB de read_ahead_kb por defecto: readahead(2) recorta
	// cada petición a la ventana del disco, y la del host del test no la elegimos.
	const relleno = 64 << 10
	if err := os.WriteFile(p, append([]byte("#!/nada\n"), bytes.Repeat([]byte("x"), relleno)...), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	enCache := func() (n int64) {
		for _, x := range tramosEnCache(f, relleno+8) {
			n += x.fin - x.ini
		}
		return n
	}
	soltar := func() {
		_ = f.Sync()
		// POSIX_FADV_DONTNEED
		if _, _, e := syscall.Syscall6(syscall.SYS_FADVISE64, f.Fd(), 0, 0, 4, 0, 0); e != 0 {
			t.Skip(e)
		}
	}
	antes := enCache()
	var l lecturaPrevia
	l.lanza([]string{p}, nil, "")
	l.apuntar()
	soltar()
	if n := enCache(); n > antes/2 {
		t.Skipf("el sistema de ficheros no suelta la caché: %d de %d bytes", n, antes)
	}
	l.apuntar()
	o := nuevaOrden([]string{p}, nil, "")
	if len(l.apuntado) != 1 {
		t.Fatalf("la segunda suelta olvidó lo apuntado: %v", l.apuntado)
	}
	l.pedir(o)
	waitUntil(t, "the file to be cached again", func() bool { return enCache() >= antes })
	if len(l.apuntado) != 0 {
		t.Errorf("lo apuntado no se gastó: %v", l.apuntado)
	}
}
