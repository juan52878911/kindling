package machine

// Volcados fríos comprimidos (KLING_COMPRESS_FROZEN_AFTER).
//
// Una máquina que lleva congelada más de lo configurado deja su mem.file en
// mem.lz4: bloques de 1 MiB en LZ4 (internal/lz4), cada uno con el CRC32C de
// sus datos sin comprimir. Medido en kling-pve con node, python y alpine ya
// perforados: 28-29 MiB de datos pasan a ~13 MiB (2,3×). El congelado y los
// thaw de las que no llevan tanto dormidas no cambian; el de una comprimida
// descomprime mientras arranca el VMM (empezarDescompresion) y tarda unos
// 15 ms más que sin comprimir.
//
// Qué no se comprime: el mem.file de los dorados y de los snapshots por
// imagen, que sus copias mapean y comparten en la caché de páginas (comprimir
// rompe ese compartir); los diferenciales (DiffBase), cuyo mem.full sigue en
// el almacén mientras duermen; un mem.file que es un enlace (al almacén CoW)
// o que tiene más de un nombre; y los volcados sin sello.
//
// El orden protege el volcado en cada paso:
//
//  1. Sin el cerrojo de la máquina: comprimir a un temporal, comprobando cada
//     bloque contra el original (se descomprime y se compara), y fsync.
//  2. Con el cerrojo: la máquina sigue warm, el sello es el mismo byte a byte
//     y mem.file es el mismo inodo con el mismo tamaño y mtime. Si no, se
//     descarta el temporal: alguien la descongeló o la volvió a congelar.
//  3. rename durable a mem.lz4, sello nuevo (esquema 2, con el tamaño del
//     comprimido y su número de bloques) y solo entonces se vacía mem.file.
//
// mem.file se vacía (0 bytes) y no se borra: un kling anterior comprueba que
// mem.file existe ANTES de leer el esquema del sello, y sin él daría el
// volcado por roto en vez de por más nuevo. Con el fichero vacío llega al
// esquema 2, dice que hay que actualizar kling y no toca nada; nunca llega a
// comparar el tamaño ni a cargar esos 0 bytes.
//
// Un corte entre 3a y 3b deja mem.lz4 con el sello viejo: el thaw usa
// mem.file y el siguiente sellado o barrido pisa mem.lz4. Entre 3b y 3c
// quedan los dos llenos: el sello manda y el barrido vacía mem.file.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/juan52878911/kindling/internal/durable"
	"github.com/juan52878911/kindling/internal/lz4"
	"github.com/juan52878911/kindling/pkg/api"
)

const (
	memComprimida = "mem.lz4"
	// versionSelloComprimido es el esquema de un sello cuyo volcado está en
	// mem.lz4: un kling que solo sabe de versionSello no lo da por bueno.
	versionSelloComprimido = 2
	formatoComprimido      = "lz4-blocks-1"

	bloqueComprimido = 1 << 20
	magiaComprimida  = "KLMEMZ01"
	magiaFinal       = "KLMEMEND"
	// Cabecera: magia, tamaño lógico (u64), tamaño de bloque (u32), reservado
	// (u32) y CRC32C de lo anterior (u32).
	tamCabeceraZ = 8 + 8 + 4 + 4 + 4
	// Registro de bloque: desplazamiento (u64), largo sin comprimir (u32),
	// largo guardado (u32, con bitCrudo si va sin comprimir), CRC32C de los
	// datos sin comprimir (u32) y CRC32C de los 20 bytes anteriores (u32).
	tamRegistroZ = 8 + 4 + 4 + 4 + 4
	// Final: magia, número de bloques (u32) y CRC32C de todos los registros.
	tamFinalZ = 8 + 4 + 4
	bitCrudo  = 1 << 31

	// comprimirPorVuelta es cuántos volcados se comprimen como mucho en cada
	// vuelta del vigilante: ~0,2 s de CPU cada uno con 40 MiB de datos.
	comprimirPorVuelta = 4
)

// tablaCRC32C: crc32 la construye una sola vez y la guarda. En una variable de paquete la
// pagaba cada orden de kling al arrancar (0,2 ms).
func tablaCRC32C() *crc32.Table { return crc32.MakeTable(crc32.Castagnoli) }

