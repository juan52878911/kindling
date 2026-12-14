// Package lz4 comprime y descomprime bloques en el formato de bloque de LZ4
// (sin el formato de marco), sin dependencias fuera de la biblioteca
// estándar.
//
// El compresor es el voraz de siempre: una tabla de 2^14 entradas con la
// última posición de cada secuencia de 4 bytes y ventana de 64 KiB. Da algo
// menos que lz4 -1 y basta para los volcados de memoria, donde lo que cuenta
// es descomprimir rápido.
//
// El descompresor no confía en la entrada: cada longitud y cada
// desplazamiento se comprueban antes de usarlos, y una entrada mala da
// ErrCorrupto, nunca un pánico ni escribir fuera de dst. No detecta por sí
// solo un bloque alterado que siga siendo válido: eso lo hace quien guarda
// la suma de cada bloque.
package lz4

import (
	"encoding/binary"
	"errors"
	"math/bits"
)

const (
	minMatch  = 4
	lastLits  = 5  // los últimos 5 bytes van siempre como literales
	mfLimit   = 12 // ningún match empieza en los últimos 12 bytes
	hashLog   = 14
	maxOffset = 65535
)

// ErrCorrupto: el bloque no es LZ4 válido o no cabe en el destino.
var ErrCorrupto = errors.New("lz4: bloque corrupto")

// Tabla es el estado del compresor. Reutilizarla entre bloques ahorra ponerla
// a cero en la pila: Compress la limpia al empezar.
type Tabla [1 << hashLog]int32

// CompressBound es lo más que puede ocupar comprimido un bloque de n bytes.
func CompressBound(n int) int { return n + n/255 + 16 }

// Compress añade a dst el bloque comprimido de src y devuelve el resultado.
func Compress(dst, src []byte, t *Tabla) []byte {
	clear(t[:])
	n := len(src)
	anchor := 0
	if n > mfLimit {
		limite := n - mfLimit
		for i := 0; i < limite; {
			seq := binary.LittleEndian.Uint32(src[i:])
			h := (seq * 2654435761) >> (32 - hashLog)
			ref := int(t[h]) - 1
			t[h] = int32(i + 1)
			if ref < 0 || i-ref > maxOffset || binary.LittleEndian.Uint32(src[ref:]) != seq {
				// Saltos más largos cuanto más tiempo sin encontrar nada, como
				// la aceleración de lz4: lo incompresible pasa rápido.
				i += 1 + (i-anchor)>>6
				continue
			}
			for i > anchor && ref > 0 && src[i-1] == src[ref-1] {
				i--
				ref--
			}
			fin := i + minMatch + igualesDesde(src, ref+minMatch, i+minMatch, n-lastLits)
			dst = emitir(dst, src[anchor:i], i-ref, fin-i)
			i = fin
			anchor = fin
		}
	}
	return emitirLiterales(dst, src[anchor:])
}

// igualesDesde cuenta cuántos bytes coinciden entre src[r:] y src[p:] sin
// pasar de tope (en p).
func igualesDesde(src []byte, r, p, tope int) int {
	ini := p
	for p+8 <= tope {
		x := binary.LittleEndian.Uint64(src[p:]) ^ binary.LittleEndian.Uint64(src[r:])
		if x != 0 {
			return p - ini + bits.TrailingZeros64(x)>>3
		}
		p += 8
		r += 8
	}
	for p < tope && src[p] == src[r] {
		p++
		r++
	}
	return p - ini
}

func emitir(dst, lit []byte, off, mlen int) []byte {
	ll, ml := len(lit), mlen-minMatch
	dst = append(dst, byte(min(ll, 15))<<4|byte(min(ml, 15)))
	if ll >= 15 {
		dst = largo(dst, ll-15)
	}
	dst = append(dst, lit...)
	dst = append(dst, byte(off), byte(off>>8))
	if ml >= 15 {
		dst = largo(dst, ml-15)
	}
	return dst
}

func emitirLiterales(dst, lit []byte) []byte {
	ll := len(lit)
	dst = append(dst, byte(min(ll, 15))<<4)
	if ll >= 15 {
		dst = largo(dst, ll-15)
	}
	return append(dst, lit...)
}

func largo(dst []byte, n int) []byte {
	for n >= 255 {
		dst = append(dst, 255)
		n -= 255
	}
	return append(dst, byte(n))
}

// Decompress descomprime src en dst, que tiene que medir exactamente lo que
// medía el bloque original: un bloque que no lo llena o que se pasa es
// ErrCorrupto.
func Decompress(dst, src []byte) error {
	si, di := 0, 0
	for {
		if si >= len(src) {
			return ErrCorrupto
		}
		tok := src[si]
		si++
		ll := int(tok >> 4)
		if ll == 15 {
			var ok bool
			if ll, si, ok = leerLargo(src, si, ll); !ok {
				return ErrCorrupto
			}
		}
		if ll > len(src)-si || ll > len(dst)-di {
			return ErrCorrupto
		}
		if ll <= 16 && len(src)-si >= 16 && len(dst)-di >= 16 {
			// Camino rápido: 16 bytes de una vez. Lo que sobra cae en dst más
			// allá de di, que todavía no está escrito y se pisará después.
			binary.LittleEndian.PutUint64(dst[di:], binary.LittleEndian.Uint64(src[si:]))
			binary.LittleEndian.PutUint64(dst[di+8:], binary.LittleEndian.Uint64(src[si+8:]))
		} else {
			copy(dst[di:], src[si:si+ll])
		}
		si += ll
		di += ll
		if si == len(src) {
			if di != len(dst) {
				return ErrCorrupto
			}
			return nil
		}
		if len(src)-si < 2 {
			return ErrCorrupto
		}
		off := int(src[si]) | int(src[si+1])<<8
		si += 2
		if off == 0 || off > di {
			return ErrCorrupto
		}
		ml := int(tok & 15)
		if ml == 15 {
			var ok bool
			if ml, si, ok = leerLargo(src, si, ml); !ok {
				return ErrCorrupto
			}
		}
		ml += minMatch
		if ml > len(dst)-di {
			return ErrCorrupto
		}
		fin := di + ml
		m := di - off
		if off >= 8 && len(dst)-fin >= 8 {
			// De 8 en 8: con off >= 8 cada palabra que se lee ya está escrita.
			// Lo que se pasa de fin (menos de 8 bytes) se pisará después.
			for k := 0; k < ml; k += 8 {
				binary.LittleEndian.PutUint64(dst[di+k:], binary.LittleEndian.Uint64(dst[m+k:]))
			}
		} else {
			// Con solape (off < ml) cada copy dobla lo copiado: dst[m:k] ya
			// está escrito y no pisa dst[k:fin].
			for k := di; k < fin; {
				k += copy(dst[k:fin], dst[m:k])
			}
		}
		di = fin
	}
}

func leerLargo(src []byte, si, n int) (int, int, bool) {
	for {
		if si >= len(src) {
			return 0, 0, false
		}
		b := src[si]
		si++
		n += int(b)
		if b != 255 {
			return n, si, true
		}
	}
}
