package machine

// El sello de un volcado completo.
//
// Firecracker escribe snap.file y mem.file directamente, sin fichero temporal ni
// rename. Si el daemon muere a mitad de una congelación —un corte, el OOM
// killer— quedan dos ficheros que EXISTEN pero están a medias, y lo único que
// miraba reconcile era que existieran: marcaba la máquina warm, y el siguiente
// thaw cargaba un volcado truncado con un error que no señalaba a ninguna parte.
//
// La solución son dos marcas. Antes de volcar se deja volcado.en-curso; al
// terminar, cuando los ficheros ya están en su sitio, se escribe volcado.ok con
// el sha256 del estado y el tamaño de la memoria, y se retira la primera.
//
//   - en-curso sin ok: el volcado se interrumpió. No vale.
//   - ok: vale si el estado y el tamaño cuadran.
//   - ninguna de las dos: una máquina congelada antes de que esto existiera
//     (v0.8.0). Se acepta, que es lo que se hacía siempre; romperlas obligaría
//     a recrearlas. Pero solo si su FrozenAt es de antes: una congelada después
//     siempre deja una de las dos, y que falten las dos es que el disco perdió
//     algo (un corte que se llevó la marca en curso): no vale.
//
// El sha256 es del snap.file y no del mem.file por lo mismo que en los dorados:
// el estado pesa KiB y la memoria GiB, y hashear la memoria en cada thaw mataría
// los milisegundos que son la razón de ser del proyecto. Para la memoria basta
// el tamaño: un volcado truncado es, por definición, más corto.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/juan52878911/kindling/internal/digest"
	"github.com/juan52878911/kindling/internal/durable"
	"github.com/juan52878911/kindling/internal/esquema"
)

const (
	marcaEnCurso = "volcado.en-curso"
	marcaOK      = "volcado.ok"
)

// selloDesde es cuándo salió la primera versión que deja las marcas (v0.8.0,
// 308223b9): un volcado de después sin ninguna de las dos no se da por bueno.
var selloDesde = time.Date(2026, 9, 23, 5, 28, 42, 0, time.UTC)

// versionSello es la versión de volcado.ok (ver internal/esquema).
//
//	0: sin campo (v0.8-v0.20). Con los opcionales vmm y diff_base (v0.18) y
//	   sin_agente (v0.19), que un kling anterior ignora sin daño salvo
//	   diff_base, al que protege que state.json pase a 2 (manager.go).
//	1: lo mismo, con "schema": 1.
//	2: la memoria está comprimida en mem.lz4 (campo compressed). Solo esos
//	   sellos lo llevan; los demás siguen en 1.
//
// Súbela cuando un kling anterior fuera a dar por bueno un volcado que no
// sabría cargar: uno más nuevo no se descongela (se dice que hay que
// actualizar kling) y no se toca.
const versionSello = 1

type sello struct {
	esquema.Cabecera
	SnapSHA256 string    `json:"snap_sha256"`
	MemBytes   int64     `json:"mem_bytes"`
	At         time.Time `json:"at"`
	// KernelSHA256 es el vmlinux instalado al congelar (K2, como el de los
	// dorados en meta.json). Opcional: los sellos anteriores no lo llevan y se
	// descongelan igual (ver kernelDelVolcado).
	KernelSHA256 string `json:"kernel_sha256,omitempty"`
	// VMM es con qué VMM y versión se volcó ("firecracker 1.12.0"), como el
	// de los dorados (meta.go). Opcional: sin él no se compara.
	VMM string `json:"vmm,omitempty"`
	// DiffBase: el mem.file es un diferencial (solo las páginas escritas
	// desde el dorado) y este es el mem.file del dorado sobre el que va
	// (diff_volcado.go). Vacío: la RAM entera, como siempre.
	DiffBase string `json:"diff_base,omitempty"`
	// SinAgente: nadie escuchaba en el puerto del agente al congelar; el thaw
	// no resincroniza (mismo criterio que Snapshot.SinAgente) y sobrevive a un
	// reinicio del daemon.
	SinAgente bool `json:"sin_agente,omitempty"`
	// Arch es la arquitectura del host que volcó (runtime.GOARCH): otra no lo
	// carga (causaObsoletoEn). Opcional: sin él no se compara.
	Arch string `json:"arch,omitempty"`
	// Comprimido: la memoria está en mem.lz4 y mem.file queda vacío (esquema
	// 2, volcado_comprimido.go). MemBytes sigue siendo el tamaño de mem.file.
	Comprimido *comprimido `json:"compressed,omitempty"`
}