// comprimido es lo que el sello dice del volcado comprimido.
type comprimido struct {
	Formato string `json:"format"`
	Bytes   int64  `json:"bytes"`
	Bloques int    `json:"blocks"`
}

// comprimirTras es KLING_COMPRESS_FROZEN_AFTER: cuánto tiene que llevar
// congelada una máquina para comprimir su volcado. 0, el defecto, es nunca.
// Solo en Linux: kling-hv (macOS) lee la cabecera de mem.file para comprobar
// el volcado (meta.go, kling upgrade).
func comprimirTras() time.Duration {
	if runtime.GOOS != "linux" {
		return 0
	}
	return retencion("KLING_COMPRESS_FROZEN_AFTER", 0)
}

// comprimirDormidas comprime los volcados de las warm que llevan congeladas
// más de comprimirTras, hasta comprimirPorVuelta por vuelta. También vacía el
// mem.file lleno que sobra junto a un volcado ya comprimido (un thaw que
// abortó, o un corte entre el sello y el vaciado).
func (m *Manager) comprimirDormidas(ctx context.Context) {
	tras := comprimirTras()
	if tras <= 0 || m.cerrandose() {
		return
	}
	limite := time.Now().Add(-tras)
	var ids []string
	m.mu.Lock()
	for id, mc := range m.byID {
		if mc.State == api.StateWarm && mc.FrozenAt != nil && mc.FrozenAt.Before(limite) {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	hechas := 0
	for _, id := range ids {
		if hechas >= comprimirPorVuelta || ctx.Err() != nil || m.cerrandose() {
			return
		}
		ok, err := m.comprimirVolcadoDe(ctx, id)
		if err != nil {
			log.Printf("warning: compressing the memory dump of %s: %v", shortID(id), err)
		}
		if ok {
			hechas++
		}
	}
}

// identidad es lo que se compara de mem.file antes y después de comprimirlo.
type identidad struct {
	dev, ino uint64
	tam      int64
	mtime    int64
}

func identidadDe(fi os.FileInfo) (identidad, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return identidad{}, false
	}
	return identidad{dev: uint64(st.Dev), ino: uint64(st.Ino), tam: fi.Size(), mtime: fi.ModTime().UnixNano()}, uint64(st.Nlink) == 1
}

// comprimirVolcadoDe comprime el volcado de la warm id si toca. Devuelve si
// comprimió.
func (m *Manager) comprimirVolcadoDe(ctx context.Context, id string) (bool, error) {
	if mc, ok := m.get(id); !ok || mc.State != api.StateWarm {
		return false, nil
	}
	dir := m.dir(id)
	selloAntes, err := os.ReadFile(filepath.Join(dir, marcaOK))
	if err != nil {
		return false, nil // sin sello no se toca: volcado a medias o anterior a los sellos
	}
	sl := leerSello(dir)
	if sl.Comprimido != nil {
		return false, m.vaciarMemSobrante(id, selloAntes)
	}
	if sl.Schema != versionSello || sl.DiffBase != "" {
		return false, nil
	}
	// El overlay cambió después del volcado: el sello reescrito taparía la
	// pista (diskSinTocarDesdeVolcado compara con su mtime). No se toca.
	if diskSinTocarDesdeVolcado(dir) != nil {
		return false, nil
	}
	memPath := filepath.Join(dir, "mem.file")
	src, err := os.OpenFile(memPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false, nil // un enlace al almacén (ELOOP) o sin mem.file
	}
	defer src.Close()
	fi, err := src.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != sl.MemBytes {
		return false, err
	}
	antes, solo := identidadDe(fi)
	if !solo {
		return false, nil
	}
	ocupaba := allocatedBytes(memPath)

	tmp, err := os.CreateTemp(dir, ".mem.lz4.*")
	if err != nil {
		return false, err
	}
	publicado := false
	defer func() {
		if !publicado {
			_ = os.Remove(tmp.Name())
		}
	}()
	inicio := time.Now()
	c, err := comprimirVolcado(ctx, src, tmp, fi.Size())
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return false, err
	}
	duracion := time.Since(inicio)
	if m.pruebasTrasComprimir != nil {
		m.pruebasTrasComprimir()
	}

	unlock, ok := m.tryLock(id)
	if !ok {
		return false, nil // un thaw, un rm o un freeze en curso: otra vuelta
	}
	defer unlock()
	if m.cerrandose() {
		return false, nil
	}
	if mc, ok := m.get(id); !ok || mc.State != api.StateWarm {
		return false, nil
	}
	ahora, err := os.ReadFile(filepath.Join(dir, marcaOK))
	if err != nil || !bytes.Equal(ahora, selloAntes) {
		return false, nil
	}
	fi2, err := os.Lstat(memPath)
	if err != nil {
		return false, nil
	}
	if despues, _ := identidadDe(fi2); despues != antes || diskSinTocarDesdeVolcado(dir) != nil {
		return false, nil
	}
	selloFi, err := os.Stat(filepath.Join(dir, marcaOK))
	if err != nil {
		return false, err
	}

	dst := filepath.Join(dir, memComprimida)
	if err := durable.Mover(tmp.Name(), dst); err != nil {
		return false, err
	}
	publicado = true
	sl.Schema = versionSelloComprimido
	sl.Comprimido = &c
	if err := escribirSello(dir, sl); err != nil {
		// mem.lz4 se queda: si el rename del sello llegó a hacerse, es el
		// volcado; si no, sobra y el siguiente sellado o barrido lo pisa.
		// mem.file sigue lleno en los dos casos.
		return false, err
	}
	// La mtime del sello es la referencia de diskSinTocarDesdeVolcado: la del
	// volcado, no la de ahora.
	_ = os.Chtimes(filepath.Join(dir, marcaOK), selloFi.ModTime(), selloFi.ModTime())
	if err := os.Truncate(memPath, 0); err != nil {
		return true, fmt.Errorf("the dump is compressed but mem.file is still full: %w", err)
	}
	log.Printf("compress: %s: memory dump %d MiB -> %d MiB in %d ms", shortID(id),
		ocupaba>>20, c.Bytes>>20, duracion.Milliseconds())
	return true, nil
}

