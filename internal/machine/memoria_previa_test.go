package machine

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/juan52878911/kindling/internal/digest"
	"github.com/juan52878911/kindling/internal/events"
	"github.com/juan52878911/kindling/pkg/api"
)

// Lo que cambió va encima del volcado previo, una página que el invitado puso a
// cero sale a cero y el previo no se toca.
func TestArmarMemoria(t *testing.T) {
	dir := t.TempDir()
	if !huecosFiables(dir) {
		t.Skip("el sistema de ficheros no distingue huecos")
	}
	base, mem := filepath.Join(dir, "base"), filepath.Join(dir, "mem.file")
	A, B, C, E, cero := paginaDe('A'), paginaDe('B'), paginaDe('C'), paginaDe('E'), make([]byte, pagina)
	escribirPaginas(t, base, A, B, C, nil)
	if err := os.Link(base, filepath.Join(dir, "jail")); err != nil { // los jails la enlazan
		t.Fatal(err)
	}
	escribirPaginas(t, mem, nil, E, cero, B)
	if err := os.Chmod(mem, 0o600); err != nil {
		t.Fatal(err)
	}
	armar := func(vivos []tramo) error {
		previa, err := os.Open(base)
		if err != nil {
			t.Fatal(err)
		}
		defer previa.Close()
		diff := filepath.Join(dir, memDiff)
		if err := os.Rename(mem, diff); err != nil {
			t.Fatal(err)
		}
		return armarMemoria(context.Background(), previa, vivos, diff, mem)
	}
	if err := armar(todoElFichero); err != nil {
		t.Fatal(err)
	}
	for i, q := range [][]byte{A, E, cero, B} {
		if !bytes.Equal(leerPaginas(t, mem, 4)[i], q) {
			t.Errorf("página %d mal armada", i)
		}
	}
	for i, q := range [][]byte{A, B, C, cero} {
		if !bytes.Equal(leerPaginas(t, base, 4)[i], q) {
			t.Errorf("la página %d de la base cambió", i)
		}
	}
	if existe(filepath.Join(dir, memDiff)) {
		t.Error("el diferencial tenía que borrarse")
	}
	if fi, _ := os.Stat(mem); fi.Mode().Perm() != 0o600 {
		t.Errorf("permisos %v, quería los del volcado", fi.Mode().Perm())
	}

	// Lo que el invitado devolvió no sale del volcado previo.
	if err := os.Remove(mem); err != nil {
		t.Fatal(err)
	}
	escribirPaginas(t, mem, nil, nil, nil, nil)
	if err := armar([]tramo{{0, pagina}, {2 * pagina, 1 << 40}}); err != nil {
		t.Fatal(err)
	}
	for i, q := range [][]byte{A, cero, C, cero} {
		if !bytes.Equal(leerPaginas(t, mem, 4)[i], q) {
			t.Errorf("con la página 1 devuelta, la %d está mal", i)
		}
	}

	// Si no se puede acabar, no queda nada a medias.
	escribirPaginas(t, filepath.Join(dir, memDiff), A)
	ctx, cancelar := context.WithCancel(context.Background())
	cancelar()
	if err := armarMemoria(ctx, nil, todoElFichero, filepath.Join(dir, memDiff), filepath.Join(dir, "nueva")); err == nil {
		t.Error("cancelada tenía que fallar")
	}
	if existe(filepath.Join(dir, memDiff)) || existe(filepath.Join(dir, "nueva")) {
		t.Error("quedaron restos tras el fallo")
	}
}

