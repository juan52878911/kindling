package machine

// FREEZE EN UNA ESCRITURA (prototipo, KLING_FREEZE_LOG=1; apagado por defecto).
//
// Un freeze pequeño asienta el estado del VMM, el diferencial, el overlay y el
// sello, cada uno con su fsync y el sello detrás de todos. Aquí el estado, el
// diferencial y el sello van en un solo fichero, volcado.reg, escrito de una vez,
// y el freeze contesta en cuanto está en el disco. Después, con el cerrojo de la
// máquina aún puesto, el registro se pasa a los ficheros de siempre y se borra:
// en reposo una máquina congelada es igual que sin esto.
//
// El registro acaba en una suma, que se escribe cuando todo lo demás, overlay
// incluido, ya está en el disco. Uno cortado no la lleva y no vale, que es lo
// mismo que un volcado sin sello. Uno entero que un corte dejó sin pasar se pasa
// al arrancar el daemon o, si no se pudo, en el siguiente thaw.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/juan52878911/kindling/internal/durable"
	"github.com/juan52878911/kindling/internal/esquema"
	"github.com/juan52878911/kindling/pkg/api"
)

const (
	registroVolcado = "volcado.reg"
	versionRegistro = 1
	// registroMaxCabecera acota lo que se reserva al leer uno dañado.
	registroMaxCabecera = 8 << 20
)

var (
	magiaRegistro = [8]byte{'K', 'L', 'R', 'E', 'G', '\r', '\n', 0}
	tablaRegistro = crc32.MakeTable(crc32.Castagnoli)
)

// errRegistroCortado es un registro sin acabar o dañado: ese freeze no terminó.
var errRegistroCortado = errors.New("the freeze log is incomplete")

func freezeConRegistro() bool { return os.Getenv("KLING_FREEZE_LOG") == "1" }

type cabeceraRegistro struct {
	esquema.Cabecera
	ID    string `json:"id"`
	Sello sello  `json:"seal"`
	// Snap son los bytes de snap.file; detrás van los de Datos, seguidos.
	Snap  int64   `json:"snap_bytes"`
	Datos []tramo `json:"data"`
	// Vacias son páginas que vuelven a ser las del dorado (separarVacias).
	Vacias []tramo `json:"holes,omitempty"`
	// Sobre: se aplica encima del diferencial de un freeze anterior.
	Sobre   bool          `json:"onto_previous,omitempty"`
	Overlay huellaOverlay `json:"overlay"`
}

// huellaOverlay dice si el disco de la máquina sigue siendo el de su freeze. El
// inodo no basta de identidad fuera de este daemon, pero el fichero es el suyo.
type huellaOverlay struct {
	Ino   uint64 `json:"ino"`
	Bytes int64  `json:"bytes"`
	MTime int64  `json:"mtime_ns"`
}

func huellaDelOverlay(ruta string) (huellaOverlay, error) {
	fi, err := os.Lstat(ruta)
	if err != nil {
		return huellaOverlay{}, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() {
		return huellaOverlay{}, fmt.Errorf("%s is not a regular file", ruta)
	}
	return huellaOverlay{Ino: st.Ino, Bytes: fi.Size(), MTime: fi.ModTime().UnixNano()}, nil
}

func (t tramo) MarshalJSON() ([]byte, error) { return json.Marshal([2]int64{t.ini, t.fin}) }

func (t *tramo) UnmarshalJSON(b []byte) error {
	var v [2]int64
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	t.ini, t.fin = v[0], v[1]
	return nil
}

// escribirRegistro deja en dir el registro de h con snap y los tramos de diff.
// Vuelve con todo en el disco, el overlay incluido.
func escribirRegistro(ctx context.Context, dir string, h cabeceraRegistro, snap, diff *os.File, overlay string) (err error) {
	h.Schema = versionRegistro
	cab, err := json.Marshal(h)
	if err != nil {
		return err
	}
	ruta := filepath.Join(dir, registroVolcado)
	// Uno anterior ya se pasó (thaw): si queda, no vale.
	if err := os.Remove(ruta); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(ruta, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = borrarRegistro(dir)
		}
	}()
	suma := crc32.New(tablaRegistro)
	w := io.MultiWriter(f, suma)
	pre := binary.LittleEndian.AppendUint32(magiaRegistro[:len(magiaRegistro):len(magiaRegistro)], uint32(len(cab)))
	if _, err := w.Write(append(pre, cab...)); err != nil {
		return err
	}
	if _, err := io.Copy(w, io.NewSectionReader(snap, 0, h.Snap)); err != nil {
		return err
	}
	b := bufsTrozo.Get().(*bufTrozo)
	defer bufsTrozo.Put(b)
	buf := b[:]
	for _, t := range h.Datos {
		if err := ctx.Err(); err != nil {
			return err
		}
		if n, err := io.CopyBuffer(w, io.NewSectionReader(diff, t.ini, t.fin-t.ini), buf); err != nil {
			return err
		} else if n != t.fin-t.ini {
			return io.ErrUnexpectedEOF
		}
	}
	// Que vaya saliendo mientras se asienta el overlay.
	empezarEscritura(ruta)
	if err := ordenarFichero(overlay, syscall.O_NOFOLLOW, durable.Ordenar); err != nil {
		return err
	}
	// La suma, lo último: hasta aquí el registro no vale.
	if _, err := f.Write(binary.LittleEndian.AppendUint32(nil, suma.Sum32())); err != nil {
		return err
	}
	if err := sincronizarRegistro(f); err != nil {
		return err
	}
	return sincronizarDir(dir)
}

