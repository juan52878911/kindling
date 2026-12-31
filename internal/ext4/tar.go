package ext4

import (
	"archive/tar"
	"bufio"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
)

// TarOptions dice cómo se mete un tar en el árbol.
type TarOptions struct {
	// Prefix es el directorio del árbol donde cae la raíz del tar ("/android").
	Prefix string
	// Stream es el índice del flujo que traerá los datos al escribir.
	Stream int
	// Whiteouts aplica los ".wh." de una capa OCI sobre lo que ya hay.
	Whiteouts bool
	// Keep dice qué ficheros se leen ya a memoria en vez de esperar al flujo
	// (los que luego se editan). La ruta es la del árbol.
	Keep func(p string, size int64) bool
	// Time es la hora de los directorios que el tar no trae.
	Time time.Time
	// OnEntry recibe la ruta (relativa a Prefix, con "/" delante) de cada
	// entrada que se mete (la lista de ficheros de un paquete .deb).
	OnEntry func(rel string, h *tar.Header)
	// Entries, si no es nil, cuenta las entradas leídas (se comparte entre
	// varias llamadas: las capas de una imagen) y MaxEntries es su tope: un
	// tar con millones de entradas falla al pasarlo, antes de llenar la
	// memoria de nodos. 0 = defaultMaxEntries.
	Entries    *int64
	MaxEntries int64
}

const maxKeep = 16 << 20

// defaultMaxEntries es el tope de entradas de quien no da uno: cada una es
// un nodo en memoria, y un tar de millones de cabeceras vacías la llenaba.
// Es variable para las pruebas.
var defaultMaxEntries int64 = 4 << 20

// maxCola es lo que se lee después del final del tar (los dos bloques de
// ceros) hasta el final del flujo: el relleno de tar es de unos KiB; más
// que esto es otra cosa, y no se sigue descomprimiendo.
const maxCola = 64 << 20