// Guardar una copia vuelca solo lo que cambió y deja un dorado completo; si el
// VMM no puede, la vuelca entera. En los dos casos se olvida la base.
func TestCommitDeUnaCopia(t *testing.T) {
	if !congelarEnDiff() {
		t.Skip("en esta plataforma las copias no se vuelcan en diferencial")
	}
	A, B, C, D := paginaDe('A'), paginaDe('B'), paginaDe('C'), paginaDe('D')
	for _, falla := range []bool{false, true} {
		m := newTestManager(t)
		id := newID()
		falso, muerto := plantillaParaCommit(t, m, id)
		if !huecosFiables(m.root) {
			t.Skip("el sistema de ficheros no distingue huecos")
		}
		base := filepath.Join(m.root, "dorado.mem")
		escribirPaginas(t, base, A, B, C)
		m.mu.Lock()
		m.byID[id].DiffBase = base
		pid := m.byID[id].PID
		m.mu.Unlock()
		m.apuntarMemoriaCargada(id, pid, m.mirarMemoria(id, base))
		if falla {
			falso.fallar(http.MethodPut, "/snapshot/create", http.StatusBadRequest, "no diff")
		}
		falso.enGancho(func(metodo, ruta string) {
			if metodo != http.MethodPut || ruta != "/snapshot/create" {
				return
			}
			n := len(falso.llamadasA(metodo, ruta))
			if falla && n == 1 {
				falso.dejarDeFallar(metodo, ruta)
				return
			}
			_ = os.WriteFile(filepath.Join(m.snapDir("dorado"), "snap.file"), []byte("snap"), 0o644)
			if falla {
				escribirPaginas(t, filepath.Join(m.snapDir("dorado"), "mem.file"), A, D, C)
			} else {
				escribirPaginas(t, filepath.Join(m.snapDir("dorado"), "mem.file"), nil, D, nil)
			}
		})
		if _, err := m.Commit(context.Background(), id, "dorado", false); err != nil {
			t.Fatalf("falla=%v: %v", falla, err)
		}
		comprobarReanudada(t, m, falso, id, muerto)
		ll := falso.llamadasA(http.MethodPut, "/snapshot/create")
		if !strings.Contains(string(ll[0].Cuerpo), `"Diff"`) {
			t.Errorf("falla=%v: primero se pidió %s", falla, ll[0].Cuerpo)
		}
		if falla && (len(ll) != 2 || !strings.Contains(string(ll[1].Cuerpo), `"Full"`)) {
			t.Errorf("sin diferencial tenía que volcarse entera: %d volcados", len(ll))
		}
		for i, q := range [][]byte{A, D, C} {
			if !bytes.Equal(leerPaginas(t, filepath.Join(m.snapDir("dorado"), "mem.file"), 3)[i], q) {
				t.Errorf("falla=%v: página %d del dorado mal", falla, i)
			}
		}
		if vivaDe(t, m, id).DiffBase != "" {
			t.Errorf("falla=%v: el mapa de sucias empezó de cero y la copia sigue con base", falla)
		}
	}
}

