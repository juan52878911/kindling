package machine

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Un thaw que aborta corta su precarga: precargar mira el ctx entre trozo y
// trozo y no sigue leyendo un volcado que ya nadie va a cargar.
func TestPrecargarParaConElCtx(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mem.file")
	// Sin ceros: ZFS con compresión guarda los bloques de ceros como huecos,
	// y precargar no los lee.
	datos := make([]byte, 8*precargaTrozo)
	for i := range datos {
		datos[i] = byte(i) | 1
	}
	if err := os.WriteFile(path, datos, 0o600); err != nil {
		t.Fatal(err)
	}
	// Recién escrito ya está en la caché: no hay nada que leer.
	if n := precargar(context.Background(), path); n != 0 && bytesEnCache(path) == int64(len(datos)) {
		t.Fatalf("precargar releyó %d bytes que ya estaban en la caché", n)
	}
	soltarDeCache(t, path)
	fuera := int64(len(datos)) - bytesEnCache(path)
	if n := precargar(context.Background(), path); n < fuera {
		t.Fatalf("precargar leyó %d bytes de los %d que faltaban", n, fuera)
	}
	if n := bytesEnCache(path); fuera > 0 && n != int64(len(datos)) {
		t.Errorf("quedaron en la caché %d bytes de %d", n, len(datos))
	}
	soltarDeCache(t, path)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if n := precargar(ctx, path); n != 0 {
		t.Fatalf("con el ctx cancelado precargar leyó %d bytes; quería 0", n)
	}
}

// Las precargas de thaw tienen tope: en una tormenta de thaws, las que no
// caben no se lanzan. Cada precarga se queda abriendo una FIFO sin escritor,
// así que ocupa su turno hasta que la prueba la suelta.
func TestPrecargarEnFondoTieneTope(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "mem.file")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	if n := precargasEnCurso.Load(); n != 0 {
		t.Fatalf("%d precargas en curso antes de empezar", n)
	}
	lanzadas := 0
	for range 4 * precargasMax {
		if precargarEnFondo(context.Background(), fifo, precargar) {
			lanzadas++
		}
	}
	// Con un escritor, la FIFO se abre: las que esperan ven un fichero de
	// tamaño 0 y acaban. Se cierra cuando han acabado todas, para que ninguna
	// se quede esperando a otro escritor.
	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if lanzadas != precargasMax {
		t.Fatalf("se lanzaron %d precargas a la vez; el tope es %d", lanzadas, precargasMax)
	}
	limite := time.Now().Add(5 * time.Second)
	for precargasEnCurso.Load() != 0 {
		if time.Now().After(limite) {
			t.Fatalf("%d precargas siguen en curso", precargasEnCurso.Load())
		}
		time.Sleep(time.Millisecond)
	}
}

// soltarDeCache saca path de la caché de páginas; en tmpfs o macOS puede que
// no salga.
func soltarDeCache(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	dropCache(path)
}

// precargarDespertar pide solo sus zonas, sin pasarse del fichero aunque sea
// más corto que ellas.
func TestPrecargarDespertarPideSusZonas(t *testing.T) {
	if !lecturaAsincrona {
		t.Skip("aquí precargarDespertar es precargar")
	}
	const mib = 1 << 20
	lleno := func(tam int64) string {
		ruta := filepath.Join(t.TempDir(), "mem")
		if err := os.WriteFile(ruta, bytes.Repeat([]byte{1}, int(tam)), 0o600); err != nil {
			t.Fatal(err)
		}
		dropCache(ruta)
		return ruta
	}
	for _, c := range []struct{ tam, quiero int64 }{
		{64 * mib, (3 + 2 + 10 + 5 + 11 + 3 + 6 + 3 + 5) * mib},
		{20 * mib, (3 + 2 + 10 + 4 + 3 + 6) * mib}, // las del final pisan a las otras
		{mib + 1, 2 * (mib + 1)},                   // la del final y la del principio son la misma
		{0, 0},
	} {
		ruta := lleno(c.tam)
		if n := precargarDespertar(context.Background(), ruta); n != c.quiero {
			t.Errorf("fichero de %d bytes: pidió %d, quería %d", c.tam, n, c.quiero)
		}
	}
	// De un fichero disperso, solo los datos.
	ruta := lleno(mib)
	if err := os.Truncate(ruta, 256*mib); err != nil {
		t.Fatal(err)
	}
	if n := precargarDespertar(context.Background(), ruta); n != mib {
		t.Errorf("disperso con 1 MiB de datos: pidió %d bytes", n)
	}
	ctx, cortar := context.WithCancel(context.Background())
	cortar()
	if n := precargarDespertar(ctx, ruta); n != 0 {
		t.Errorf("con el thaw abortado pidió %d bytes", n)
	}
	if n := precargarDespertar(context.Background(), "/no/existe"); n != 0 {
		t.Errorf("de un fichero que no está: %d", n)
	}
}

// Un hueco que el invitado va a volver a pedir también se trae a la caché, y
// nada fuera de los tramos pedidos.
func TestPrecargarTramosTraeLosHuecos(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mem.full")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(8 << 20); err != nil {
		t.Fatal(err)
	}
	pedido := tramo{1 << 20, 2 << 20}
	if n := precargarTramos(context.Background(), path, []tramo{pedido}); n != pedido.fin-pedido.ini {
		t.Fatalf("leyó %d bytes de %d", n, pedido.fin-pedido.ini)
	}
	if vec := paginasEnCache(f, 0, 8<<20); vec != nil && len(faltanEnCache(f, pedido.ini, pedido.fin)) != 0 {
		t.Error("el hueco pedido sigue sin estar en la caché")
	}
	if n := precargarTramos(context.Background(), path+".no", []tramo{pedido}); n != 0 {
		t.Errorf("sin fichero leyó %d bytes", n)
	}
}
