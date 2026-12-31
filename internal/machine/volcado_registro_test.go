package machine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"github.com/juan52878911/kindling/internal/events"
	"github.com/juan52878911/kindling/pkg/api"
	"hash/crc32"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/juan52878911/kindling/internal/digest"
	"github.com/juan52878911/kindling/internal/esquema"
)

const idRegistro = "0123456789abcdef"

// maquinaConRegistro deja una máquina con un registro: estado "estado nuevo", la
// página 1 a 'N' y la 2 devuelta. Da el Manager, su directorio y el overlay.
func maquinaConRegistro(t *testing.T, sobre bool) (*Manager, string, string) {
	t.Helper()
	m, _ := managerConAlmacen(t, "c0aa170000000031", "dorado")
	dir, enAlmacen := m.dir(idRegistro), m.alm.dirInstancia(idRegistro)
	for _, d := range []string{dir, enAlmacen} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if !sabeDeHuecos(t, enAlmacen) {
		t.Skip("este sistema de ficheros no distingue huecos")
	}
	overlay := filepath.Join(enAlmacen, "overlay.ext4")
	if err := os.WriteFile(overlay, []byte("disco"), 0o600); err != nil {
		t.Fatal(err)
	}
	if sobre {
		escribirPaginas(t, m.alm.acumuladoDiff(idRegistro), paginaDe('v'), paginaDe('v'), paginaDe('v'))
	}
	origen := t.TempDir()
	snap, diff := filepath.Join(origen, "snap"), filepath.Join(origen, "diff")
	if err := os.WriteFile(snap, []byte("estado nuevo"), 0o600); err != nil {
		t.Fatal(err)
	}
	escribirPaginas(t, diff, nil, paginaDe('N'), nil)
	sha, err := digest.File(snap)
	if err != nil {
		t.Fatal(err)
	}
	h := cabeceraRegistro{ID: idRegistro, Snap: int64(len("estado nuevo")), Sobre: sobre,
		Datos: []tramo{{pagina, 2 * pagina}}, Vacias: []tramo{{2 * pagina, 3 * pagina}},
		Sello: sello{Cabecera: esquema.Cabecera{Schema: versionSello}, SnapSHA256: sha, MemBytes: 3 * pagina, At: time.Now(), DiffBase: "/dorado/mem.file"}}
	if h.Overlay, err = huellaDelOverlay(overlay); err != nil {
		t.Fatal(err)
	}
	fs, err := os.Open(snap)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	fd, err := os.Open(diff)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	if err := escribirRegistro(context.Background(), dir, h, fs, fd, overlay); err != nil {
		t.Fatal(err)
	}
	return m, dir, overlay
}

func hayRegistro(dir string) bool { return existe(filepath.Join(dir, registroVolcado)) }

