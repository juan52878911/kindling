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

// escribirSinVacias es escribirTramos sin las páginas a cero de ts que en base
// son un hueco. Si dst tenía ahí algo de un volcado anterior, lo perfora.
func escribirSinVacias(ctx context.Context, in, base *os.File, dst string, ts []tramo) error {
	real, err := filepath.EvalSymlinks(base.Name())
	if err != nil || !huecosFiables(filepath.Dir(real)) {
		return escribirTramos(ctx, in, dst, ts)
	}
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	// Donde base tiene datos, tal cual. Donde es un hueco, página a página.
	var llenos, huecos []tramo
	for _, t := range ts {
		for off := t.ini; off < t.fin; {
			ini, fin, err := siguientesDatosEstricto(base, off, t.fin)
			if err != nil {
				return err
			}
			if ini > off {
				huecos = append(huecos, tramo{off, ini})
			}
			if fin > ini {
				llenos = append(llenos, tramo{ini, fin})
			}
			off = max(ini, fin)
		}
	}
	if err := escribirTramos(ctx, in, dst, llenos); err != nil {
		return err
	}
	out, err := abrirPropio(dst, os.O_RDWR)
	if err != nil {
		return err
	}
	defer out.Close()
	buf := make([]byte, 1<<20)
	for _, t := range huecos {
		for off := t.ini; off < min(t.fin, fi.Size()); {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := in.ReadAt(buf[:min(int64(len(buf)), t.fin-off)], off)
			if n == 0 {
				if err == io.EOF {
					break
				}
				return err
			}
			if err := escribirLlenas(out, buf[:n], off); err != nil {
				return err
			}
			off += int64(n)
		}
	}
	return nil
}

// escribirLlenas escribe b en off de out, menos sus páginas a cero, que deja
// como huecos.
func escribirLlenas(out *os.File, b []byte, off int64) error {
	vacia := func(p int) bool {
		return p+paginaVolcado <= len(b) && bytes.Equal(b[p:p+paginaVolcado], paginaCeros)
	}
	for p := 0; p < len(b); {
		ini, cero := p, vacia(p)
		for p < len(b) && vacia(p) == cero {
			p += paginaVolcado
		}
		p = min(p, len(b))
		var err error
		if cero {
			err = vaciar(out, tramo{off + int64(ini), off + int64(p)})
		} else {
			_, err = out.WriteAt(b[ini:p], off+int64(ini))
		}
		if err != nil {
			return err
		}
	}
	return nil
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