// vaciarMemSobrante vacía el mem.file lleno que queda junto a un volcado
// comprimido: lo dejó un thaw que no llegó a cargar, o un corte entre el
// sello y el vaciado. El sello manda, así que su contenido no es nada; se
// vacía con el cerrojo y si la máquina sigue warm con el mismo sello.
func (m *Manager) vaciarMemSobrante(id string, sello []byte) error {
	memPath := filepath.Join(m.dir(id), "mem.file")
	if fi, err := os.Lstat(memPath); err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return nil
	}
	unlock, ok := m.tryLock(id)
	if !ok {
		return nil
	}
	defer unlock()
	if mc, ok := m.get(id); !ok || mc.State != api.StateWarm {
		return nil
	}
	if ahora, err := os.ReadFile(filepath.Join(m.dir(id), marcaOK)); err != nil || !bytes.Equal(ahora, sello) {
		return nil
	}
	return os.Truncate(memPath, 0)
}

// comprimirVolcado escribe en out la versión comprimida de src, de tam bytes
// lógicos. Solo los tramos con datos (los huecos no se guardan) y sin los
// bloques que son todo ceros. Cada bloque comprimido se descomprime otra vez
// y se compara con el original antes de escribirlo: un fallo del códec sale
// aquí, con mem.file todavía en su sitio, y no en el thaw.
func comprimirVolcado(ctx context.Context, src *os.File, out io.Writer, tam int64) (comprimido, error) {
	var (
		escritos int64
		bloques  int
		crcRegs  uint32
		tabla    lz4.Tabla
		cab      [tamCabeceraZ]byte
		reg      [tamRegistroZ]byte
	)
	escribir := func(b []byte) error {
		n, err := out.Write(b)
		escritos += int64(n)
		return err
	}
	copy(cab[:8], magiaComprimida)
	binary.LittleEndian.PutUint64(cab[8:], uint64(tam))
	binary.LittleEndian.PutUint32(cab[16:], bloqueComprimido)
	binary.LittleEndian.PutUint32(cab[24:], crc32.Checksum(cab[:24], tablaCRC32C()))
	if err := escribir(cab[:]); err != nil {
		return comprimido{}, err
	}

	datos := make([]byte, bloqueComprimido)
	z := make([]byte, lz4.CompressBound(bloqueComprimido))
	vuelta := make([]byte, bloqueComprimido)
	for off := int64(0); off < tam; {
		ini, fin := siguientesDatos(src, off, tam)
		if ini >= tam {
			break
		}
		for p := ini; p < fin; {
			if err := ctx.Err(); err != nil {
				return comprimido{}, err
			}
			n := min(int64(bloqueComprimido), fin-p)
			b := datos[:n]
			if _, err := src.ReadAt(b, p); err != nil {
				return comprimido{}, fmt.Errorf("reading mem.file at %d: %w", p, err)
			}
			if !todoCeros(b) {
				c := lz4.Compress(z[:0], b, &tabla)
				guardado, largo := c, uint32(len(c))
				if len(c) >= len(b) {
					guardado, largo = b, uint32(len(b))|bitCrudo
				} else if err := lz4.Decompress(vuelta[:n], c); err != nil || !bytes.Equal(vuelta[:n], b) {
					return comprimido{}, fmt.Errorf("block at %d does not survive a round trip (%v)", p, err)
				}
				binary.LittleEndian.PutUint64(reg[0:], uint64(p))
				binary.LittleEndian.PutUint32(reg[8:], uint32(n))
				binary.LittleEndian.PutUint32(reg[12:], largo)
				binary.LittleEndian.PutUint32(reg[16:], crc32.Checksum(b, tablaCRC32C()))
				binary.LittleEndian.PutUint32(reg[20:], crc32.Checksum(reg[:20], tablaCRC32C()))
				crcRegs = crc32.Update(crcRegs, tablaCRC32C(), reg[:])
				if err := escribir(reg[:]); err != nil {
					return comprimido{}, err
				}
				if err := escribir(guardado); err != nil {
					return comprimido{}, err
				}
				bloques++
			}
			p += n
		}
		off = fin
	}
	var final [tamFinalZ]byte
	copy(final[:8], magiaFinal)
	binary.LittleEndian.PutUint32(final[8:], uint32(bloques))
	binary.LittleEndian.PutUint32(final[12:], crcRegs)
	if err := escribir(final[:]); err != nil {
		return comprimido{}, err
	}
	return comprimido{Formato: formatoComprimido, Bytes: escritos, Bloques: bloques}, nil
}