// AddTar recorre un tar y lo refleja en el árbol: estructura, dueños,
// modos, horas y xattrs (SCHILY.xattr.*). Los datos de los ficheros no se
// copian: quedan como StreamKey{Stream, número de entrada} para TarStream.
func (root *Node) AddTar(r io.Reader, o TarOptions) error {
	base, err := root.MkdirAll(o.Prefix, 0o755, 0, 0, o.Time)
	if err != nil {
		return err
	}
	baseDir := path.Clean("/" + o.Prefix)
	// Lo que trae esta capa, para los ".wh..wh..opq": por directorio de
	// verdad (el nodo) y no por la ruta del tar, que puede pasar por un
	// enlace (bin/x cae en usr/bin con bin -> usr/bin).
	type hijo struct {
		dir  *Node
		name string
	}
	added := map[hijo]bool{}
	if s, ok := r.(io.ReadSeeker); ok {
		if _, err := s.Seek(0, io.SeekCurrent); err == nil {
			r = &lectorSaltos{s: s, br: bufio.NewReaderSize(s, 64<<10)}
		}
	}
	tr := tar.NewReader(r)
	entries, maxEntries := o.Entries, o.MaxEntries
	if entries == nil {
		entries = new(int64)
	}
	if maxEntries <= 0 {
		maxEntries = defaultMaxEntries
	}
	// El directorio de la entrada anterior: las de un mismo directorio suelen ir
	// seguidas. Solo si se llega a él sin pasar por enlaces: así nada de lo
	// que se cuelgue de él cambia a dónde lleva su ruta.
	var ultimo *Node
	ultimoDir := ""
	for idx := 0; ; idx++ {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return drenar(r)
		}
		if err != nil {
			return fmt.Errorf("tar entry %d: %w", idx, err)
		}
		*entries++
		if *entries > maxEntries {
			return fmt.Errorf("more than %d tar entries", maxEntries)
		}
		name := path.Clean("/" + h.Name)
		if name == "/" {
			if h.Typeflag == tar.TypeDir {
				setMeta(base, h)
			}
			continue
		}
		for c := range strings.SplitSeq(name[1:], "/") {
			if c == ".." {
				return fmt.Errorf("tar entry %q escapes the root", h.Name)
			}
		}
		full := path.Join(baseDir, name)
		dir, file := path.Split(name)
		if o.Whiteouts && strings.HasPrefix(file, ".wh.") {
			// El directorio se resuelve siguiendo enlaces, como al meter
			// ficheros (MkdirAll): bin/.wh.x con bin -> usr/bin borra
			// usr/bin/x. Dentro de base: un enlace no lleva fuera.
			ultimoDir = ""
			d, _ := base.Resolve(dir)
			if d == nil || !d.IsDir() {
				continue
			}
			if file == ".wh..wh..opq" {
				for _, c := range d.Children() {
					if !added[hijo{d, c}] {
						d.RemoveChild(c)
					}
				}
			} else {
				d.RemoveChild(strings.TrimPrefix(file, ".wh."))
			}
			continue
		}
		// El último componente se valida aquí, después de los whiteouts
		// (".wh." + un nombre de 255 bytes es un whiteout válido).
		if err := CheckName(file); err != nil {
			return fmt.Errorf("tar entry %q: %w", h.Name, err)
		}
		parent := ultimo
		if dir != ultimoDir {
			if parent, err = base.MkdirAll(dir, 0o755, 0, 0, o.Time); err != nil {
				return fmt.Errorf("%s: %w", full, err)
			}
			ultimoDir = ""
			if base.Lookup(dir) == parent {
				ultimo, ultimoDir = parent, dir
			}
		}
		added[hijo{parent, file}] = true
		if o.OnEntry != nil {
			o.OnEntry(name, h)
		}
		var n *Node
		switch h.Typeflag {
		case tar.TypeDir:
			if old := parent.Child(file); old != nil && old.IsDir() {
				setMeta(old, h)
				continue
			} else if old != nil && old.IsLink() {
				// Como tar: un directorio que ya existe como enlace a un
				// directorio (/sbin -> usr/sbin) se deja como está.
				if r, _ := base.Resolve(name); r != nil && r.IsDir() {
					continue
				}
			}
			n = NewDir(0, 0, 0, time.Time{})
		case tar.TypeReg:
			// Un fichero disperso declara un tamaño que el tar no trae
			// (archive/tar pone ceros en los huecos): unos bytes de capa
			// serían GiB de disco. Como internal/oci, no se admiten.
			for k := range h.PAXRecords {
				if strings.HasPrefix(k, "GNU.sparse.") {
					return fmt.Errorf("%s: sparse files are not supported", full)
				}
			}
			n = &Node{Mode: ModeReg, Size: h.Size}
			if o.Keep != nil && h.Size <= maxKeep && o.Keep(full, h.Size) {
				b, err := io.ReadAll(tr)
				if err != nil {
					return fmt.Errorf("%s: %w", full, err)
				}
				n.Data = Bytes(b)
			} else if h.Size > 0 {
				n.Data = StreamKey{o.Stream, idx}
			}
		case tar.TypeSymlink:
			n = &Node{Mode: ModeLink, Target: h.Linkname}
		case tar.TypeLink:
			// El directorio del destino se resuelve siguiendo enlaces
			// (dentro de base, como MkdirAll): con /usr unificado,
			// bin/busybox vive en usr/bin. El último componente no se
			// sigue: un enlace duro a un enlace simbólico enlaza a este.
			var t *Node
			ld, lf := path.Split(path.Clean("/" + h.Linkname))
			if d, _ := base.Resolve(ld); d != nil && d.IsDir() && lf != "" {
				t = d.Child(lf)
			}
			if t == nil || t.IsDir() {
				return fmt.Errorf("%s: hard link to missing %q", full, h.Linkname)
			}
			parent.SetChild(file, t)
			continue
		case tar.TypeChar:
			n = &Node{Mode: ModeChar, Major: uint32(h.Devmajor), Minor: uint32(h.Devminor)}
		case tar.TypeBlock:
			n = &Node{Mode: ModeBlock, Major: uint32(h.Devmajor), Minor: uint32(h.Devminor)}
		case tar.TypeFifo:
			n = &Node{Mode: ModeFIFO}
		case tar.TypeXGlobalHeader:
			continue
		default:
			return fmt.Errorf("%s: unsupported tar entry type %q", full, h.Typeflag)
		}
		setMeta(n, h)
		parent.SetChild(file, n)
	}
}

