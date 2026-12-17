package digest

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
)

// TREE: el digest del overlay de un dorado. sha256 de un fichero es
// secuencial (cada bloque depende del anterior), así que no se reparte entre
// núcleos, y los ceros de un hueco se hashean igual que los datos: el overlay
// son 512 MiB nominales y se leían enteros en cada commit (1,3 s de 2,2 en el
// lab, una CPU sin SHA-NI).
//
// Tree parte el fichero en hojas de 64 KiB, hace el sha256 de cada una en
// paralelo y el sha256 de la lista. Una hoja que el sistema de ficheros dice
// que es toda hueco (SEEK_DATA) no se lee, y una leída a ceros no se hashea: su
// hash es el de 64 KiB de ceros. Sigue siendo sha256 de punta a punta; cambia
// la forma, y por eso lleva el prefijo y va en otro campo del meta
// (api.Snapshot.RootfsDigest), no en el de un sha256 plano.
//
// Las hojas eran de 4 MiB (Tree4M). Los datos de un volcado de memoria están
// tan repartidos que con ese tamaño se hasheaban los ceros de alrededor, y un
// cambio de 3 MiB en páginas sueltas obligaba a rehacerlas casi todas.

// TreePrefix va delante del hex: dice el algoritmo, para poder cambiarlo.
const TreePrefix = "sha256-tree-64k:"

const treePrefix4M = "sha256-tree-4m:"

// formato es una forma de partir el fichero. lectura es cuánto se lee de una
// vez como mucho: una hoja, o varias seguidas.
type formato struct {
	prefijo       string
	hoja, lectura int64
	ceros         func() [32]byte
}

func formatoDe(prefijo string, hoja, lectura int64) formato {
	return formato{prefijo, hoja, lectura, sync.OnceValue(func() [32]byte {
		return sha256.Sum256(make([]byte, hoja))
	})}
}

var (
	tree64K = formatoDe(TreePrefix, 64<<10, 1<<20)
	tree4M  = formatoDe(treePrefix4M, 4<<20, 4<<20)
)

// Leaves son los hashes de las hojas de un fichero: con ellos, el digest de
// otro que solo cambia en parte no tiene que leer lo que sigue igual.
type Leaves struct {
	fm    formato
	tam   int64
	sumas [][32]byte
}

// Range es [From, To) de un fichero.
type Range struct{ From, To int64 }

// Size es lo que ocupan en memoria.
func (l *Leaves) Size() int64 { return int64(len(l.sumas)) * sha256.Size }

// Digest es el digest en árbol, con su prefijo.
func (l *Leaves) Digest() string {
	top := sha256.New()
	top.Write([]byte("kindling " + l.fm.prefijo + "\n"))
	var sz [8]byte
	binary.BigEndian.PutUint64(sz[:], uint64(l.tam))
	top.Write(sz[:])
	for i := range l.sumas {
		top.Write(l.sumas[i][:])
	}
	return l.fm.prefijo + hex.EncodeToString(top.Sum(nil))
}

// Tree devuelve el digest en árbol de path, con TreePrefix.
func Tree(path string) (string, error) { return treeDe(path, tree64K) }

// Tree4M es el de hojas de 4 MiB, el de las imágenes: sus digests se comparan
// con los que ya llevan los dorados, y un disco lleno no gana nada con hojas
// más pequeñas.
func Tree4M(path string) (string, error) { return treeDe(path, tree4M) }

func treeDe(path string, fm formato) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	l, err := hojas(f, fm, nil, nil, nil)
	if err != nil {
		return "", err
	}
	return l.Digest(), nil
}

// TreeFile son las hojas de Tree sobre un fichero ya abierto.
//
// Con alLeer, lo que se lee se le pasa (su desplazamiento y su contenido) antes
// de hashearlo: es lo que deja al commit perforar las páginas a cero del
// volcado en el mismo pase en que lo hashea (C9-02), en vez de releerlo dos
// veces. El hash sale de lo leído, no de lo que quede en el fichero después:
// alLeer no debe cambiar el contenido (perforar ceros no lo cambia) ni b, que
// se reutiliza. Puede llamarse a la vez desde varios hilos, con trozos
// distintos. Un error de alLeer corta el digest y es el que se devuelve. Las
// hojas que el sistema de ficheros ya dice que son hueco no se leen ni se le
// pasan.
//
// Con previas, f es una copia de aquel fichero salvo en cambios: de lo demás se
// toman sus hashes, sin leerlo. Si no fuera verdad, el digest no casaría con el
// fichero y la siguiente comprobación lo daría por corrupto.
func TreeFile(f *os.File, alLeer func(off int64, b []byte) error, previas *Leaves, cambios []Range) (*Leaves, error) {
	return hojas(f, tree64K, alLeer, previas, cambios)
}

