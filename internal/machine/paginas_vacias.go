package machine

// PÁGINAS VACÍAS DE UN DIFERENCIAL.
//
// Una página que el invitado escribió y luego devolvió (el globo, el aviso de
// páginas libres) sale en el diferencial a ceros. Donde el dorado también es un
// hueco, eso es "como en el dorado", que en un diferencial se dice con otro hueco
// (diff_volcado.go): el mismo contenido sin guardarlo. En un node que lleva un
// rato quieto son 14 de los 19 MiB.

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
)

// separarVacias parte ts en lo que hay que guardar y las páginas que sobran: a
// cero en in y hueco en base.
func separarVacias(ctx context.Context, in, base *os.File, ts []tramo) (datos, vacias []tramo, err error) {
	real, err := filepath.EvalSymlinks(base.Name())
	if err != nil || !huecosFiables(filepath.Dir(real)) {
		return ts, nil, nil
	}
	fi, err := in.Stat()
	if err != nil {
		return nil, nil, err
	}
	b := bufsTrozo.Get().(*bufTrozo)
	defer bufsTrozo.Put(b)
	buf := b[:]
	for _, t := range ts {
		for off := t.ini; off < t.fin; {
			ini, fin, err := siguientesDatosEstricto(base, off, t.fin)
			if err != nil {
				return nil, nil, err
			}
			// Donde base es un hueco, página a página.
			for off < min(ini, fi.Size()) {
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
				b := buf[:min(int64(len(buf)), ini-off, fi.Size()-off)]
				if _, err := io.ReadFull(io.NewSectionReader(in, off, int64(len(b))), b); err != nil {
					return nil, nil, err
				}
				for p := 0; p < len(b); p += paginaVolcado {
					pag := b[p:min(p+paginaVolcado, len(b))]
					n := tramo{off + int64(p), off + int64(p+len(pag))}
					if bytes.Equal(pag, paginaCeros) {
						vacias = anadirTramo(vacias, n)
					} else {
						datos = anadirTramo(datos, n)
					}
				}
				off += int64(len(b))
			}
			if fin > ini {
				datos = anadirTramo(datos, tramo{ini, fin})
			}
			off = max(ini, fin)
		}
	}
	return datos, vacias, nil
}

// anadirTramo añade n a ts, alargando el último si le sigue.
func anadirTramo(ts []tramo, n tramo) []tramo {
	if u := len(ts) - 1; u >= 0 && ts[u].fin == n.ini {
		ts[u].fin = n.fin
		return ts
	}
	return append(ts, n)
}

// escribirSinVacias es escribirTramos sin las páginas que sobran
// (separarVacias). Si dst tenía ahí algo de un volcado anterior, lo perfora, y
// lo hace antes de escribir: buscar datos en un fichero con páginas aún sin
// llevar a disco es mucho más lento, y los tramos no se tocan entre sí.
func escribirSinVacias(ctx context.Context, in, base *os.File, dst string, ts []tramo) error {
	datos, vacias, err := separarVacias(ctx, in, base, ts)
	if err != nil {
		return err
	}
	out, err := abrirPropio(dst, os.O_RDWR)
	if err != nil {
		return err
	}
	defer out.Close()
	for _, t := range vacias {
		if err := vaciar(out, t); err != nil {
			return err
		}
	}
	return escribirTramos(ctx, in, dst, datos)
}

// vaciar perfora t en f, si tiene algo.
func vaciar(f *os.File, t tramo) error {
	if ini, fin, err := siguientesDatosEstricto(f, t.ini, t.fin); err != nil {
		return err
	} else if ini >= fin {
		return nil
	}
	return perforarRango(f, t.ini, t.fin-t.ini)
}

// vaciarHuecosDe perfora en ruta lo que en diff, dentro de ts, es un hueco: las
// páginas que escribirSinVacias quitó.
func vaciarHuecosDe(diff *os.File, ruta string, ts []tramo) error {
	out, err := abrirPropio(ruta, os.O_RDWR)
	if err != nil {
		return err
	}
	defer out.Close()
	for _, t := range ts {
		for off := t.ini; off < t.fin; {
			ini, fin, err := siguientesDatosEstricto(diff, off, t.fin)
			if err != nil {
				return err
			}
			if ini > off {
				if err := vaciar(out, tramo{off, ini}); err != nil {
					return err
				}
			}
			off = max(ini, fin)
		}
	}
	return nil
}