// sincronizarRegistro, variable para que un test la haga fallar.
var sincronizarRegistro = func(f *os.File) error { return f.Sync() }

func sincronizarDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// borrarRegistro quita el de dir, también del disco: uno que volviera tras un
// corte cargaría una memoria vieja sobre un disco que siguió.
func borrarRegistro(dir string) error {
	if err := os.Remove(filepath.Join(dir, registroVolcado)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return sincronizarDir(dir)
}

// abrirRegistro abre y comprueba entero el de dir. El lector que devuelve va por
// el primer byte de snap.file.
func abrirRegistro(dir string) (*os.File, *cabeceraRegistro, io.Reader, error) {
	f, err := abrirPropio(filepath.Join(dir, registroVolcado), os.O_RDONLY)
	if err != nil {
		return nil, nil, nil, err
	}
	h, r, err := leerRegistro(f)
	if err != nil {
		f.Close()
		return nil, nil, nil, err
	}
	return f, h, r, nil
}

func leerRegistro(f *os.File) (*cabeceraRegistro, io.Reader, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	const previa, cola = int64(len(magiaRegistro)) + 4, 4
	b := make([]byte, previa)
	if _, err := f.ReadAt(b, 0); err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, err // no se sabe qué hay
	} else if err != nil || !bytes.Equal(b[:len(magiaRegistro)], magiaRegistro[:]) {
		return nil, nil, errRegistroCortado
	}
	n := int64(binary.LittleEndian.Uint32(b[len(magiaRegistro):]))
	if n > registroMaxCabecera || previa+n+cola > fi.Size() {
		return nil, nil, errRegistroCortado
	}
	suma, fin := crc32.New(tablaRegistro), fi.Size()-cola
	if _, err := io.Copy(suma, io.NewSectionReader(f, 0, fin)); err != nil {
		return nil, nil, err
	}
	if _, err := f.ReadAt(b[:cola], fin); err != nil {
		return nil, nil, err
	}
	if binary.LittleEndian.Uint32(b[:cola]) != suma.Sum32() {
		return nil, nil, errRegistroCortado
	}
	cab := make([]byte, n)
	if _, err := f.ReadAt(cab, previa); err != nil {
		return nil, nil, err
	}
	if _, err := esquema.Comprobar(f.Name(), cab, versionRegistro); err != nil {
		return nil, nil, err
	}
	h := new(cabeceraRegistro)
	if err := json.Unmarshal(cab, h); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", errRegistroCortado, err)
	}
	total := previa + n + h.Snap
	for _, ts := range [][]tramo{h.Datos, h.Vacias} {
		for _, t := range ts {
			if t.ini < 0 || t.fin <= t.ini || t.fin > h.Sello.MemBytes {
				return nil, nil, fmt.Errorf("%w: a range is outside the memory", errRegistroCortado)
			}
		}
	}
	for _, t := range h.Datos {
		total += t.fin - t.ini
	}
	if h.Snap < 0 || total != fin {
		return nil, nil, fmt.Errorf("%w: it holds %d bytes and should hold %d", errRegistroCortado, fin, total)
	}
	return h, io.NewSectionReader(f, previa+n, fin-previa-n), nil
}

// registroValido dice si dir tiene un registro entero, que el siguiente thaw
// pasará a su sitio. Con error no se sabe (no se pudo leer, o es de un kling más
// nuevo): puede ser la única copia de esa memoria.
func registroValido(dir string) (bool, error) {
	f, _, _, err := abrirRegistro(dir)
	switch {
	case errors.Is(err, os.ErrNotExist), errors.Is(err, errRegistroCortado):
		return false, nil
	case err != nil:
		return false, err
	}
	f.Close()
	return true, nil
}