func hojas(f *os.File, fm formato, alLeer func(off int64, b []byte) error, previas *Leaves, cambios []Range) (*Leaves, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := fi.Size()
	n := int((size + fm.hoja - 1) / fm.hoja)
	out := &Leaves{fm, size, make([][32]byte, n)}
	// leer dice qué hojas hay que leer; lo demás se pone aquí.
	leer := hojasConDatos(f, size, n, fm.hoja)
	if leer == nil {
		leer = make([]bool, n)
		for i := range leer {
			leer[i] = true
		}
	}
	if resto := size % fm.hoja; resto != 0 {
		leer[n-1] = true // la última, a medias, no es una hoja de ceros
	}
	var tocadas []bool
	if previas != nil && previas.fm.prefijo == fm.prefijo && previas.tam == size {
		tocadas = make([]bool, n)
		for _, r := range cambios {
			for i := max(r.From, 0) / fm.hoja; i < int64(n) && i*fm.hoja < r.To; i++ {
				tocadas[i] = true
			}
		}
	}
	for i := range leer {
		switch {
		case !leer[i]:
			out.sumas[i] = fm.ceros()
		case tocadas != nil && !tocadas[i]:
			out.sumas[i] = previas.sumas[i]
			leer[i] = false
		}
	}

	work := make(chan Range)
	errs := make(chan error, 1)
	var wg sync.WaitGroup
	for w := 0; w < min(runtime.GOMAXPROCS(0), 8, max(n, 1)); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var buf []byte
			for r := range work {
				if buf == nil {
					buf = make([]byte, fm.lectura)
				}
				b := buf[:r.To-r.From]
				_, err := f.ReadAt(b, r.From)
				if err == nil && alLeer != nil {
					err = alLeer(r.From, b)
				}
				if err != nil {
					select {
					case errs <- err:
					default:
					}
					continue
				}
				for off := r.From; off < r.To; off += fm.hoja {
					hoja := b[off-r.From : min(off+fm.hoja, r.To)-r.From]
					if int64(len(hoja)) == fm.hoja && todoCeros(hoja) {
						out.sumas[off/fm.hoja] = fm.ceros()
					} else {
						out.sumas[off/fm.hoja] = sha256.Sum256(hoja)
					}
				}
			}
		}()
	}
	for i := 0; i < n; {
		if !leer[i] {
			i++
			continue
		}
		j := i + 1
		for j < n && leer[j] && int64(j-i) < fm.lectura/fm.hoja {
			j++
		}
		work <- Range{int64(i) * fm.hoja, min(int64(j)*fm.hoja, size)}
		i = j
	}
	close(work)
	wg.Wait()
	select {
	case err := <-errs:
		return nil, err
	default:
	}
	return out, nil
}

var paginaCeros [4096]byte

func todoCeros(b []byte) bool {
	for len(b) > 0 {
		n := min(len(b), len(paginaCeros))
		if !bytes.Equal(b[:n], paginaCeros[:n]) {
			return false
		}
		b = b[n:]
	}
	return true
}

// hojasConDatos dice qué hojas tienen algo que no es hueco, o nil si el
// sistema de ficheros no lo sabe decir (entonces se leen todas).
func hojasConDatos(f *os.File, size int64, n int, hoja int64) []bool {
	if seekData < 0 {
		return nil
	}
	out := make([]bool, n)
	for off := int64(0); off < size; {
		d, err := f.Seek(off, seekData)
		if err != nil {
			if esFinDeDatos(err) {
				break // de off al final, todo hueco
			}
			return nil
		}
		h, err := f.Seek(d, seekHole)
		if err != nil || h <= d {
			return nil
		}
		h = min(h, size)
		for i := d / hoja; i <= (h-1)/hoja && i < int64(n); i++ {
			out[i] = true
		}
		off = h
	}
	return out
}

// Matches dice si path tiene el digest want, sea un sha256 plano en hex (los
// dorados de antes) o uno en árbol, de hojas de 64 KiB o de 4 MiB.
func Matches(path, want string) (got string, ok bool, err error) {
	got, _, ok, err = MatchesLeaves(path, want)
	return got, ok, err
}

// MatchesLeaves es Matches, y además da las hojas si want es de los de Tree.
func MatchesLeaves(path, want string) (got string, l *Leaves, ok bool, err error) {
	algoritmo, _, hay := strings.Cut(want, ":")
	switch {
	case strings.HasPrefix(want, TreePrefix):
		var f *os.File
		if f, err = os.Open(path); err != nil {
			return "", nil, false, err
		}
		defer f.Close()
		if l, err = hojas(f, tree64K, nil, nil, nil); err == nil {
			got = l.Digest()
		}
	case strings.HasPrefix(want, treePrefix4M):
		got, err = Tree4M(path)
	case hay:
		return "", nil, false, fmt.Errorf("unknown digest %q", algoritmo)
	default:
		got, err = File(path)
	}
	if err != nil {
		return "", nil, false, err
	}
	return got, l, got == want, nil
}