// lectorSaltos es un bufio.Reader que conserva el Seek de lo que lee: AddTar
// salta los datos con él. Sin búfer, cada fichero eran una lectura de la
// cabecera y dos Seek, aunque los datos fueran unos cientos de bytes.
type lectorSaltos struct {
	s   io.ReadSeeker
	br  *bufio.Reader
	pos int64 // desde donde estaba s al empezar
}

func (l *lectorSaltos) Read(p []byte) (int, error) {
	n, err := l.br.Read(p)
	l.pos += int64(n)
	return n, err
}

// Seek solo avanza desde donde está, que es lo que usa archive/tar.
func (l *lectorSaltos) Seek(off int64, whence int) (int64, error) {
	if whence != io.SeekCurrent || off < 0 {
		return 0, errors.ErrUnsupported
	}
	if hay := int64(l.br.Buffered()); off <= hay+int64(l.br.Size()) {
		// Un salto corto sale más barato leyendo. Aquí un io.EOF es un tar
		// cortado: tal cual, AddTar lo tomaría por el final.
		if _, err := l.br.Discard(int(off)); err == io.EOF {
			return 0, io.ErrUnexpectedEOF
		} else if err != nil {
			return 0, err
		}
	} else {
		if _, err := l.s.Seek(off-hay, io.SeekCurrent); err != nil {
			return 0, err
		}
		l.br.Reset(l.s)
	}
	l.pos += off
	return l.pos, nil
}

// drenar lee r hasta el final después del fin del tar: archive/tar para en
// los bloques de ceros, y quien comprueba el flujo entero al llegar a io.EOF
// (el diff_id de una capa OCI, internal/oci) solo da su error ahí.
func drenar(r io.Reader) error {
	n, err := io.Copy(io.Discard, io.LimitReader(r, maxCola+1))
	if err != nil {
		return fmt.Errorf("after the end of the tar: %w", err)
	}
	if n > maxCola {
		return fmt.Errorf("more than %d MiB after the end of the tar", maxCola>>20)
	}
	return nil
}

func setMeta(n *Node, h *tar.Header) {
	n.Mode = n.Mode&ModeType | uint32(h.Mode)&ModePerm
	n.UID, n.GID = uint32(h.Uid), uint32(h.Gid)
	n.Mtime, n.Atime, n.Ctime = h.ModTime, h.AccessTime, h.ChangeTime
	n.Xattrs = nil
	for k, v := range h.PAXRecords {
		if name, ok := strings.CutPrefix(k, "SCHILY.xattr."); ok {
			if n.Xattrs == nil {
				n.Xattrs = map[string][]byte{}
			}
			n.Xattrs[name] = []byte(v)
		}
	}
}

// TarStream es el flujo que entrega los datos de un tar que se metió con
// AddTar. open se llama una vez, al escribir.
func TarStream(open func() (io.ReadCloser, error)) Stream {
	return func(emit func(int, io.Reader) error) error {
		rc, err := open()
		if err != nil {
			return err
		}
		defer rc.Close()
		// Con búfer: sin él, cada cabecera (512 bytes) y cada fichero
		// pequeño era una lectura al sistema. Aquí se leen los datos
		// enteros, así que no se pierde el Seek con el que AddTar salta.
		tr := tar.NewReader(bufio.NewReaderSize(rc, 1<<20))
		for idx := 0; ; idx++ {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("tar entry %d: %w", idx, err)
			}
			if h.Typeflag != tar.TypeReg {
				continue
			}
			if err := emit(idx, tr); err != nil {
				return err
			}
		}
	}
}