// aplicarRegistro pasa el registro de la máquina id a snap.file, su diferencial y
// su sello, y lo borra. Repetirlo tras un corte da lo mismo. Sin registro no hace
// nada; con uno cortado, tampoco, y lo quita. Da los tramos que cambió.
func (m *Manager) aplicarRegistro(ctx context.Context, id string) ([]tramo, error) {
	dir := m.dir(id)
	f, h, r, err := abrirRegistro(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case errors.Is(err, errRegistroCortado):
		return nil, borrarRegistro(dir)
	case err != nil:
		return nil, err
	}
	defer f.Close()
	if ho, err := huellaDelOverlay(m.overlayParaLeer(id)); err != nil {
		return nil, err
	} else if h.ID != id || ho != h.Overlay {
		log.Printf("freeze log of %s: its disk changed after that freeze; dropping it", shortID(id))
		return nil, borrarRegistro(dir)
	}
	if m.alm == nil || nombreSeguro(id) != nil {
		return nil, errors.New("the copy-on-write store that holds its memory is not available")
	}
	uid, gid := m.uidJail(), m.gidJail()
	snap, acum := filepath.Join(dir, "snap.file"), m.alm.acumuladoDiff(id)
	if err := nuevoDelVMM(snap, uid, gid); err != nil {
		return nil, err
	}
	if err := escribirDesde(ctx, r, snap, h.Snap, []tramo{{0, h.Snap}}, nil); err != nil {
		return nil, fmt.Errorf("saving the state of the VMM: %w", err)
	}
	dst := acum
	if fi, err := os.Lstat(acum); errors.Is(err, os.ErrNotExist) {
		if h.Sobre {
			return nil, fmt.Errorf("%w: the diff its freeze log builds on is missing", errVolcadoIncompleto)
		}
		dst = filepath.Join(filepath.Dir(acum), memDiff)
		if err := nuevoDelVMM(dst, uid, gid); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", acum)
	}
	if err := escribirDesde(ctx, r, dst, h.Sello.MemBytes, h.Datos, h.Vacias); err != nil {
		return nil, fmt.Errorf("keeping the diff: %w", err)
	}
	if dst != acum {
		if err := os.Rename(dst, acum); err != nil {
			return nil, err
		}
	}
	if err := enlazarAcumulado(dir, acum); err != nil {
		return nil, err
	}
	if err := sincronizarVolcado(snap, acum, ""); err != nil {
		return nil, fmt.Errorf("syncing the frozen state to disk: %w", err)
	}
	if err := escribirSello(dir, h.Sello); err != nil {
		return nil, fmt.Errorf("sealing the frozen state: %w", err)
	}
	_ = os.Remove(filepath.Join(dir, marcaEnCurso))
	// Sin esperar al disco: el thaw asienta este directorio antes de cargar nada
	// (retirarSello), y hasta entonces repetirlo da lo mismo.
	if err := os.Remove(filepath.Join(dir, registroVolcado)); err != nil {
		return nil, err
	}
	return append(h.Datos, h.Vacias...), nil
}