func todoCeros(b []byte) bool {
	for len(b) >= 8 {
		if binary.LittleEndian.Uint64(b) != 0 {
			return false
		}
		b = b[8:]
	}
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// registroZ es un bloque del volcado comprimido, ya validado.
type registroZ struct {
	off      int64 // en mem.file
	ulen     uint32
	pos      int64 // de los datos guardados, en mem.lz4
	clen     uint32
	crudo    bool
	crcDatos uint32
}

// errComprimidoRoto es un mem.lz4 que no se puede usar.
func errComprimidoRoto(formato string, a ...any) error {
	return fmt.Errorf("%w: the compressed memory dump is damaged: %s", errVolcadoIncompleto, fmt.Sprintf(formato, a...))
}

// indiceComprimido lee y valida la estructura de mem.lz4 entera (cabecera,
// cada registro y el final) sin descomprimir nada: tamaños, orden, solapes y
// sumas. c y memBytes son lo que dice el sello.
func indiceComprimido(f *os.File, c *comprimido, memBytes int64) ([]registroZ, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if c.Formato != formatoComprimido {
		return nil, errComprimidoRoto("unknown format %q", c.Formato)
	}
	if fi.Size() != c.Bytes {
		return nil, errComprimidoRoto("it is %d bytes and should be %d", fi.Size(), c.Bytes)
	}
	var cab [tamCabeceraZ]byte
	if _, err := f.ReadAt(cab[:], 0); err != nil {
		return nil, errComprimidoRoto("header: %v", err)
	}
	if string(cab[:8]) != magiaComprimida || binary.LittleEndian.Uint32(cab[24:]) != crc32.Checksum(cab[:24], tablaCRC32C()) {
		return nil, errComprimidoRoto("bad header")
	}
	if tam := int64(binary.LittleEndian.Uint64(cab[8:])); tam != memBytes {
		return nil, errComprimidoRoto("it holds %d bytes of memory and the seal says %d", tam, memBytes)
	}
	bloque := binary.LittleEndian.Uint32(cab[16:])
	if bloque == 0 || bloque > bloqueComprimido {
		return nil, errComprimidoRoto("block size %d", bloque)
	}
	if c.Bloques < 0 || int64(c.Bloques) > (c.Bytes-tamCabeceraZ-tamFinalZ)/tamRegistroZ {
		return nil, errComprimidoRoto("%d blocks can't fit in %d bytes", c.Bloques, c.Bytes)
	}
	regs := make([]registroZ, 0, c.Bloques)
	var (
		reg     [tamRegistroZ]byte
		crcRegs uint32
		finPrev int64
	)
	pos := int64(tamCabeceraZ)
	for i := range c.Bloques {
		if pos+tamRegistroZ > c.Bytes-tamFinalZ {
			return nil, errComprimidoRoto("block %d runs past the end", i)
		}
		if _, err := f.ReadAt(reg[:], pos); err != nil {
			return nil, errComprimidoRoto("block %d: %v", i, err)
		}
		if binary.LittleEndian.Uint32(reg[20:]) != crc32.Checksum(reg[:20], tablaCRC32C()) {
			return nil, errComprimidoRoto("block %d: bad header checksum", i)
		}
		crcRegs = crc32.Update(crcRegs, tablaCRC32C(), reg[:])
		r := registroZ{
			off:      int64(binary.LittleEndian.Uint64(reg[0:])),
			ulen:     binary.LittleEndian.Uint32(reg[8:]),
			crcDatos: binary.LittleEndian.Uint32(reg[16:]),
			pos:      pos + tamRegistroZ,
		}
		largo := binary.LittleEndian.Uint32(reg[12:])
		r.crudo, r.clen = largo&bitCrudo != 0, largo&^bitCrudo
		switch {
		case r.ulen == 0 || r.ulen > bloque:
			return nil, errComprimidoRoto("block %d: length %d", i, r.ulen)
		case r.off < finPrev || r.off > memBytes-int64(r.ulen):
			return nil, errComprimidoRoto("block %d: offset %d out of place", i, r.off)
		case r.crudo && r.clen != r.ulen:
			return nil, errComprimidoRoto("block %d: stored length %d", i, r.clen)
		case !r.crudo && (r.clen == 0 || int(r.clen) > lz4.CompressBound(int(r.ulen))):
			return nil, errComprimidoRoto("block %d: compressed length %d", i, r.clen)
		}
		finPrev = r.off + int64(r.ulen)
		pos = r.pos + int64(r.clen)
		regs = append(regs, r)
	}
	if pos+tamFinalZ != c.Bytes {
		return nil, errComprimidoRoto("%d bytes after the last block", c.Bytes-pos)
	}
	var final [tamFinalZ]byte
	if _, err := f.ReadAt(final[:], pos); err != nil {
		return nil, errComprimidoRoto("trailer: %v", err)
	}
	if string(final[:8]) != magiaFinal || int(binary.LittleEndian.Uint32(final[8:])) != c.Bloques ||
		binary.LittleEndian.Uint32(final[12:]) != crcRegs {
		return nil, errComprimidoRoto("bad trailer")
	}
	return regs, nil
}

// descompresion es el mem.file de una comprimida que se está reconstruyendo.
type descompresion struct {
	cancelar context.CancelFunc
	hecho    chan struct{}
	// Cuando hecho está cerrado: el mem.file ya entero, y por qué no lo está.
	fi  os.FileInfo
	err error
}

// empezarDescompresion reconstruye el mem.file de dir desde mem.lz4 mientras el
// thaw monta la red y lanza el VMM. Valida la estructura entera antes de
// escribir ningún dato, y cada bloque por su CRC32C después de descomprimirlo:
// un bit cambiado en disco es un error, no una RAM distinta en el invitado. El
// fichero ya tiene su nombre, su tamaño, su dueño y sus permisos (los de
// snap.file, que el VMM escribió igual que el mem.file) para poder enlazarlo en
// el jail, pero no se puede cargar hasta que esperar devuelva nil. Si falla,
// queda vacío, como lo dejó el barrido.
//
// Sin fsync: mientras el sello diga comprimido, mem.lz4 es el volcado y un
// mem.file a medias tras un corte se vuelve a reconstruir en el siguiente
// thaw. mem.lz4 se borra cuando el VMM ya cargó (thaw).
func empezarDescompresion(ctx context.Context, dir string, c *comprimido, memBytes int64) (*descompresion, error) {
	ruta := filepath.Join(dir, memComprimida)
	f, err := os.OpenFile(ruta, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errComprimidoRoto("%v", err)
	}
	out, err := crearMemVacia(dir, memBytes)
	if err != nil {
		f.Close()
		return nil, err
	}
	ctx, cancelar := context.WithCancel(ctx)
	d := &descompresion{cancelar: cancelar, hecho: make(chan struct{})}
	// Lee por delante: el índice va a saltos y en frío esperaba al disco en
	// cada uno.
	go precargar(ctx, ruta)
	go func() {
		defer close(d.hecho)
		defer cancelar()
		defer f.Close()
		regs, err := indiceComprimido(f, c, memBytes)
		if err == nil {
			err = descomprimirBloques(ctx, f, out, regs)
		}
		if err == nil {
			d.fi, err = out.Stat()
		}
		if err != nil {
			_ = out.Truncate(0)
		}
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		d.err = err
	}()
	return d, nil
}

// esperar devuelve nil cuando el mem.file está entero y comprobado.
func (d *descompresion) esperar() error {
	<-d.hecho
	return d.err
}

// cortar para la descompresión si sigue y espera a que nadie escriba ya en el
// mem.file. Si ya acabó no hace nada.
func (d *descompresion) cortar() {
	d.cancelar()
	<-d.hecho
}

// crearMemVacia deja en dir un mem.file nuevo, de tam bytes y sin datos, con el
// dueño y los permisos de snap.file.
func crearMemVacia(dir string, tam int64) (*os.File, error) {
	ref, err := os.Lstat(filepath.Join(dir, "snap.file"))
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, ".mem.file.*")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err := tmp.Truncate(tam); err != nil {
		return nil, err
	}
	if st, isUnix := ref.Sys().(*syscall.Stat_t); isUnix && (int(st.Uid) != os.Geteuid() || int(st.Gid) != os.Getegid()) {
		if err := tmp.Chown(int(st.Uid), int(st.Gid)); err != nil {
			return nil, err
		}
	}
	if err := tmp.Chmod(ref.Mode().Perm()); err != nil {
		return nil, err
	}
	// Borrar antes y renombrar a un nombre libre: un rename que pisa otro
	// fichero hace que ext4 (auto_da_alloc) escriba los datos nuevos en el
	// siguiente commit del diario, y el fsync del directorio al retirar el
	// sello lo fuerza justo antes de cargar: +55-70 ms con node en kling-pve.
	memPath := filepath.Join(dir, "mem.file")
	if err := os.Remove(memPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.Rename(tmp.Name(), memPath); err != nil {
		return nil, err
	}
	ok = true
	return tmp, nil
}

// descomprimirBloques descomprime regs de f a out en paralelo: los bloques no
// se solapan (indiceComprimido) y cada uno va a su sitio con WriteAt. Hasta
// tres a la vez: con cuatro, en un host de 4 CPU, retrasaban más al VMM que
// arranca a la vez de lo que ganaban. El primer error para a los demás.
func descomprimirBloques(ctx context.Context, f, out *os.File, regs []registroZ) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		sig     atomic.Int64
		wg      sync.WaitGroup
		errMu   sync.Mutex
		primero error
	)
	fallo := func(err error) {
		errMu.Lock()
		if primero == nil {
			primero = err
		}
		errMu.Unlock()
		cancel()
	}
	trabajadores := min(3, runtime.GOMAXPROCS(0), len(regs))
	for range trabajadores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			guardado := make([]byte, lz4.CompressBound(bloqueComprimido))
			datos := make([]byte, bloqueComprimido)
			for {
				i := sig.Add(1) - 1
				if i >= int64(len(regs)) || ctx.Err() != nil {
					return
				}
				r := regs[i]
				g := guardado[:r.clen]
				if _, err := f.ReadAt(g, r.pos); err != nil {
					fallo(errComprimidoRoto("block %d: %v", i, err))
					return
				}
				d := datos[:r.ulen]
				if r.crudo {
					d = g
				} else if err := lz4.Decompress(d, g); err != nil {
					fallo(errComprimidoRoto("block %d: %v", i, err))
					return
				}
				if crc32.Checksum(d, tablaCRC32C()) != r.crcDatos {
					fallo(errComprimidoRoto("block %d: checksum mismatch", i))
					return
				}
				if err := escribirSinCeros(out, d, r.off); err != nil {
					fallo(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if primero != nil {
		return primero
	}
	return ctx.Err()
}