// Las operaciones de disco de las marcas, como variables para que un test simule
// un disco lleno o que falla (ENOSPC, EIO).
var (
	// Mover y no Renombrar (P2): las marcas se escriben durables
	// (escribirMarca), así que lo único que falta al moverlas es el rename y
	// el fsync del directorio.
	renombrarMarca = durable.Mover
	escribirMarca  = durable.Escribir
	leerMarca      = os.ReadFile
	sincronizarDir = sincronizarDirectorio
)

// volcadoEnCurso deja la marca de que empieza un volcado y retira el sello del
// anterior: a partir de aquí, lo que hubiera en disco deja de valer.
//
// O lo consigue o no toca nada. Antes borraba el sello y después creaba la
// marca, que necesita un inodo nuevo: con el disco lleno (ENOSPC) lo segundo
// fallaba tras lo primero, y sin ninguna de las dos volcadoValido lo tomaba por
// un volcado anterior a los sellos y lo daba por bueno. Si quien llamaba seguía
// (el thaw solo lo avisaba), el siguiente cargaba RAM vieja sobre un disco ya
// escrito. Ahora, con sello, el sello SE CONVIERTE en la marca: un rename, sin
// inodo nuevo, y con el fsync del directorio (durable.Renombrar) para que
// llegue al disco antes que nada de lo que venga después. Sin sello (ya estaba
// en curso, o un volcado anterior a los sellos) se escribe la marca como
// siempre; si eso falla, el error vuelve y no se ha borrado nada.
func volcadoEnCurso(dir string) error {
	ok, enCurso := filepath.Join(dir, marcaOK), filepath.Join(dir, marcaEnCurso)
	err := renombrarMarca(ok, enCurso)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := os.Stat(enCurso); err == nil {
		return nil
	}
	return escribirMarca(enCurso, []byte(time.Now().Format(time.RFC3339Nano)+"\n"), 0o600)
}

// retirarSello quita el sello del volcado de dir porque ya no vale: el
// invitado que salió de él reanudó y escribe en su disco. El volcado se queda
// (un thaw en diferencial sigue midiendo contra él), pero nadie lo vuelve a
// cargar: reconcile da por warm una running sin proceso con el volcado
// sellado.
//
// No basta con borrar el sello: sin sello ni FrozenAt, volcadoValido lo toma
// por un volcado anterior a los sellos y lo da por bueno. Se deja la marca de
// volcado en curso (volcadoEnCurso), que lo invalida igual que uno a medias
// hasta que el siguiente Freeze lo selle o un Stop lo borre. Es durable: la
// marca llega al disco antes de que el invitado vacíe el suyo.
func retirarSello(dir string) error { return volcadoEnCurso(dir) }

// invalidarVolcado retira el sello, y el registro, del volcado de dir antes de reanudar a un
// invitado que quedó en pausa: en cuanto corra, esa memoria ya no es la de su
// disco. Donde no hay nada que se pueda restaurar no escribe, y así con el disco
// lleno la máquina se reanuda igual. El directorio se sincroniza siempre: el sello
// puede faltar por un rename que no llegó al disco (el daemon murió antes de su
// fsync), y un corte del host lo devolvería.
func invalidarVolcado(dir string) error {
	_, err := os.Lstat(filepath.Join(dir, marcaOK))
	if !errors.Is(err, os.ErrNotExist) || !errors.Is(volcadoValido(dir, nil), errVolcadoIncompleto) {
		if err := retirarSello(dir); err != nil {
			return err
		}
		if err := borrarRegistro(dir); err != nil {
			return err
		}
	}
	return sincronizarDir(dir)
}