// El digest del dorado de una copia sale de las hojas del suyo: es el de su
// fichero, y si el de partida se estropeó en el disco sin que nadie lo viera,
// el nuevo no lo da por bueno.
func TestCommitDeUnaCopiaReutilizaHojas(t *testing.T) {
	if !congelarEnDiff() {
		t.Skip("en esta plataforma las copias no se vuelcan en diferencial")
	}
	const porHoja = 64 << 10 / pagina
	for _, roto := range []bool{false, true} {
		m := newTestManager(t)
		id := newID()
		falso, _ := plantillaParaCommit(t, m, id)
		if !huecosFiables(m.root) {
			t.Skip("el sistema de ficheros no distingue huecos")
		}
		paginas := make([][]byte, 4*porHoja)
		paginas[0], paginas[porHoja], paginas[3*porHoja] = paginaDe('A'), paginaDe('B'), paginaDe('C')
		base := filepath.Join(m.root, "dorado.mem")
		escribirPaginas(t, base, paginas...)
		hojas, err := paseUnico(context.Background(), base, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		m.hojasMem.apuntar(hojas.Digest(), hojas)
		c := m.mirarMemoria(id, base)
		c.digest = hojas.Digest()
		m.mu.Lock()
		m.byID[id].DiffBase = base
		pid := m.byID[id].PID
		m.mu.Unlock()
		m.apuntarMemoriaCargada(id, pid, c)
		if roto {
			f, err := os.OpenFile(base, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.WriteAt([]byte("!"), 3*porHoja*pagina)
			f.Close()
			// Como un disco que se corrompe: el fichero no consta cambiado.
			if err = errors.Join(err, os.Chtimes(base, time.Time{}, c.fi.ModTime())); err != nil {
				t.Fatal(err)
			}
		}
		falso.enGancho(func(metodo, ruta string) {
			if metodo != http.MethodPut || ruta != "/snapshot/create" {
				return
			}
			diff := make([][]byte, 4*porHoja)
			diff[porHoja+1] = paginaDe('D')
			_ = os.WriteFile(filepath.Join(m.snapDir("dorado"), "snap.file"), []byte("snap"), 0o644)
			escribirPaginas(t, filepath.Join(m.snapDir("dorado"), "mem.file"), diff...)
		})
		snap, err := m.Commit(context.Background(), id, "dorado", false)
		if err != nil {
			t.Fatal(err)
		}
		mem := filepath.Join(m.snapDir("dorado"), "mem.file")
		if _, ok, err := digest.Matches(mem, snap.MemDigest); err != nil || ok == roto {
			t.Errorf("roto=%v: el digest casa = %v, %v", roto, ok, err)
		}
		if m.hojasMem.de(snap.MemDigest) == nil {
			t.Error("las hojas del dorado nuevo no quedaron apuntadas")
		}
	}
}

func TestCambiosDesde(t *testing.T) {
	dir := t.TempDir()
	if !huecosFiables(dir) {
		t.Skip("el sistema de ficheros no distingue huecos")
	}
	diff := filepath.Join(dir, memDiff)
	escribirPaginas(t, diff, nil, paginaDe('A'), nil, nil)
	got := cambiosDesde(diff, []tramo{{0, 2 * pagina}, {3 * pagina, math.MaxInt64}})
	want := []digest.Range{{From: pagina, To: 2 * pagina}, {From: 2 * pagina, To: 3 * pagina}, {From: math.MaxInt64, To: math.MaxInt64}}
	if !slices.Equal(got, want) {
		t.Errorf("cambiosDesde = %v, quería %v", got, want)
	}
	if got := cambiosDesde(filepath.Join(dir, "no-esta"), todoElFichero); got != nil {
		t.Errorf("sin diferencial que leer dio %v, quería nil", got)
	}
}

// hojasMem no crece sin fin: se van las más viejas.
func TestHojasMemTope(t *testing.T) {
	p := filepath.Join(t.TempDir(), "mem")
	var h hojasMem
	var primero string
	for i := range 6 { // 1 MiB de hashes cada uno
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte{byte(i + 1)}); err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(hojasMemMax / 4 / 32 * 64 << 10); err != nil {
			t.Fatal(err)
		}
		l, err := digest.TreeFile(f, nil, nil, nil)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			primero = l.Digest()
		}
		h.apuntar(l.Digest(), l)
		h.apuntar(l.Digest(), l) // repetido: no cuenta dos veces
		if h.de(l.Digest()) == nil {
			t.Fatal("el último tiene que estar")
		}
	}
	if h.tam != hojasMemMax || len(h.por) != 4 || len(h.ord) != 4 || h.de(primero) != nil {
		t.Errorf("tam %d, %d entradas, el primero sigue: %v", h.tam, len(h.por), h.de(primero) != nil)
	}
}

