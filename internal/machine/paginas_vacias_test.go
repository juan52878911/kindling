package machine

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Una página a cero no se guarda si el dorado también está a cero ahí, y se
// guarda si no: su hueco devolvería lo del dorado.
func TestEscribirSinVacias(t *testing.T) {
	dir := t.TempDir()
	if !huecosFiables(dir) {
		t.Skip("aquí un hueco y una página a cero no se distinguen")
	}
	cero, ctx := make([]byte, pagina), context.Background()
	dorado, diff := filepath.Join(dir, "dorado"), filepath.Join(dir, "diff")
	acum, full := filepath.Join(dir, "acum"), filepath.Join(dir, "full")
	// Tramos de 16 páginas: APFS y ext4 con bloques grandes no perforan menos.
	const n = 16
	bloque := func(ps ...[]byte) (out [][]byte) {
		for _, p := range ps {
			for range n {
				out = append(out, p)
			}
		}
		return out
	}
	escribirPaginas(t, dorado, bloque(paginaDe('x'), nil, nil, nil, nil)...)
	escribirPaginas(t, diff, bloque(cero, cero, paginaDe('D'), cero, nil)...)
	escribirPaginas(t, acum, bloque(nil, nil, nil, paginaDe('v'), paginaDe('w'))...)
	escribirPaginas(t, full, bloque(paginaDe('x'), nil, nil, paginaDe('v'), paginaDe('w'))...)

	in, base := abrirPrueba(t, diff), abrirPrueba(t, dorado)
	ts, err := tramosDe(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := escribirSinVacias(ctx, in, base, acum, ts); err != nil {
		t.Fatal(err)
	}
	quiero := func(ruta string, ps ...[]byte) {
		t.Helper()
		b, err := os.ReadFile(ruta)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(b, bytes.Join(bloque(ps...), nil)) {
			t.Errorf("%s no es lo esperado", filepath.Base(ruta))
		}
	}
	quiero(acum, cero, cero, paginaDe('D'), cero, paginaDe('w'))
	if d := tramosConDatos(acum); len(d) != 3 || d[0] != (tramo{0, n * pagina}) ||
		d[1] != (tramo{2 * n * pagina, 3 * n * pagina}) || d[2] != (tramo{4 * n * pagina, 5 * n * pagina}) {
		t.Errorf("el acumulado guarda %v", d)
	}

	// La memoria del siguiente thaw, puesta al día desde el acumulado: donde se
	// quitó una página no puede quedar lo de antes.
	ac := abrirPrueba(t, acum)
	if err := escribirTramos(ctx, ac, full, ts); err != nil {
		t.Fatal(err)
	}
	if err := vaciarHuecosDe(ac, full, ts); err != nil {
		t.Fatal(err)
	}
	quiero(full, cero, cero, paginaDe('D'), cero, paginaDe('w'))

	// Y si no se puede perforar, es un error, no un volcado con lo de antes.
	escribirPaginas(t, acum, bloque(nil, nil, nil, paginaDe('v'), nil)...)
	antes := perforarRango
	defer func() { perforarRango = antes }()
	perforarRango = func(*os.File, int64, int64) error { return os.ErrPermission }
	if err := escribirSinVacias(ctx, in, base, acum, ts); err == nil {
		t.Error("sin poder perforar no dio error")
	}
}

func abrirPrueba(t *testing.T, ruta string) *os.File {
	t.Helper()
	f, err := os.Open(ruta)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}
