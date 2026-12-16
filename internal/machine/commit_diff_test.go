package machine

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Las capas se aplican de abajo arriba, una página que el invitado puso a cero
// sale a cero y la base no se toca.
func TestArmarMemoria(t *testing.T) {
	dir := t.TempDir()
	if !huecosFiables(dir) {
		t.Skip("el sistema de ficheros no distingue huecos")
	}
	base, acum, mem := filepath.Join(dir, "base"), filepath.Join(dir, "acum"), filepath.Join(dir, "mem.file")
	A, B, C, D, E, cero := paginaDe('A'), paginaDe('B'), paginaDe('C'), paginaDe('D'), paginaDe('E'), make([]byte, pagina)
	escribirPaginas(t, base, A, B, C, nil)
	if err := os.Link(base, filepath.Join(dir, "jail")); err != nil { // los jails la enlazan
		t.Fatal(err)
	}
	escribirPaginas(t, acum, nil, D, cero, nil)
	escribirPaginas(t, mem, nil, E, nil, B)
	if err := os.Chmod(mem, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := armarMemoria(context.Background(), []string{base, acum}, []tramo{{0, 4 * int64(pagina)}}, mem); err != nil {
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

	// Lo que el invitado devolvió no sale de las capas.
	if err := os.Remove(mem); err != nil {
		t.Fatal(err)
	}
	escribirPaginas(t, mem, nil, nil, nil, nil)
	if err := armarMemoria(context.Background(), []string{base}, []tramo{{0, pagina}, {2 * pagina, 1 << 40}}, mem); err != nil {
		t.Fatal(err)
	}
	for i, q := range [][]byte{A, cero, C, cero} {
		if !bytes.Equal(leerPaginas(t, mem, 4)[i], q) {
			t.Errorf("con la página 1 devuelta, la %d está mal", i)
		}
	}

	// Sin la base no hay nada que armar, y no queda el diferencial suelto.
	escribirPaginas(t, mem, A)
	if err := armarMemoria(context.Background(), []string{filepath.Join(dir, "no")}, nil, mem); err == nil {
		t.Error("sin base tenía que fallar")
	}
	if existe(filepath.Join(dir, memDiff)) {
		t.Error("el diferencial quedó tras el fallo")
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
		m.mu.Unlock()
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