// El freeze de una máquina que despertó de su propio volcado: vuelca lo
// escrito y deja un mem.file completo, sin base; si el VMM no puede, entero.
func TestFreezeDesdeSuPropioVolcado(t *testing.T) {
	if !congelarEnDiff() {
		t.Skip("en esta plataforma no hay volcados en diferencial")
	}
	A, B, C, D := paginaDe('A'), paginaDe('B'), paginaDe('C'), paginaDe('D')
	for _, caso := range []string{"diferencial", "falla", "otro VMM", "otro fichero", "el mismo inodo con otra cosa", "no se puede armar"} {
		t.Run(caso, func(t *testing.T) {
			m := newTestManager(t)
			m.bus = events.New()
			t.Setenv("KLING_MIN_FREE_DISK_MIB", "0")
			id := newID()
			dir := m.dir(id)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if !huecosFiables(dir) {
				t.Skip("el sistema de ficheros no distingue huecos")
			}
			mem := filepath.Join(dir, "mem.file")
			escribirPaginas(t, mem, A, B, C)
			falso := nuevoFcFalso(t)
			vmm := exec.Command("sleep", "60")
			if err := vmm.Start(); err != nil {
				t.Fatal(err)
			}
			go func() { _ = vmm.Wait() }()
			t.Cleanup(func() { _ = vmm.Process.Kill() })
			mc := m.addForTest(id)
			m.mu.Lock()
			mc.MemMiB = 1
			m.socket[id] = falso.Sock
			mc.PID = vmm.Process.Pid
			pid := mc.PID
			m.mu.Unlock()
			m.apuntarMemoriaCargada(id, pid, m.mirarMemoria(id, mem))
			quiere := "Diff"
			switch caso {
			case "falla":
				quiere = "Diff Full"
				falso.fallar(http.MethodPut, "/snapshot/create", http.StatusBadRequest, "no diff")
			case "otro VMM":
				quiere = "Full"
				m.apuntarMemoriaCargada(id, pid+1, m.mirarMemoria(id, mem))
			case "otro fichero":
				quiere = "Full"
				if err := os.Rename(mem, mem+".viejo"); err != nil {
					t.Fatal(err)
				}
				escribirPaginas(t, mem, D, D, D)
			case "el mismo inodo con otra cosa":
				quiere = "Full"
				if err := os.WriteFile(mem, bytes.Repeat(D, 3), 0o644); err != nil {
					t.Fatal(err)
				}
			case "no se puede armar":
				quiere = "Diff Full"
			}
			falso.enGancho(func(metodo, ruta string) {
				if metodo != http.MethodPut || ruta != "/snapshot/create" {
					return
				}
				ll := falso.llamadasA(metodo, ruta)
				if caso == "falla" && len(ll) == 1 {
					falso.dejarDeFallar(metodo, ruta)
					return
				}
				_ = os.WriteFile(filepath.Join(dir, "snap.file"), []byte("snap"), 0o644)
				nombre := "mem.file"
				if quiere != "Full" {
					nombre = memDiff
				}
				if caso == "no se puede armar" {
					if len(ll) == 1 {
						_ = os.Symlink("/dev/full", filepath.Join(dir, memDiff))
						return
					}
					nombre = "mem.file"
				}
				if quiere == "Diff" {
					escribirPaginas(t, filepath.Join(dir, nombre), nil, D, nil)
				} else {
					escribirPaginas(t, filepath.Join(dir, nombre), A, D, C)
				}
			})
			if caso == "no se puede armar" {
				// Ese freeze falla y la máquina sigue; el siguiente no se fía
				// del mapa de sucias, que ya empezó de cero.
				if _, err := m.Freeze(context.Background(), id); err == nil {
					t.Fatal("congeló sin volcado")
				}
				if st := vivaDe(t, m, id).State; st != api.StateRunning {
					t.Fatalf("tras el fallo quedó %s", st)
				}
			}
			if _, err := m.Freeze(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			if got := tiposDeVolcado(falso); got != quiere {
				t.Errorf("volcados %q, quería %q", got, quiere)
			}
			for i, q := range [][]byte{A, D, C} {
				if !bytes.Equal(leerPaginas(t, mem, 3)[i], q) {
					t.Errorf("página %d del volcado mal", i)
				}
			}
			if leerSello(dir).DiffBase != "" || vivaDe(t, m, id).DiffBase != "" {
				t.Error("el volcado es completo: no lleva base")
			}
			for _, resto := range []string{memDiff, memFull} {
				if existe(filepath.Join(dir, resto)) {
					t.Errorf("quedó %s", resto)
				}
			}
			if _, ok := m.memoriaCargada.Load(id); ok {
				t.Error("el mapa de sucias empezó de cero y sigue apuntado el volcado de antes")
			}
		})
	}
}