// selladoOEnDuda dice si el volcado de dir lleva sello, o registro, y vale o no
// se pudo comprobar (un EIO pasajero, un sello de un kling más nuevo). Reanudar a
// un invitado por esa duda dejaría su memoria vieja sellada junto a un disco que
// avanza.
func selladoOEnDuda(dir string, congelada *time.Time) bool {
	if errors.Is(volcadoValido(dir, congelada), errVolcadoIncompleto) {
		return false
	}
	if _, err := os.Lstat(filepath.Join(dir, marcaOK)); !errors.Is(err, os.ErrNotExist) {
		return true
	}
	// Dudar solo de un registro que existe: con otro fallo (sin descriptores
	// libres, por ejemplo), una máquina en pausa sin sello contaba como sellada
	// y perdía su RAM.
	if _, err := os.Lstat(filepath.Join(dir, registroVolcado)); errors.Is(err, os.ErrNotExist) {
		return false
	}
	hay, err := registroValido(dir)
	return hay || err != nil
}

// restaurarSello deshace retirarSello cuando el volcado no llegó a cargarse
// (el VMM rechazó el LoadSnapshot): la marca en curso que dejó el rename ES el
// sello de antes, y vuelve a su sitio. Si la marca no lleva un sello (el
// volcado era anterior a los sellos), se retira y queda como estaba. Un sello
// se reconoce por su sha y no por "schema", que los de v0.8-v0.20 no llevan.
func restaurarSello(dir string) error {
	ok, enCurso := filepath.Join(dir, marcaOK), filepath.Join(dir, marcaEnCurso)
	// Con el sello en su sitio no hay nada que devolver: un corte al congelar
	// (entre sellar y borrar la marca) deja además una marca con el sello
	// ANTERIOR, que no puede pisar al bueno.
	if _, err := os.Lstat(ok); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := leerMarca(enCurso)
	if err != nil {
		return err
	}
	var s sello
	if json.Unmarshal(raw, &s) != nil || s.SnapSHA256 == "" {
		return os.Remove(enCurso)
	}
	return renombrarMarca(enCurso, ok)
}

// errorDelVMM dice si err es la respuesta de error del VMM (fc.Client los
// escribe todos como "firecracker MÉTODO RUTA: …"), y no un fallo de
// transporte o un plazo, tras el que no se sabe qué llegó a hacer.
func errorDelVMM(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "firecracker ")
}

// sellarVolcado escribe el sello cuando snap.file y mem.file ya están completos
// y en su sitio, y retira la marca de volcado en curso. kernelSHA es el
// sha256 del vmlinux instalado y vmm el VMM que volcó; vacíos, el sello no
// los lleva. diffBase, si el mem.file es un diferencial, es su base
// (diff_volcado.go).
func sellarVolcado(dir, kernelSHA, vmm, diffBase string, sinAgente bool) error {
	p, err := prepararSello(dir, kernelSHA, vmm, diffBase, sinAgente)
	if err != nil {
		return err
	}
	return publicarSello(dir, p)
}

// prepararSello es sellarVolcado hasta el rename: el sello, ya en disco pero sin
// su nombre, que no dice nada de nadie. Así va a la vez que los datos, y
// publicarlo espera a que estén a salvo.
func prepararSello(dir, kernelSHA, vmm, diffBase string, sinAgente bool) (*durable.Preparado, error) {
	snapSHA, err := digest.File(filepath.Join(dir, "snap.file"))
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(filepath.Join(dir, "mem.file"))
	if err != nil {
		return nil, err
	}
	b, _ := json.Marshal(sello{Cabecera: esquema.Cabecera{Schema: versionSello}, SnapSHA256: snapSHA, MemBytes: fi.Size(),
		At: time.Now(), KernelSHA256: kernelSHA, VMM: vmm, DiffBase: diffBase, SinAgente: sinAgente, Arch: runtime.GOARCH})
	return durable.Preparar(filepath.Join(dir, marcaOK), b, 0o600)
}