// Pasarlo da el mismo volcado que un freeze de siempre, y repetirlo, como tras un
// corte antes de borrarlo, también.
func TestAplicarRegistro(t *testing.T) {
	for _, sobre := range []bool{false, true} {
		m, dir, _ := maquinaConRegistro(t, sobre)
		ahora := time.Now()
		if err := volcadoValido(dir, &ahora); err != nil {
			t.Fatalf("con el registro entero el volcado vale: %v", err)
		}
		copia, err := os.ReadFile(filepath.Join(dir, registroVolcado))
		if err != nil {
			t.Fatal(err)
		}
		cero := make([]byte, pagina)
		quiero := bytes.Join([][]byte{cero, paginaDe('N'), cero}, nil)
		if sobre {
			copy(quiero, paginaDe('v'))
		}
		for vuelta := range 2 {
			if _, err := m.aplicarRegistro(context.Background(), idRegistro); err != nil {
				t.Fatal(err)
			}
			if hayRegistro(dir) {
				t.Fatal("el registro sigue tras pasarlo")
			}
			if err := volcadoValido(dir, &ahora); err != nil {
				t.Fatalf("vuelta %d: %v", vuelta, err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "mem.file")); err != nil || !bytes.Equal(got, quiero) {
				t.Fatalf("vuelta %d, sobre=%v: la memoria no es la congelada (%v)", vuelta, sobre, err)
			}
			if err := os.WriteFile(filepath.Join(dir, registroVolcado), copia, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Cortado en cualquier punto, o con un byte cambiado, no vale y no se aplica.
func TestRegistroDañado(t *testing.T) {
	m, dir, _ := maquinaConRegistro(t, false)
	ruta := filepath.Join(dir, registroVolcado)
	bueno, err := os.ReadFile(ruta)
	if err != nil {
		t.Fatal(err)
	}
	probar := func(b []byte) {
		t.Helper()
		if err := os.WriteFile(ruta, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if vale, err := registroValido(dir); vale || err != nil {
			t.Fatal("un registro dañado pasó por bueno")
		}
	}
	for n := 0; n < len(bueno); n += 1 + n/7 {
		probar(bueno[:n])
	}
	probar(bueno[:len(bueno)-1])
	for i := 0; i < len(bueno); i += 1 + i/7 {
		malo := bytes.Clone(bueno)
		malo[i] ^= 1
		probar(malo)
	}
	if _, err := m.aplicarRegistro(context.Background(), idRegistro); err != nil {
		t.Fatal(err)
	}
	if hayRegistro(dir) || existe(filepath.Join(dir, "snap.file")) {
		t.Fatal("uno dañado se quita sin aplicar nada")
	}
}

// Con la suma bien pero tramos fuera de la memoria, o de un kling más nuevo.
func TestRegistroQueNoSeEntiende(t *testing.T) {
	m, dir, _ := maquinaConRegistro(t, false)
	ruta := filepath.Join(dir, registroVolcado)
	bueno, err := os.ReadFile(ruta)
	if err != nil {
		t.Fatal(err)
	}
	cambiar := func(de, a string) {
		t.Helper()
		if len(de) != len(a) || !bytes.Contains(bueno, []byte(de)) {
			t.Fatalf("%q no está en el registro", de)
		}
		b := bytes.Replace(bueno, []byte(de), []byte(a), 1)
		fin := len(b) - 4
		binary.LittleEndian.PutUint32(b[fin:], crc32.Checksum(b[:fin], tablaCRC32C()))
		if err := os.WriteFile(ruta, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cambiar(`"data":[[4096,8192]]`, `"data":[[4096,8193]]`)
	if vale, err := registroValido(dir); vale || err != nil {
		t.Error("faltan bytes para ese tramo")
	}
	cambiar(`"holes":[[8192,12288]]`, `"holes":[[8192,92288]]`)
	if vale, err := registroValido(dir); vale || err != nil {
		t.Error("un tramo se sale de la memoria")
	}
	cambiar(`{"schema":1,"id"`, `{"schema":9,"id"`)
	if _, err := m.aplicarRegistro(context.Background(), idRegistro); !esquema.EsMasNuevo(err) {
		t.Errorf("de un kling más nuevo: %v", err)
	}
	if !hayRegistro(dir) {
		t.Error("uno más nuevo no se toca")
	}
}

// Si el disco de la máquina siguió, esa memoria ya no es la suya.
func TestRegistroDeOtroDisco(t *testing.T) {
	m, dir, overlay := maquinaConRegistro(t, false)
	if err := os.WriteFile(overlay, []byte("DISCO"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(overlay, time.Time{}, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.aplicarRegistro(context.Background(), idRegistro); err != nil {
		t.Fatal(err)
	}
	if hayRegistro(dir) || existe(filepath.Join(dir, marcaOK)) {
		t.Fatal("se aplicó sobre un disco que cambió")
	}
}

// Un fallo al pasarlo no sella nada y conserva el registro: se puede repetir.
func TestAplicarRegistroQueFalla(t *testing.T) {
	m, dir, _ := maquinaConRegistro(t, true)
	acum := m.alm.acumuladoDiff(idRegistro)
	if err := os.Rename(acum, acum+".x"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.aplicarRegistro(context.Background(), idRegistro); !errors.Is(err, errVolcadoIncompleto) {
		t.Fatalf("sin el diferencial de antes: %v", err)
	}
	if err := os.Mkdir(acum, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := m.aplicarRegistro(context.Background(), idRegistro); err == nil {
		t.Fatal("el diferencial es un directorio")
	}
	if !hayRegistro(dir) || existe(filepath.Join(dir, marcaOK)) {
		t.Fatal("un fallo tiene que dejar el registro y no sellar")
	}
	if err := os.Remove(acum); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(acum+".x", acum); err != nil {
		t.Fatal(err)
	}
	m.aplicarRegistrosPendientes()
	if hayRegistro(dir) || !existe(filepath.Join(dir, marcaOK)) {
		t.Fatal("arreglada la causa, se pasa al arrancar")
	}
}

// Si el disco no confirma la escritura, el freeze falla y no queda registro.
func TestRegistroSinSincronizar(t *testing.T) {
	_, dir, overlay := maquinaConRegistro(t, false)
	previa := sincronizarRegistro
	t.Cleanup(func() { sincronizarRegistro = previa })
	sincronizarRegistro = func(*os.File) error { return syscall.EIO }
	f, err := os.Open(overlay)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := escribirRegistro(context.Background(), dir, cabeceraRegistro{ID: idRegistro}, f, f, overlay); !errors.Is(err, syscall.EIO) {
		t.Fatalf("err = %v", err)
	}
	if hayRegistro(dir) {
		t.Fatal("queda un registro que el disco no confirmó")
	}
}

// Un registro que no se puede leer, o de un kling más nuevo, puede ser la única
// copia de esa memoria: arrancar no lo borra.
func TestReconcileNoBorraElRegistroQueNoSabeLeer(t *testing.T) {
	for _, caso := range []struct {
		nombre string
		estado api.State
	}{{"mas nuevo", api.StateWarm}, {"no se lee", api.StateWarm}, {"no se lee", api.StateRunning}} {
		t.Run(caso.nombre+" "+string(caso.estado), func(t *testing.T) {
			m, dir, _ := maquinaConRegistro(t, false)
			m.bus = events.New()
			ahora := time.Now()
			mc := m.addForTest(idRegistro)
			m.mu.Lock()
			mc.State, mc.FrozenAt, mc.PID = caso.estado, &ahora, 0
			m.mu.Unlock()
			// El volcado del freeze anterior, que ya no vale.
			for _, f := range []string{"snap.file", "mem.file"} {
				if err := os.WriteFile(filepath.Join(dir, f), []byte("viejo"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := volcadoEnCurso(dir); err != nil {
				t.Fatal(err)
			}
			ruta := filepath.Join(dir, registroVolcado)
			if caso.nombre == "mas nuevo" {
				b, err := os.ReadFile(ruta)
				if err != nil {
					t.Fatal(err)
				}
				b = bytes.Replace(b, []byte(`{"schema":1,"id"`), []byte(`{"schema":9,"id"`), 1)
				fin := len(b) - 4
				binary.LittleEndian.PutUint32(b[fin:], crc32.Checksum(b[:fin], tablaCRC32C()))
				if err := os.WriteFile(ruta, b, 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := errors.Join(os.Remove(ruta), os.Mkdir(ruta, 0o700)); err != nil {
				t.Fatal(err) // un directorio no se puede leer, ni siendo root
			}
			m.reconcile()
			mc, ok := m.get(idRegistro)
			if !ok || mc.State != api.StateWarm {
				t.Errorf("quedó %+v", mc)
			}
			if !hayRegistro(dir) || !existe(filepath.Join(dir, "mem.file")) {
				t.Error("se borró el volcado")
			}
			if _, err := m.Thaw(context.Background(), idRegistro); err == nil || errors.Is(err, errVolcadoIncompleto) {
				t.Errorf("Thaw: %v", err)
			}
			if !hayRegistro(dir) {
				t.Error("Thaw borró el registro")
			}
		})
	}
}