// crearDelVMM crea ruta vacía y del usuario del VMM, como si la hubiera escrito
// él.
func crearDelVMM(ruta string, uid, gid int) error {
	f, err := os.OpenFile(ruta, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if os.Geteuid() != 0 {
		return nil
	}
	return f.Chown(uid, gid)
}

// nuevoDelVMM deja ruta vacía y del usuario del VMM, en lugar de lo que hubiera.
func nuevoDelVMM(ruta string, uid, gid int) error {
	if err := os.Remove(ruta); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return crearDelVMM(ruta, uid, gid)
}

// escribirDesde escribe en ruta, de tam bytes, los tramos datos leídos seguidos
// de r, y perfora vacias.
func escribirDesde(ctx context.Context, r io.Reader, ruta string, tam int64, datos, vacias []tramo) error {
	out, err := abrirPropio(ruta, os.O_RDWR)
	if err != nil {
		return err
	}
	defer out.Close()
	if fi, err := out.Stat(); err != nil {
		return err
	} else if fi.Size() < tam {
		if err := out.Truncate(tam); err != nil {
			return err
		}
	}
	b := bufsTrozo.Get().(*bufTrozo)
	defer bufsTrozo.Put(b)
	buf := b[:]
	for _, t := range datos {
		for off := t.ini; off < t.fin; {
			if err := ctx.Err(); err != nil {
				return err
			}
			b := buf[:min(int64(len(buf)), t.fin-off)]
			if _, err := io.ReadFull(r, b); err != nil {
				return err
			}
			if _, err := out.WriteAt(b, off); err != nil {
				return err
			}
			off += int64(len(b))
		}
	}
	for _, t := range vacias {
		if err := vaciar(out, t); err != nil {
			return err
		}
	}
	return nil
}

// registrar es recuperar hacia un registro: lo volcado en RAM, el sello s y el
// overlay quedan en el disco, sin tocar aún el volcado de antes.
func (m *Manager) registrar(ctx context.Context, v *volcadoRAM, mc *api.Machine, s sello) error {
	uid := m.uidJail()
	snap, err := v.abrir("snap.file", uid)
	if err != nil {
		return err
	}
	defer snap.Close()
	diff, err := v.abrir(memDiff, uid)
	if err != nil {
		return err
	}
	defer diff.Close()
	base, err := os.Open(mc.DiffBase)
	if err != nil {
		return err
	}
	defer base.Close()
	ts, err := tramosDe(diff)
	if err != nil {
		return fmt.Errorf("finding the diff's data: %w", err)
	}
	h := cabeceraRegistro{ID: mc.ID, Sello: s}
	if h.Datos, h.Vacias, err = separarVacias(ctx, diff, base, ts); err != nil {
		return err
	}
	fsnap, err := snap.Stat()
	if err != nil {
		return err
	}
	fdiff, err := diff.Stat()
	if err != nil {
		return err
	}
	h.Snap, h.Sello.MemBytes, h.Sello.At = fsnap.Size(), fdiff.Size(), time.Now()
	sha := sha256.New()
	if _, err := io.Copy(sha, io.NewSectionReader(snap, 0, h.Snap)); err != nil {
		return err
	}
	h.Sello.SnapSHA256 = hex.EncodeToString(sha.Sum(nil))
	overlay := m.overlayParaLeer(mc.ID)
	if h.Overlay, err = huellaDelOverlay(overlay); err != nil {
		return err
	}
	if _, err := os.Lstat(m.alm.acumuladoDiff(mc.ID)); err == nil {
		h.Sobre = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return escribirRegistro(ctx, m.dir(mc.ID), h, snap, diff, overlay)
}

// aplicarRegistrosPendientes pasa los que un corte dejó a medias. Con el VMM aún
// vivo y sin poder pasarlo, el registro se quita: reconcile lo reanuda y no se
// pierde nada. Sin VMM se queda, y el thaw lo vuelve a intentar.
func (m *Manager) aplicarRegistrosPendientes() {
	regs, _ := filepath.Glob(filepath.Join(filepath.Dir(m.dir("x")), "*", registroVolcado))
	for _, r := range regs {
		id := filepath.Base(filepath.Dir(r))
		_, err := m.aplicarRegistro(context.Background(), id)
		if err == nil {
			continue
		}
		log.Printf("warning: %s: couldn't finish its last freeze from its log: %v", shortID(id), err)
		// El que apuntó un freeze terminado (o el repuesto de su thaw) no tiene
		// nada que reanudar: el registro es la única copia de esa memoria.
		if pid := m.vmmVivoDe(id); pid > 0 && pid != pidCongeladoApuntado(filepath.Dir(r)) {
			if err := borrarRegistro(filepath.Dir(r)); err != nil {
				log.Printf("warning: %s: couldn't drop the freeze log either: %v", shortID(id), err)
			}
		}
	}
}

// asentarConRegistro es asentarCongelada con un registro: vuelve con él en el
// disco, y esperarSiguiente espera además a que esté pasado a su sitio.
func (m *Manager) asentarConRegistro(ctx context.Context, mc *api.Machine, dir string, v *volcadoRAM, previa *memoriaPrevia, sinAgente bool, traza *trazaFreeze) (int64, func(), error) {
	kernelSHA, err := m.kernelHash()
	if err != nil {
		log.Printf("warning: %s: could not hash the kernel for the seal: %v", mc.Name, err)
	}
	err = m.registrar(ctx, v, mc, sello{Cabecera: esquema.Cabecera{Schema: versionSello}, KernelSHA256: kernelSHA,
		VMM: m.vmmDe(mc), DiffBase: mc.DiffBase, SinAgente: sinAgente, Arch: runtime.GOARCH})
	traza.paso("registro")
	if err != nil {
		return 0, func() {}, fmt.Errorf("writing the freeze log: %w", err)
	}
	size := allocatedBytes(filepath.Join(dir, registroVolcado)) + allocatedBytes(m.alm.acumuladoDiff(mc.ID))
	return size, enParalelo(func() {
		// La máquina ya consta congelada: quien la pidió puede irse.
		ctx := context.WithoutCancel(ctx)
		nuevos, err := m.aplicarRegistro(ctx, mc.ID)
		if err != nil {
			log.Printf("warning: freeze %s: couldn't move its log into place, the next thaw will try again: %v", mc.Name, err)
			return
		}
		m.prepararSiguienteThaw(ctx, mc, dir, filepath.Join(dir, "mem.file"), previa, nuevos, true)
	}), nil
}