func publicarSello(dir string, p *durable.Preparado) error {
	if err := p.Publicar(); err != nil {
		return err
	}
	// Un mem.lz4 de antes (un corte entre su rename y su sello) ya no es de
	// este volcado.
	if err := os.Remove(filepath.Join(dir, memComprimida)); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("warning: could not remove a stale %s: %v", memComprimida, err)
	}
	return os.Remove(filepath.Join(dir, marcaEnCurso))
}

// escribirSello escribe s como sello de dir, durable.
func escribirSello(dir string, s sello) error {
	b, _ := json.Marshal(s)
	return durable.Escribir(filepath.Join(dir, marcaOK), b, 0o600)
}

// sincronizarVolcado lleva a disco snap.file, mem.file y el overlay antes del
// sello o del meta. Éstos son durables (durable.Escribir), pero los ficheros
// del volcado los escribió el VMM y seguían en la caché de página: tras un
// corte de luz quedaba un sello que daba por bueno un mem.file con huecos o
// un overlay a medias. Va con la máquina ya muerta o reanudada, nunca en la
// pausa. Los que no existen se saltan.
//
// Con barrera (durable.Ordenar) y no con un F_FULLFSYNC por fichero: lo
// que importa es que lleguen al disco antes que el sello o el meta, y el
// F_FULLFSYNC con el que acaba ese durable.Escribir los asienta a todos. En
// macOS son ~5 ms por F_FULLFSYNC; una por congelación, no cuatro.
//
// snap y mem son del daemon (recuperados de la jaula con comprobación), y
// mem.file puede ser un enlace suyo al almacén (diff_volcado.go): se siguen.
// El overlay puede estar en un directorio del VMM: sin seguir enlaces (un
// enlace se salta, el overlay de verdad lo da overlayParaLeer) y solo un
// fichero regular.
//
// Cada sistema de ficheros por su lado: snap está en la raíz de datos, y mem y el
// overlay suelen estar en el almacén.
func sincronizarVolcado(snap, mem, overlay string) error {
	var errMem error
	esperarMem := enParalelo(func() { errMem = ordenarFichero(mem, 0, durable.Ordenar) })
	errSnap := ordenarFichero(snap, 0, durable.Ordenar)
	errOverlay := ordenarFichero(overlay, syscall.O_NOFOLLOW, durable.Ordenar)
	esperarMem()
	if errors.Is(errOverlay, syscall.ELOOP) {
		errOverlay = nil
	}
	return errors.Join(errSnap, errMem, errOverlay)
}

// sincronizarFichero asienta ruta en el disco físico por sí solo (File.Sync:
// F_FULLFSYNC en macOS), para cuando no le sigue ninguna escritura durable.
func sincronizarFichero(ruta string, flag int) error {
	return ordenarFichero(ruta, flag, (*os.File).Sync)
}

func ordenarFichero(ruta string, flag int, sync func(*os.File) error) error {
	if ruta == "" {
		return nil
	}
	f, err := os.OpenFile(ruta, os.O_RDONLY|syscall.O_NONBLOCK|flag, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return err
	}
	if err := sync(f); err != nil {
		return fmt.Errorf("fsync %s: %w", filepath.Base(ruta), err)
	}
	return nil
}

// borrarVolcadoParcial retira lo que dejó un volcado que falló a medias: el
// snap.file y el mem.file que Firecracker llegó a escribir (en la raíz de su
// chroot si está enjaulada, en dir si no) y la marca de volcado en curso. En
// dir se borran siempre: enjaulada, ahí sigue el volcado del último thaw, que
// no describe este disco y que sin la marca pasaría por bueno. La
// máquina sigue running, así que nada de esto vale ni lo recogería nadie:
// reconcile y el GC solo miran las warm, y un mem.file del tamaño de la RAM se
// quedaba ahí hasta el rm. Lo que no se pueda borrar se avisa y no bloquea.
func (m *Manager) borrarVolcadoParcial(id string, jailed bool, dir string) {
	queda := false
	for _, f := range []string{"snap.file", "mem.file", memDiff} {
		var err error
		if jailed {
			err = borrarEnJail(m.jailRoot(id), "/"+f)
		}
		if rerr := os.Remove(filepath.Join(dir, f)); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			err = errors.Join(err, rerr)
			queda = true
		}
		if err != nil {
			log.Printf("warning: %s: could not remove the partial %s of a failed freeze: %v", id[:12], f, err)
		}
	}
	if !queda {
		_ = os.Remove(filepath.Join(dir, marcaEnCurso))
	}
}

// borrarVolcado retira el volcado entero de la máquina id —estado, memoria,
// diferencial, la memoria reconstruida de un thaw, sus marcas y su espejo en
// el almacén— cuando ya no lo va a cargar nadie (Stop). Lo que no se pueda
// borrar se avisa y no bloquea.
func (m *Manager) borrarVolcado(id string) {
	dir := m.dir(id)
	for _, f := range []string{"snap.file", "mem.file", memComprimida, memDiff, memFull, marcaOK, marcaEnCurso, registroVolcado} {
		if err := os.Remove(filepath.Join(dir, f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("warning: %s: could not remove its %s: %v", shortID(id), f, err)
		}
	}
	m.borrarMemoriaAlmacen(id)
}

// errVolcadoIncompleto es que el volcado no se puede usar.
var errVolcadoIncompleto = errors.New("the frozen state is incomplete")

// volcadoValido dice si el volcado de dir se puede restaurar. congelada es
// el FrozenAt de la máquina (nil si no consta): de después de selloDesde, el
// volcado tiene que llevar sello.
//
// Solo errVolcadoIncompleto dice que no sirve. Cualquier otro error es que no se
// pudo mirar (EMFILE, EIO) o que es de un kling más nuevo: nadie borra por él.
func volcadoValido(dir string, congelada *time.Time) error {
	if hay, err := registroValido(dir); hay || err != nil {
		return err
	}
	falta := func(f string) error {
		if _, err := os.Stat(filepath.Join(dir, f)); errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s is missing", errVolcadoIncompleto, f)
		} else if err != nil {
			return err
		}
		return nil
	}
	if err := falta("snap.file"); err != nil {
		return err
	}
	raw, err := leerMarca(filepath.Join(dir, marcaOK))
	// Un sello comprimido (volcado_comprimido.go) no tiene mem.file: lo
	// comprueba más abajo, contra mem.lz4.
	if err != nil || leerSelloDe(raw).Comprimido == nil {
		if err := falta("mem.file"); err != nil {
			return err
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(filepath.Join(dir, marcaEnCurso)); err == nil {
			return fmt.Errorf("%w: the freeze was interrupted before it finished writing", errVolcadoIncompleto)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if congelada != nil && congelada.After(selloDesde) {
			return fmt.Errorf("%w: it was frozen on %s by a version that seals its freezes, and the seal is missing",
				errVolcadoIncompleto, congelada.Format(time.RFC3339))
		}
		return nil // anterior a los sellos
	}
	if err != nil {
		return err
	}
	// De un kling más nuevo: no está incompleto, y no se sabe cargar. Es un
	// *esquema.ErrMasNuevo, no errVolcadoIncompleto, para que nadie lo trate
	// como basura (gc.go lo conserva).
	if _, err := esquema.Comprobar(filepath.Join(dir, marcaOK), raw, versionSelloComprimido); esquema.EsMasNuevo(err) {
		return err
	}
	var s sello
	if err := json.Unmarshal(raw, &s); err != nil {
		return fmt.Errorf("%w: unreadable seal: %v", errVolcadoIncompleto, err)
	}

	if s.Comprimido != nil {
		// Solo el tamaño, como con mem.file: la estructura y las sumas de
		// cada bloque se comprueban al descomprimir (empezarDescompresion).
		if err := falta(memComprimida); err != nil {
			return err
		}
		fi, err := os.Stat(filepath.Join(dir, memComprimida))
		if err != nil {
			return err
		}
		if s.Schema < versionSelloComprimido || fi.Size() != s.Comprimido.Bytes {
			return fmt.Errorf("%w: the compressed memory dump is %d bytes and should be %d", errVolcadoIncompleto, fi.Size(), s.Comprimido.Bytes)
		}
	} else if fi, err := os.Stat(filepath.Join(dir, "mem.file")); err != nil {
		return err
	} else if fi.Size() != s.MemBytes {
		return fmt.Errorf("%w: the memory dump is %d bytes and should be %d", errVolcadoIncompleto, fi.Size(), s.MemBytes)
	}
	got, err := digest.File(filepath.Join(dir, "snap.file"))
	if err != nil {
		return err
	}
	if got != s.SnapSHA256 {
		return fmt.Errorf("%w: the state file changed after it was frozen", errVolcadoIncompleto)
	}
	return nil
}

// kernelDelVolcado es el kernel_sha256 del sello de dir, o "" si el sello no
// existe, no se lee o es anterior al campo: en todos esos casos no hay nada
// con qué comparar y el thaw sigue como siempre. Se llama tras volcadoValido,
// que ya rechazó los sellos ilegibles.
func kernelDelVolcado(dir string) string { return leerSello(dir).KernelSHA256 }

// vmmDelVolcado es el VMM grabado en el sello de dir, o "" si no consta.
func vmmDelVolcado(dir string) string { return leerSello(dir).VMM }

// leerSello lee el sello de dir; vacío si no hay o no se lee.
func leerSello(dir string) sello {
	raw, err := os.ReadFile(filepath.Join(dir, marcaOK))
	if err != nil {
		return sello{}
	}
	return leerSelloDe(raw)
}

func leerSelloDe(raw []byte) sello {
	var s sello
	_ = json.Unmarshal(raw, &s)
	return s
}

// plazoVolcado es cuánto se le deja a Firecracker para volcar (Snapshot) o
// cargar (LoadSnapshot) la memoria de una microVM de memMiB: 10 s fijos más
// 20 s por GiB, y nunca menos de los 30 s que ya tenía toda petición.
//
// El tope plano de 30 s del cliente (F-01) cortaba un volcado de 4 GiB sobre
// un disco lento. Cortar no para a Firecracker: el Freeze se daba por fallido
// y reanudaba mientras el VMM seguía escribiendo un mem.file que nadie iba a
// usar, con la marca de volcado en curso puesta hasta el siguiente Remove.
// 20 s/GiB son ~50 MiB/s, un disco malo; un volcado que no cabe en eso no es
// lento, está colgado, y ahí sí conviene rendirse.
//
// memMiB es el tamaño de la VM tal y como la ve Firecracker: con techo de
// resize es MemMaxMiB (ver boot), no MemMiB. Quien llama pasa el mayor.
func plazoVolcado(memMiB int) time.Duration {
	return max(30*time.Second, 10*time.Second+time.Duration(memMiB)*20*time.Second/1024)
}

// plazoVolcadoDorado es plazoVolcado para el commit de un dorado (C9-19): 60 s
// más 50 s por GiB, ~20 MiB/s. Al volcado de un dorado se llega tras pagar la
// carga entera (un modelo de varios GiB, minutos), y un volumen degradado o
// compartido por debajo de los ~50 MiB/s de plazoVolcado lo tiraba por plazo
// con la carga ya hecha. Un VMM colgado de verdad se detecta más tarde, pero
// el commit no retiene a nadie más mientras tanto: la plantilla está pausada
// y es suya. Un congelado (Freeze) y el temporal de un fork siguen con
// plazoVolcado: ahí sí espera quien lo pidió.
func plazoVolcadoDorado(memMiB int) time.Duration {
	return max(plazoVolcado(memMiB), 60*time.Second+time.Duration(memMiB)*50*time.Second/1024)
}
