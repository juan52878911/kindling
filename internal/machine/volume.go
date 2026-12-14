package machine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/juan52878911/kindling/internal/durable"
	"github.com/juan52878911/kindling/pkg/api"
	"github.com/juan52878911/kindling/pkg/lazyre"
)

// reVolume acota el nombre: es un componente de ruta.
var reVolume = lazyre.New(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// defaultVolumeMount es dónde se monta un volumen si no se dice otra cosa.
const defaultVolumeMount = "/data"

// defaultVolumeMiB es el tamaño lógico por defecto. Al ser disperso, lo que
// ocupa de verdad es solo lo que se escriba.
const defaultVolumeMiB = 1024

func (m *Manager) volumesDir() string         { return filepath.Join(m.root, "volumes") }
func (m *Manager) volumePath(n string) string { return filepath.Join(m.volumesDir(), n+".ext4") }

// volumeLabelsPath guarda las etiquetas del volumen n junto a él. El nombre
// no lleva puntos (reVolume), así que no se confunde con un volumen.
func (m *Manager) volumeLabelsPath(n string) string {
	return filepath.Join(m.volumesDir(), n+".labels.json")
}

// Topes de las etiquetas de un volumen: son metadatos, no un almacén.
const (
	maxEtiquetasVolumen = 32
	maxClaveEtiqueta    = 128
	maxValorEtiqueta    = 4096
)

func validarEtiquetasVolumen(labels map[string]string) error {
	if len(labels) > maxEtiquetasVolumen {
		return peticionInvalida("too many volume labels: %d (at most %d)", len(labels), maxEtiquetasVolumen)
	}
	for k, v := range labels {
		if k == "" || len(k) > maxClaveEtiqueta || len(v) > maxValorEtiqueta {
			return peticionInvalida("volume label %q: the key is 1-%d bytes and the value at most %d", k, maxClaveEtiqueta, maxValorEtiqueta)
		}
	}
	return nil
}

// leerEtiquetasVolumen son las etiquetas guardadas de n (nil sin ellas: un
// volumen de antes o creado sin ninguna).
func (m *Manager) leerEtiquetasVolumen(n string) map[string]string {
	b, err := os.ReadFile(m.volumeLabelsPath(n))
	if err != nil {
		return nil
	}
	var l map[string]string
	if json.Unmarshal(b, &l) != nil || len(l) == 0 {
		return nil
	}
	return l
}

// CreateVolume crea un volumen vacío formateado en ext4.
func (m *Manager) CreateVolume(ctx context.Context, name string, sizeMiB int) (*api.Volume, error) {
	return m.CreateVolumeLabeled(ctx, name, sizeMiB, nil)
}

// CreateVolumeLabeled es CreateVolume con etiquetas: quien lo creó (compose
// pone su proyecto), para que nadie más lo tome por suyo al borrar.
func (m *Manager) CreateVolumeLabeled(ctx context.Context, name string, sizeMiB int, labels map[string]string) (*api.Volume, error) {
	if !reVolume.MatchString(name) {
		return nil, marcado(ErrInvalidName, "invalid volume name %q: lowercase letters, digits, hyphen and underscore", name)
	}
	if err := validarEtiquetasVolumen(labels); err != nil {
		return nil, err
	}
	if sizeMiB <= 0 {
		sizeMiB = defaultVolumeMiB
	}
	if sizeMiB > 64<<10 {
		return nil, peticionInvalida("size too large: %d MiB", sizeMiB)
	}
	if err := os.MkdirAll(m.volumesDir(), 0o755); err != nil {
		return nil, err
	}
	path := m.volumePath(name)
	// Reservado ANTES de mirar si existe: dos creates a la vez pasaban los dos
	// el Stat y el segundo rename tapaba el volumen del primero, o renombraba
	// el .tmp que el otro aún formateaba.
	soltar, err := m.reservarOperacion(name, opCrear)
	if err != nil {
		return nil, err
	}
	defer soltar()
	if _, err := os.Stat(path); err == nil {
		return nil, marcado(os.ErrExist, "volume %q already exists", name)
	}

	// Se construye en un temporal propio y se renombra con durable.Renombrar
	// (fsync del fichero + rename + fsync del directorio): existir tiene que
	// implicar estar formateado Y en disco. Un fichero a medias se montaría
	// mal dentro del invitado y el fallo aparecería allí, no aquí; y un rename
	// sin fsync puede no sobrevivir a un corte de luz aunque parezca que ya
	// ocurrió. Acaba en .tmp para que barrerTmpVolumenes lo recoja si el
	// daemon muere a medias.
	f, err := os.CreateTemp(m.volumesDir(), name+".ext4.*.tmp")
	if err != nil {
		return nil, err
	}
	tmp := f.Name()
	f.Close()
	if err := createVolumeImage(ctx, tmp, sizeMiB); err != nil {
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("formatting volume: %w", err)
	}
	// Las etiquetas van antes que el volumen: existir implica tenerlas. Sin
	// ninguna, se quita la que pudiera quedar de un volumen anterior con el
	// mismo nombre (un daemon muerto entre las dos retiradas).
	if err := m.escribirEtiquetasVolumen(name, labels); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	if err := durable.Renombrar(tmp, path); err != nil {
		_ = os.Remove(tmp)
		_ = os.Remove(m.volumeLabelsPath(name))
		return nil, err
	}
	// El VMM corre sin privilegios y tiene que poder ESCRIBIR el fichero: un
	// volumen de solo lectura no serviría de nada.
	//
	// Solo el fichero, y no el directorio entero como antes: el recorrido se
	// llevaba también volumes/ —que restringirRaiz deja de root— y, desde que
	// existen, volumes/snapshots/, que tiene que seguir siendo solo de root
	// para que un VMM comprometido no pueda reescribir el pasado de nadie.
	m.permisosVolumen(path)
	return m.statVolume(name)
}

// escribirEtiquetasVolumen guarda las etiquetas de n, o quita las que haya
// si no lleva ninguna.
func (m *Manager) escribirEtiquetasVolumen(n string, labels map[string]string) error {
	if len(labels) == 0 {
		if err := os.Remove(m.volumeLabelsPath(n)); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, err := json.Marshal(labels)
	if err != nil {
		return err
	}
	return durable.Escribir(m.volumeLabelsPath(n), b, 0o600)
}

// Volumes lista los volúmenes con su ocupación real y quién los usa.
func (m *Manager) Volumes() []*api.Volume {
	entries, err := os.ReadDir(m.volumesDir())
	if err != nil {
		return nil
	}
	inUse := m.volumeUsers()

	var out []*api.Volume
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".ext4")
		if !ok || e.IsDir() {
			continue
		}
		v, err := m.statVolume(name)
		if err != nil {
			continue
		}
		v.UsedBy = inUse[name].all()
		v.Snapshots = m.contarSnapshots(name)
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (m *Manager) statVolume(name string) (*api.Volume, error) {
	if !reVolume.MatchString(name) {
		return nil, fmt.Errorf("invalid volume name %q", name)
	}
	fi, err := os.Stat(m.volumePath(name))
	if err != nil {
		return nil, fmt.Errorf("volume %q not found", name)
	}
	return &api.Volume{
		Name:      name,
		Path:      m.volumePath(name),
		SizeBytes: fi.Size(),
		// Lo asignado de verdad, que con un fichero disperso no tiene nada que
		// ver con el tamaño lógico: un volumen de 2 GiB recién creado ocupa
		// kilobytes.
		UsedBytes: allocatedBytes(m.volumePath(name)),
		Labels:    m.leerEtiquetasVolumen(name),
	}, nil
}

// volumeUsers dice qué máquinas tienen montado cada volumen, y cómo.
//
// Distinguir lectores de escritores no es un adorno: es lo que decide si una
// máquina más puede montarlo. Ver resolveVolume.
type volumeUse struct {
	readers []string
	// writers es una lista y no un solo nombre aunque solo pueda haber uno: si
	// alguna vez hay dos, es una anomalía que hay que VER, no una que colapsar
	// en un nombre. Reportar de menos convierte un estado imposible en un
	// informe tranquilizador.
	writers []string
}

func (u volumeUse) all() []string {
	out := make([]string, 0, len(u.writers)+len(u.readers))
	for _, w := range u.writers {
		out = append(out, w+" (escritura)")
	}
	return append(out, u.readers...)
}

// reservaVolumen es un volumen comprometido por una maquina que TODAVIA no esta
// en byID.
//
// Sin esto habia una ventana real entre comprobar y publicar: dos arranques
// simultaneos —un `kling run -volume` desde el CLI y un scaleOut del gateway—
// veian los DOS "cero escritores", y los dos montaban el mismo ext4 en
// escritura. El sintoma no es un error: es corrupcion del sistema de ficheros
// del usuario, que aparece mucho despues como un EBADMSG.
type reservaVolumen struct {
	// maquina es el ID de quien reservo. Es tambien la llave para soltarla, y
	// permite ignorar la reserva en cuanto esa maquina llega a byID, para no
	// contarla dos veces.
	maquina  string
	nombre   string // el nombre legible, para los mensajes de error
	soloLect bool
	// desc sustituye a "<nombre> (starting)" en los mensajes. La usan las
	// reservas sintéticas de snapshot y restore, que no son una máquina.
	desc string
	// sinUso: la reserva solo excluye a otras operaciones de snapshot sobre el
	// volumen y no cuenta como usuaria (borrar un snapshot no toca el disco
	// que montan las máquinas).
	sinUso bool
}

// volumeUsers da los usuarios de cada volumen, tomando el cerrojo.
func (m *Manager) volumeUsers() map[string]volumeUse {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.volumeUsersLocked()
}

// volumeUsersLocked es lo mismo para quien ya tiene el cerrojo. Cuenta las
// maquinas vivas Y las reservas, que es lo que cierra la ventana.
func (m *Manager) volumeUsersLocked() map[string]volumeUse {
	out := map[string]volumeUse{}
	for _, mc := range m.byID {
		if !usaSusVolumenes(mc) {
			continue
		}
		for _, v := range mc.Volumes {
			u := out[v.Name]
			if v.ReadOnly {
				u.readers = append(u.readers, mc.Name)
			} else {
				u.writers = append(u.writers, mc.Name)
			}
			out[v.Name] = u
		}
	}

	// Las reservas: una maquina a medio arrancar YA cuenta como usuaria. Las de
	// quien ya se contó arriba se saltan, o el mismo volumen aparecería dos
	// veces y el mensaje de error nombraría a la misma maquina como dos
	// escritores. Las de una que está en byID sin contar (una failed que se
	// descongela, ver readmitirVolumenes) sí cuentan: son lo único que la
	// cubre mientras dura su thaw.
	for nombre, rs := range m.volReservas {
		u := out[nombre]
		for _, r := range rs {
			if mc, ya := m.byID[r.maquina]; ya && usaSusVolumenes(mc) || r.sinUso {
				continue
			}
			quien := r.nombre + " (starting)"
			if r.desc != "" {
				quien = r.desc
			}
			if r.soloLect {
				u.readers = append(u.readers, quien)
			} else {
				u.writers = append(u.writers, quien)
			}
		}
		out[nombre] = u
	}
	return out
}

// usaSusVolumenes dice si una máquina de byID cuenta como usuaria de sus
// volúmenes. Una tumba con PID es un rm cuyo VMM sobrevivió al SIGKILL: sigue
// escribiendo en sus volúmenes aunque figure stopped (borrado.go, M5).
func usaSusVolumenes(mc *api.Machine) bool {
	return !(mc.State == api.StateStopped || mc.State == api.StateFailed) || esTumba(mc) && mc.PID != 0
}

// reservarVolumenes comprueba Y reserva en la MISMA seccion critica.
//
// Ahi esta todo el arreglo: mientras se sostiene el cerrojo, nadie mas puede
// mirar y decidir. Lo lento —el e2fsck, el formateo del overlay, el arranque—
// queda FUERA, que es por lo que la ventana existia.
func (m *Manager) reservarVolumenes(req api.RunRequest, id, nombre string) ([]resolvedVolume, error) {
	if len(req.VolumeSet()) == 0 {
		return nil, nil
	}
	if nombre == "" {
		nombre = id
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	vols, err := comprobarVolumenes(m, req, m.volumeUsersLocked())
	if err != nil {
		return nil, err
	}
	if err := m.adjudicarVolumenesLocked(vols); err != nil {
		return nil, err
	}
	if m.volReservas == nil {
		m.volReservas = map[string][]reservaVolumen{}
	}
	for _, v := range vols {
		m.volReservas[v.name] = append(m.volReservas[v.name],
			reservaVolumen{maquina: id, nombre: nombre, soloLect: v.readOnly})
	}
	return vols, nil
}

// soltarReservas quita lo reservado por una maquina.
//
// Se llama SIEMPRE al salir, con defer. Si la maquina llego a byID, byID ya la
// cubre; si no llego —fallo el arranque, el disco estaba lleno—, la reserva no
// puede quedarse bloqueando el volumen para siempre.
func (m *Manager) soltarReservas(id string) {
	if id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var soltados []string
	for nombre, rs := range m.volReservas {
		quedan := rs[:0]
		for _, r := range rs {
			if r.maquina != id {
				quedan = append(quedan, r)
			}
		}
		if len(quedan) < len(rs) {
			soltados = append(soltados, nombre)
		}
		if len(quedan) == 0 {
			delete(m.volReservas, nombre)
		} else {
			m.volReservas[nombre] = quedan
		}
	}
	// Un arranque que falló no deja el disco en manos del VMM; uno que llegó
	// a byID lo conserva, porque ahí ya cuenta como escritor.
	m.ajustarDuenosLocked(soltados)
}

// readmitirVolumenes vuelve a admitir los volúmenes de una máquina failed que
// se va a descongelar de su volcado, como reclamarParada los de una parada:
// nadie más puede tenerlos en escritura (ni leerlos, si ella escribe), y
// recuperan el dueño que les toca.
//
// La máquina sigue failed (y sin contar como usuaria) hasta que el thaw
// acaba, así que comprobar no basta: deja una reserva a su nombre, en la
// misma sección crítica, que el llamador suelta con soltarReservas al
// terminar (con éxito ya cuenta como running; si no, vuelve a no contar).
//
// Antes, la cuota del dueño: una failed no cuenta como máquina ni como
// memoria (cuentaActiva), y descongelada vuelve a contar entera. Se decide
// aquí, en la misma sección crítica, como en reclamarParada.
func (m *Manager) readmitirVolumenes(mc *api.Machine) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.cuotaExcedidaLocked(mc.Labels[api.LabelOwner], UsoCuota{
		Maquinas: 1, MemMiB: memCuota(mc.MemMiB, mc.MemMaxMiB)}, mc.ID); err != nil {
		return err
	}
	if len(mc.Volumes) == 0 {
		return nil
	}
	vols, err := comprobarVolumenes(m, api.RunRequest{Volumes: mc.Volumes}, m.volumeUsersLocked())
	if err != nil {
		return err
	}
	if err := m.adjudicarVolumenesLocked(vols); err != nil {
		return err
	}
	if m.volReservas == nil {
		m.volReservas = map[string][]reservaVolumen{}
	}
	for _, v := range vols {
		m.volReservas[v.name] = append(m.volReservas[v.name],
			reservaVolumen{maquina: mc.ID, nombre: mc.Name, soloLect: v.readOnly})
	}
	return nil
}

// nombresVolumenes son los nombres de unos volúmenes montados.
func nombresVolumenes(vs []api.VolumeAttachment) []string {
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.Name)
	}
	return out
}

// adjudicarVolumenesLocked da a cada volumen admitido el dueño que le toca
// (duenoVolumen): el usuario del VMM al que lo monta en escritura, que es el
// único que lo tiene; root a uno que se monta de solo lectura, aunque lo haya
// dejado del VMM un escritor que murió sin pasar por aquí. Es lo que impide
// que el VMM de un lector lo abra en escritura (M2). Si no se puede, no se
// admite: arrancar sin ello sería montar «ro» un disco que el VMM puede
// escribir. Deshace lo que ya hubiera cedido.
func (m *Manager) adjudicarVolumenesLocked(vols []resolvedVolume) error {
	for i, v := range vols {
		if err := m.duenoVolumen(v.path, !v.readOnly); err != nil {
			for _, w := range vols[:i] {
				if !w.readOnly {
					_ = m.duenoVolumen(w.path, false)
				}
			}
			return err
		}
	}
	return nil
}

// RemoveVolume borra un volumen, salvo que alguien lo esté usando.
//
// La comprobación no es cortesía: borrar el fichero bajo una microVM que lo
// tiene montado le corrompe el sistema de ficheros sin avisar.
//
// Con snapshots se niega salvo conSnapshots: son la única copia de su pasado, y
// perderlos de paso al borrar el volumen es justo lo que no se puede deshacer.
func (m *Manager) RemoveVolume(name string, conSnapshots bool) error {
	// El nombre llega de la URL: sin validarlo, "../images/min" borraba la
	// imagen base de todas las capas.
	if !reVolume.MatchString(name) {
		return marcado(ErrInvalidName, "invalid volume name %q", name)
	}
	// La comprobacion y la retirada van bajo el MISMO cerrojo. Mirar primero y
	// borrar despues dejaba una ventana en la que una microVM podia empezar a
	// usar el volumen justo en medio, y borrar el fichero bajo una que lo tiene
	// montado le corrompe el sistema de ficheros sin un solo error.
	//
	// Bajo el cerrojo solo se APARTA (un rename a la papelera); borrarlo,
	// que en un volumen de GiB (y sus snapshots) es liberar todos sus
	// bloques, va después, sin él (P9): antes, ps, run y thaw esperaban al
	// disco. Ya fuera de volumes/, nadie puede volver a montarlo.
	var aBorrar []string
	defer func() {
		for _, p := range aBorrar {
			if err := borrarApartado(p); err != nil {
				log.Printf("volume rm %s: couldn't delete %s (vaciarPapelera retries): %v", name, filepath.Base(p), err)
			}
		}
	}()
	m.mu.Lock()
	defer m.mu.Unlock()

	if op := m.operacionEnCursoLocked(name); op != "" {
		return &api.StatusError{Code: http.StatusConflict,
			Message: fmt.Sprintf("volume %q is %s: try again when it finishes", name, op)}
	}
	if users := m.volumeUsersLocked()[name].all(); len(users) > 0 {
		return marcado(ErrVolumenEnUso, "volume %q is used by %d machine(s): %s",
			name, len(users), strings.Join(users, ", "))
	}
	// Las paradas también: no lo están usando, pero lo llevan puesto y su
	// próximo `kling start` lo necesita. Borrarlo debajo de ellas perdía sus
	// datos sin una palabra y dejaba la máquina sin poder arrancar. Las
	// plantillas no: congelan con los volúmenes desmontados (Commit), y el
	// flujo de compose (down -v y up) los vuelve a crear vacíos debajo de las
	// suyas.
	if paradas := m.paradasConVolumenLocked(name); len(paradas) > 0 {
		return marcado(ErrVolumenEnUso, "volume %q is attached to %d stopped machine(s), which need it to start again: %s. "+
			"Remove them first (kling rm <name>)", name, len(paradas), strings.Join(paradas, ", "))
	}
	if n := m.contarSnapshots(name); n > 0 && !conSnapshots {
		return &api.StatusError{Code: http.StatusConflict, Message: fmt.Sprintf(
			"volume %q has %d snapshot(s): remove them first (kling volume rm %s@<snapshot>)\n"+
				"or remove everything with:  kling volume rm -snapshots %s", name, n, name, name)}
	}
	// Las etiquetas se van antes que el volumen: si el daemon muere entre
	// las dos, queda un volumen sin dueño (nadie lo borra por suyo) y no unas
	// etiquetas que adopte el próximo volumen con ese nombre.
	if err := os.Remove(m.volumeLabelsPath(name)); err != nil && !os.IsNotExist(err) {
		return err
	}
	apartado, errVol := m.aLaPapelera(m.volumePath(name), "vol-"+name)
	if errVol != nil && !os.IsNotExist(errVol) {
		return errVol
	}
	if apartado != "" {
		aBorrar = append(aBorrar, apartado)
	}
	sinSnaps := true
	if conSnapshots {
		// RemoveAll no sigue enlaces simbólicos, y el nombre ya está validado:
		// no puede salirse de volumes/snapshots/.
		if _, err := os.Lstat(m.volSnapsDir(name)); err == nil {
			sinSnaps = false
			apartado, err := m.aLaPapelera(m.volSnapsDir(name), "volsnaps-"+name)
			if err != nil {
				return err
			}
			if apartado != "" {
				aBorrar = append(aBorrar, apartado)
			}
		}
	}
	if os.IsNotExist(errVol) && sinSnaps {
		return &api.StatusError{Code: http.StatusNotFound, Message: fmt.Sprintf("volume %q not found", name)}
	}
	return nil
}

// borrarApartado borra lo que RemoveVolume apartó; una variable para las
// pruebas.
var borrarApartado = os.RemoveAll

// aLaPapelera aparta ruta a la papelera de machines/ con un nombre que
// empieza por prefijo, y devuelve dónde quedó, para que quien llama la borre
// sin m.mu (y, si el daemon muere antes, vaciarPapelera). Si la papelera está
// en otro sistema de ficheros (EXDEV), la borra aquí, como antes, y devuelve
// "". Un ruta que no existe da su ErrNotExist.
func (m *Manager) aLaPapelera(ruta, prefijo string) (string, error) {
	if _, err := os.Lstat(ruta); err != nil {
		return "", err
	}
	papelera := filepath.Join(m.root, "machines", papeleraDir)
	destino := filepath.Join(papelera, fmt.Sprintf("%s-%d", prefijo, time.Now().UnixNano()))
	err := os.MkdirAll(papelera, 0o700)
	if err == nil {
		if err = os.Rename(ruta, destino); err == nil {
			return destino, nil
		}
	}
	if !errors.Is(err, syscall.EXDEV) {
		return "", err
	}
	return "", os.RemoveAll(ruta)
}

// paradasConVolumenLocked son las máquinas paradas (o fallidas) que llevan el
// volumen name: las que volumeUsersLocked no cuenta porque no lo usan ahora.
// Las tumbas no: es un rm que ya no va a arrancar. Con m.mu tomado.
func (m *Manager) paradasConVolumenLocked(name string) []string {
	var out []string
	for _, mc := range m.byID {
		if (mc.State != api.StateStopped && mc.State != api.StateFailed) || esTumba(mc) {
			continue
		}
		for _, v := range mc.Volumes {
			if v.Name == name {
				out = append(out, mc.Name)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// resolvedVolume es un volumen ya validado y listo para engancharse.
type resolvedVolume struct {
	name     string
	path     string // en el anfitrión
	mount    string // dentro del invitado
	readOnly bool
	sync     string // api.VolumeAttachment.Sync
}

// resolveVolumes valida la petición de montaje y devuelve las rutas del host.
//
// Devuelve nil cuando no se pidió ninguno: no tener volumen es el caso normal,
// no un error.
//
// UN ESCRITOR, O MUCHOS LECTORES. Nunca las dos cosas.
//
// No es una política, es física. Un ext4 no admite dos sistemas montándolo en
// ESCRITURA: cada uno cachea metadatos que el otro no ve, y el resultado es
// corrupción — comprobado, y el síntoma es un EBADMSG al leer desde la siguiente
// microVM, que no se parece en nada a la causa.
//
// En LECTURA no hay tal problema: si nadie escribe, los bloques no cambian y
// cada invitado puede leerlos por su cuenta. Eso es lo que hace posible una
// biblioteca compartida —un volumen con paquetes que puebla una máquina y
// consumen muchas— sin duplicarla en cada imagen.
//
// Se comprueba aquí, en el camino de arranque, y no solo al borrar: quien monta
// es tan peligroso como quien borra.
// resolveVolumes comprueba una peticion contra los usuarios que se le pasan.
//
// Recibe `inUse` en vez de calcularlo: quien llama ya tiene el cerrojo tomado, y
// pedirlo aqui otra vez seria un interbloqueo. Es tambien lo que permite que la
// comprobacion y la reserva ocurran sin que nadie se cuele en medio.
func comprobarVolumenes(m *Manager, req api.RunRequest, inUse map[string]volumeUse) ([]resolvedVolume, error) {
	want := req.VolumeSet()
	if len(want) == 0 {
		return nil, nil
	}
	if len(want) > api.MaxVolumes {
		return nil, fmt.Errorf("%d volumes requested but the maximum is %d: each one is another disk",
			len(want), api.MaxVolumes)
	}

	vistos := map[string]bool{}
	puntos := map[string]bool{}
	out := make([]resolvedVolume, 0, len(want))

	for _, v := range want {
		if !reVolume.MatchString(v.Name) {
			return nil, fmt.Errorf("invalid volume name %q", v.Name)
		}
		// El mismo volumen dos veces en la MISMA microVM es un doble montaje
		// tan malo como entre dos máquinas distintas, y además se le escaparía
		// a la comprobación de abajo: la máquina aún no está en byID.
		if vistos[v.Name] {
			return nil, fmt.Errorf("volume %q appears twice: a disk cannot be mounted twice", v.Name)
		}
		vistos[v.Name] = true

		p := m.volumePath(v.Name)
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("volume %q not found: create it with `kling volume create %s`", v.Name, v.Name)
		}

		u := inUse[v.Name]
		switch {
		case len(u.writers) > 0:
			// Hay escritor: no entra nadie más, ni siquiera a leer. Un lector
			// vería un sistema de ficheros cambiando bajo sus pies, con los
			// metadatos que leyó ya obsoletos.
			return nil, fmt.Errorf("volume %q is mounted by %s in WRITE mode.\n"+
				"While someone is writing, no one else can enter, not even to read: stop it first",
				v.Name, strings.Join(u.writers, ", "))
		case !v.ReadOnly && len(u.readers) > 0:
			// El "cómo" va con la sintaxis exacta: un error que dice qué pasa
			// pero no qué escribir obliga a ir a buscarlo a la documentación.
			return nil, fmt.Errorf("volume %q is being read by %d machine(s): %s.\n"+
				"Writing requires exclusive access; or read it too:  -volume %s:ro",
				v.Name, len(u.readers), strings.Join(u.readers, ", "), v.Name)
		}

		mp := v.Mount
		if mp == "" {
			mp = defaultVolumeMount
		}
		// Las rutas viajan por la línea de comandos del kernel separadas por
		// comas, y el separador de argumentos es el espacio: cualquiera de los
		// dos dentro de un punto de montaje partiría la lista y el invitado
		// montaría los volúmenes cruzados, o en ningún sitio.
		if !strings.HasPrefix(mp, "/") || strings.ContainsAny(mp, " \t\"',") {
			return nil, fmt.Errorf("invalid mount point %q: absolute path, no spaces or commas", mp)
		}
		// Dos volúmenes en el mismo punto: el segundo taparía al primero, que
		// quedaría montado y fuera de alcance.
		if puntos[mp] {
			return nil, fmt.Errorf("two volumes mounted at %s: the second would shadow the first", mp)
		}
		puntos[mp] = true

		// El modo de sincronización (api.VolumeAttachment.Sync): solo en
		// escritura, y con Firecracker se acepta y se ignora (syncDeVolumen).
		if !api.ValidVolumeSync(v.Sync) {
			return nil, fmt.Errorf("volume %q: sync %q: use full, barrier or none", v.Name, v.Sync)
		}
		if v.ReadOnly && v.Sync != "" && v.Sync != api.VolumeSyncFull {
			return nil, fmt.Errorf("volume %q: sync=%s only applies to writable volumes", v.Name, v.Sync)
		}

		out = append(out, resolvedVolume{name: v.Name, path: p, mount: mp, readOnly: v.ReadOnly, sync: v.Sync})
	}
	return out, nil
}

// attachments convierte lo resuelto en lo que se graba en la máquina y en el
// snapshot. El orden se conserva: es el orden de los discos.
func attachments(vols []resolvedVolume) []api.VolumeAttachment {
	if len(vols) == 0 {
		return nil
	}
	out := make([]api.VolumeAttachment, len(vols))
	for i, v := range vols {
		// El DriveID se estampa aquí, en el nacimiento, y coincide con el que
		// boot() registra en SetDrive. A partir de este momento viaja con la
		// máquina y con cada snapshot que salga de ella.
		out[i] = api.VolumeAttachment{Name: v.name, Mount: v.mount,
			ReadOnly: v.readOnly, DriveID: volumeDriveID(i), Sync: v.sync}
	}
	return out
}

// syncDeVolumen es el kling_sync que se manda al VMM para un volumen: solo a
// kling-hv y kling-vz, que son los que lo conocen (Firecracker rechaza los
// campos que no conoce, y sus discos no anuncian flush al invitado: no hay
// nada que relajar), y siempre explícito ("full" si no se pidió nada) para
// que al restaurar un dorado el volumen no herede el modo con que se congeló.
func syncDeVolumen(backend string, v resolvedVolume) string {
	if !vmmAdmiteDesechable(backend) {
		return ""
	}
	if v.readOnly || v.sync == "" {
		return api.VolumeSyncFull
	}
	return v.sync
}

// sinSync devuelve los adjuntos sin el modo de sincronización, para el meta
// de un snapshot (api.VolumeAttachment.Sync: es de la máquina, no del
// snapshot). Slice nuevo: vols puede ser el de una máquina publicada.
func sinSync(vols []api.VolumeAttachment) []api.VolumeAttachment {
	if len(vols) == 0 {
		return vols
	}
	out := append([]api.VolumeAttachment(nil), vols...)
	for i := range out {
		out[i].Sync = ""
	}
	return out
}

// execBootArg enciende /exec dentro del invitado.
//
// Solo lo pone el daemon, y solo para las microVMs de un solo uso que pueblan un
// volumen: el invitado no puede concedérselo a sí mismo porque la línea de
// comandos del kernel la escribe quien arranca la máquina.
func execBootArg(enabled bool) string {
	if !enabled {
		return ""
	}
	return " " + api.ExecBootParam + "=1"
}

// volumeBootArg es lo que lee el puente dentro del invitado para saber dónde
// montar cada disco. Vacío si no hay volúmenes.
//
// Formato: kling.volume=/data,/libs:ro — los puntos de montaje separados por
// comas, EN EL MISMO ORDEN en que se engancharon los discos, y el modo pegado a
// cada uno. El orden es todo el contrato: el puente cuenta desde /dev/vdc, así
// que la posición i de esta lista es el disco i. Y el modo va pegado, y no como
// parámetro aparte, para que sea imposible leer uno sin el otro: montar en
// escritura lo que se pidió de solo lectura corrompería lo que leen los demás.
func volumeBootArg(vols []api.VolumeAttachment) string {
	if len(vols) == 0 {
		return ""
	}
	specs := make([]string, len(vols))
	for i, v := range vols {
		specs[i] = v.Mount
		if v.ReadOnly {
			specs[i] += ":ro"
		}
	}
	return " " + api.VolumeBootParam + "=" + strings.Join(specs, ",")
}

// createVolumeImage formatea un volumen en ext4 CON journal.
//
// Esta es la única diferencia con createOverlay, y no es un detalle: un overlay
// es desechable —muere con la máquina, y por eso ahorrarse el journal es gratis—
// mientras que un volumen tiene que sobrevivir a que maten el VMM con SIGKILL,
// que para el invitado es indistinguible de un corte de corriente.
//
// Sin journal, ese corte deja el sistema de ficheros incoherente y sin nada que
// reproducir. El síntoma no se parece en nada a la causa: el siguiente arranque
// monta sin quejarse y el primer read devuelve EBADMSG. Comprobado.
func createVolumeImage(ctx context.Context, path string, sizeMiB int) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := f.Truncate(int64(sizeMiB) << 20); err != nil {
		f.Close()
		return err
	}
	f.Close()

	// Disperso: un volumen de 1 GiB recién creado ocupa kilobytes en el
	// anfitrión y crece según se usa. Ni las tablas de inodos ni el journal se
	// escriben (ver opcionesMkfsNuevoJournal).
	out, err := e2fsCmd(ctx, "mkfs.ext4",
		"-q", "-F", "-E", opcionesMkfsNuevoJournal, "-L", "kling-vol", path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, out)
	}
	quitarLostFound(ctx, path)
	return nil
}

// quitarLostFound borra el lost+found que deja mke2fs en un volumen nuevo: el
// de Docker está vacío, e initdb (PGDATA en la raíz del volumen, como en la
// imagen oficial de postgres) se niega a inicializar un directorio que tenga
// algo. Solo lo quita si está vacío y es lo único de la raíz.
//
// Las capas y raíces de las imágenes no pasan por aquí (internal/ext4 con
// LostFound: true): un rootfs sí lo quiere.
//
// Mejor esfuerzo: sin debugfs (un Mac sin e2fsprogs completo) el volumen
// sirve igual, con su lost+found. e2fsck -f (repairVolume, en cada arranque)
// lo vuelve a crear, y repairVolume lo quita otra vez mientras el volumen
// siga virgen; cuando ya tiene datos se queda (initdb ya no mira).
//
// Lo que se pierde: la marca de pkg/guest (seedMark) vive en lost+found. Sin
// él, un volumen que siga vacío vuelve a heredar dueño y modo de la imagen en
// cada arranque hasta que tenga algo, que es lo que hace Docker con un
// volumen vacío.
func quitarLostFound(ctx context.Context, path string) {
	bin := debugfsBin()
	if bin == "" {
		return
	}
	im := imagenDebugfs{bin: bin, file: path}
	run := func(orden string) string {
		c, fin, err := im.cmd(ctx, []string{"-w", "-R", orden})
		if err != nil {
			return err.Error()
		}
		defer fin()
		out, _ := c.CombinedOutput()
		return string(out)
	}
	if !soloLostFoundVacio(run("ls -l /"), run("ls -l /lost+found")) {
		return
	}
	// debugfs sale con 0 aunque la orden falle: lo que diga, al log.
	if out := sinCabeceraDebugfs(run("rmdir /lost+found")); out != "" {
		log.Printf("volume %s: keeping lost+found: %s", filepath.Base(path), out)
	}
}

// soloLostFoundVacio mira la salida de debugfs `ls -l` de la raíz y de
// lost+found: la raíz no tiene más que ., .. y lost+found, y lost+found, solo
// . y .. .
func soloLostFoundVacio(raiz, lf string) bool {
	nombres := func(s string) []string {
		var out []string
		for _, l := range strings.Split(s, "\n") {
			f := strings.Fields(l)
			// inodo  modo  (n)  uid  gid  tamaño  fecha...  nombre
			if len(f) < 4 || !strings.HasPrefix(f[2], "(") {
				continue
			}
			// Inodo 0: un hueco libre del directorio, sin nombre.
			if n, err := strconv.ParseUint(f[0], 10, 64); err != nil || n == 0 {
				continue
			}
			out = append(out, f[len(f)-1])
		}
		return out
	}
	r, l := nombres(raiz), nombres(lf)
	slices.Sort(r)
	slices.Sort(l)
	return slices.Equal(r, []string{".", "..", "lost+found"}) && slices.Equal(l, []string{".", ".."})
}

// sinCabeceraDebugfs quita la línea de versión que debugfs escribe siempre.
func sinCabeceraDebugfs(s string) string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "debugfs ") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "; ")
}

// repairVolume repasa el sistema de ficheros antes de entregárselo al invitado.
//
// El journal cubre los cortes normales, pero no cubre dos cosas: los volúmenes
// creados antes de que los volúmenes llevasen journal, y el caso de un anfitrión
// que se apagó a la brava a media escritura. Un e2fsck aquí cuesta milisegundos
// sobre un volumen sano y es la diferencia entre arrancar y un pánico del kernel
// invitado en los demás casos.
//
// No devuelve error a propósito: si e2fsck no está instalado, o el volumen está
// tan dañado que no se puede arreglar solo, seguir adelante y dejar que falle el
// montaje dentro del invitado da un mensaje más útil que negarse a arrancar.
func repairVolume(ctx context.Context, path string) {
	reparado, out, err := revisarExt4(ctx, path)
	switch {
	case err != nil:
		log.Printf("volume %s: e2fsck could not check it (%v); mounting anyway",
			filepath.Base(path), err)
	case reparado:
		// e2fsck -f crea lost+found si falta, y en un volumen nuevo falta a
		// propósito (quitarLostFound): se vuelve a quitar mientras siga
		// virgen, y eso solo no es una reparación.
		if resto, ok := sinLostFoundCreado(out); ok {
			quitarLostFound(ctx, path)
			if soloResumenE2fsck(resto) {
				return
			}
		}
		log.Printf("volume %s: repaired before mounting: %s",
			filepath.Base(path), strings.TrimSpace(string(out)))
	}
}

// reLostFoundCreado es la línea de e2fsck -p cuando crea /lost+found.
var reLostFoundCreado = lazyre.New(`^[^:]+: /lost\+found not found\.\s+CREATED\.$`)

// sinLostFoundCreado quita de la salida de e2fsck la línea de haber creado
// lost+found; ok dice si estaba.
func sinLostFoundCreado(out []byte) (resto []byte, ok bool) {
	var ls []string
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if reLostFoundCreado.MatchString(strings.TrimSpace(l)) {
			ok = true
			continue
		}
		ls = append(ls, l)
	}
	return []byte(strings.Join(ls, "\n")), ok
}

// plazoE2fsck es cuánto se deja a e2fsck. Corre sobre imágenes y volúmenes
// que escribe un invitado, y sin plazo un ext4 hecho a propósito para que
// tarde (o un e2fsck que se cuelga) dejaba colgado para siempre quien lo
// llamó: un arranque, un put, el desmontaje tras un put. -f sobre un volumen
// sano de varios GiB son segundos; esto es para lo que no lo es.
// Variable para los tests.
var plazoE2fsck = 5 * time.Minute

// rutaE2fsck es el disco tal como lo ve e2fsck: el descriptor 3 que le pasa
// abierto el daemon (ExtraFiles[0]). Así no necesita poder llegar a la ruta,
// que vive en directorios solo de root, y confinarE2fs puede quitarle todo lo
// demás.
const rutaE2fsck = "/dev/fd/3"

// entornoE2fsck es todo el entorno que recibe: nada del daemon (que lleva
// tokens), y en inglés (LC_ALL=C) porque su salida se analiza
// (soloResumenE2fsck, reLostFoundCreado).
var entornoE2fsck = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", "LANG=C"}

// ordenE2fsck prepara la orden y lo que hay que deshacer al acabar (puede ser
// nil); variable para que los tests pongan otra.
// -p arregla solo lo que no admite ambigüedad. Sin -p, e2fsck haría preguntas
// a un stdin que no existe y se quedaría colgado.
//
// e2fsck analiza un ext4 que escribió el invitado (hallazgo A1 de la revisión
// de escapes): un superbloque o un árbol de extents hecho a mano es la entrada
// de un parser en C con historial de corrupción de memoria. Por eso no corre
// con los privilegios del daemon sino confinado (confinarE2fs), con el disco
// por descriptor.
var ordenE2fsck = func(ctx context.Context, path string) (*exec.Cmd, func(), error) {
	c := e2fsCmd(ctx, "e2fsck", "-p", "-f", rutaE2fsck)
	fin, err := confinarSobreDisco(c, path, true)
	if err != nil {
		return nil, nil, err
	}
	return c, fin, nil
}

// confinarSobreDisco prepara c, una orden de e2fsprogs (e2fsck, resize2fs,
// debugfs) que recibe el disco como rutaE2fsck, para correr confinada sobre
// path: lo abre (en escritura si escribir), se lo pasa como descriptor 3,
// seguido de extra (4, 5...), le deja el entorno mínimo (entornoE2fsck) y la
// encierra (confinarE2fs). Todas leen un ext4 que pudo escribir un invitado
// (A1). Devuelve con qué deshacer lo que se tocó del disco y cerrarlo, para
// después de que la orden acabe.
func confinarSobreDisco(c *exec.Cmd, path string, escribir bool, extra ...*os.File) (func(), error) {
	flag := os.O_RDONLY
	if escribir {
		flag = os.O_RDWR
	}
	f, err := os.OpenFile(path, flag, 0)
	if err != nil {
		return nil, err
	}
	c.Env = entornoE2fsck
	c.ExtraFiles = append([]*os.File{f}, extra...)
	deshacer, err := confinarDisco(c, f)
	if err != nil {
		f.Close()
		return nil, err
	}
	return func() { deshacer(); f.Close() }, nil
}

// confinarDisco es confinarE2fs; variable para que las pruebas con un debugfs
// de mentira (un guion de sh) lo dejen correr sin el encierro.
var confinarDisco = confinarE2fs

// revisarExt4 pasa e2fsck por path con plazo (plazoE2fsck) y traduce su
// código de salida, que es una máscara de bits (e2fsck(8)): 0 sin errores, 1
// errores corregidos, 2 corregidos y hace falta reiniciar (para un disco que
// no es la raíz del host, lo mismo que 1). Cualquier otro bit —4 errores SIN
// corregir, 8 error de funcionamiento, 16 uso, 32 cancelado, 128 librería— es
// un error: el sistema de ficheros no quedó revisado. reparado dice si
// corrigió algo; out es lo que dijo.
func revisarExt4(ctx context.Context, path string) (reparado bool, out []byte, err error) {
	ctx, cancel := context.WithTimeout(ctx, plazoE2fsck)
	defer cancel()
	cmd, deshacer, err := ordenE2fsck(ctx, path)
	if err != nil {
		return false, nil, fmt.Errorf("e2fsck %s: %w", filepath.Base(path), err)
	}
	if deshacer != nil {
		defer deshacer()
	}
	// Si un hijo heredara la salida, CombinedOutput esperaría a que cerrase
	// aunque e2fsck ya estuviera muerto.
	cmd.WaitDelay = 5 * time.Second
	out, err = cmd.CombinedOutput()
	// Lo que dice lo dice de /dev/fd/3; en los avisos, mejor el nombre.
	out = bytes.ReplaceAll(out, []byte(rutaE2fsck), []byte(filepath.Base(path)))
	if ctx.Err() == context.DeadlineExceeded {
		return false, out, fmt.Errorf("e2fsck %s did not finish in %s", filepath.Base(path), plazoE2fsck)
	}
	if err == nil {
		return false, out, nil
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() < 0 {
		return false, out, err
	}
	codigo := ee.ExitCode()
	if codigo&^3 == 0 {
		return !soloResumenE2fsck(out), out, nil
	}
	var que []string
	for _, b := range []struct {
		bit int
		que string
	}{{4, "errors left uncorrected"}, {8, "operational error"}, {16, "usage error"}, {32, "cancelled"}, {128, "shared library error"}} {
		if codigo&b.bit != 0 {
			que = append(que, b.que)
		}
	}
	return false, out, fmt.Errorf("e2fsck %s exited with %d (%s): %s", filepath.Base(path), codigo,
		strings.Join(que, ", "), strings.TrimSpace(string(out)))
}

// reResumenE2fsck es la línea con la que e2fsck -p acaba siempre.
var reResumenE2fsck = lazyre.New(`^[^:]+: \d+/\d+ files \([^)]*\), \d+/\d+ blocks$`)

// soloResumenE2fsck dice si e2fsck no dijo nada más que su resumen. Así sale
// con 1 cuando solo corrigió, en silencio, los recuentos de bloques e inodos
// libres de un ext4 sin journal que no se desmontó (el overlay tras un stop,
// que mata el VMM): eso no es un daño, y avisar "repaired" en cada kling start
// era ruido.
func soloResumenE2fsck(out []byte) bool {
	hay := false
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if !reResumenE2fsck.MatchString(strings.TrimSpace(l)) {
			return false
		}
		hay = true
	}
	return hay
}

// flushVolume le pide al invitado que vacíe su caché al disco.
//
// Se llama justo antes de matar el VMM. El daemon mata con SIGKILL —no hay otra
// forma de garantizar que un invitado hostil se pare— y eso significa que lo que
// el servidor MCP acabase de escribir sigue en la caché de páginas del invitado
// y no ha tocado el fichero del anfitrión. Esta llamada es la que hace que un
// volumen persistente persista de verdad.
//
// El plazo es corto y los fallos se ignoran: si el invitado no contesta, ya
// estaba roto, y retrasar el apagado por él no arregla nada.
// releaseVolumes le pide al invitado que DESMONTE sus volúmenes.
//
// Se llama antes de congelar un snapshot dorado. Un snapshot congela la memoria
// del invitado, y ahí dentro va la caché de ext4: superbloque, mapas de bloques,
// posición del journal. El fichero del volumen NO se copia al snapshot —sigue
// siendo el del anfitrión y sigue cambiando—, así que cada instancia restaurada
// arrancaría con metadatos de la época del import sobre un disco que ya divergió.
//
// El síntoma de no hacerlo aparece en la SEGUNDA generación de instancias y no
// señala jamás al commit.
func (m *Manager) releaseVolumes(mc *api.Machine) error {
	return m.guestVolumeOp(mc, "release", 10*time.Second)
}

// acquireVolumes le pide al invitado que MONTE sus volúmenes.
//
// Tras restaurar, cuando los discos ya apuntan a los ficheros de esta instancia.
// Un fallo aquí SÍ es un error: sin volumen, la herramienta escribe en un
// directorio del overlay que muere con la máquina, y eso no da ni un aviso hasta
// que alguien busca lo que guardó.
func (m *Manager) acquireVolumes(mc *api.Machine) error {
	if mc == nil || !mc.Reachable() || len(mc.Volumes) == 0 {
		return nil
	}
	// Se espera a que conteste antes de pedírselo. Tras un Resume el invitado
	// está listo casi al instante, pero "casi" no es "siempre": sin esperar, la
	// primera petición se comería un connection refused y la máquina se marcaría
	// fallida por una carrera de milisegundos.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	base := "http://" + mc.Addr(api.GuestPort)
	if err := waitGuest(ctx, base, 20*time.Second); err != nil {
		return fmt.Errorf("guest did not start listening to mount its volumes: %w", err)
	}
	return m.guestVolumeOp(mc, "acquire", 30*time.Second)
}

// errPuenteSinVolumenes es el 404 de un puente que no conoce /volume/<op>:
// la petición NO se aplicó. Quien soltó volúmenes lo mira para saber que no
// hay nada que devolver (y que una máquina viva no se quedó sin ellos).
type errPuenteSinVolumenes struct{ op string }

func (e errPuenteSinVolumenes) Error() string {
	return fmt.Sprintf("this image's bridge does not know how to %s volumes: "+
		"it predates unmounted snapshots. Update it with `kling mcp refresh-bridge`", e.op)
}

// sinOperacionesDeVolumen dice si err es ese 404.
func sinOperacionesDeVolumen(err error) bool {
	var e errPuenteSinVolumenes
	return errors.As(err, &e)
}

func (m *Manager) guestVolumeOp(mc *api.Machine, op string, limit time.Duration) error {
	if mc == nil || !mc.Reachable() || len(mc.Volumes) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	url := "http://" + mc.Addr(api.GuestPort) + "/volume/" + op
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return err
	}
	resp, err := listoClient.Do(req)
	if err != nil {
		return fmt.Errorf("asking guest to %s its volumes: %w", op, err)
	}
	defer resp.Body.Close()
	// El código SÍ se mira, al contrario que en el vaciado: un puente antiguo no
	// conoce estas rutas y devuelve 404, y tomarlo por éxito es justo el fallo
	// silencioso que esto viene a cerrar.
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		if resp.StatusCode == http.StatusNotFound {
			return errPuenteSinVolumenes{op}
		}
		return fmt.Errorf("guest could not %s its volumes: %s", op, strings.TrimSpace(string(b)))
	}
	return nil
}

// stopService pide al invitado que pare el servicio de su imagen (el
// ENTRYPOINT de una imagen de Docker) con su señal de parada antes de
// matarlo: Postgres sin esto se recupera por el WAL, pero no se para limpio.
// Solo si el agente anuncia que hay servicio; el plazo cubre los 10 s que el
// agente le da antes del SIGKILL.
func (m *Manager) stopService(mc *api.Machine) {
	if mc == nil || !mc.Reachable() || mc.State != api.StateRunning || !mc.Agent.Has(api.GuestCapService) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), serviceStopTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+mc.Addr(api.GuestPort)+api.GuestServiceStopPath, nil)
	if err != nil {
		return
	}
	t0 := time.Now()
	resp, err := listoClient.Do(req)
	if err != nil {
		log.Printf("%s: guest did not stop its service before dying: %v", mc.Name, err)
		return
	}
	resp.Body.Close()
	log.Printf("%s: service stopped in %d ms", mc.Name, time.Since(t0).Milliseconds())
}

// serviceStopTimeout es cuánto se espera a que el invitado pare su servicio.
var serviceStopTimeout = 15 * time.Second

// conservaDisco dice que el overlay sobrevive al VMM (Stop: kling start
// arranca otra vez sobre él). Entonces se pide aunque no haya volúmenes: el
// overlay no lleva journal, y lo que quedase en la caché del invitado se
// perdía con el SIGKILL.
func (m *Manager) flushVolume(mc *api.Machine, conservaDisco bool) {
	if mc == nil || !mc.Reachable() || mc.State != api.StateRunning {
		return
	}
	if !hayQueVaciar(mc, conservaDisco) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	url := "http://" + mc.Addr(api.GuestPort) + "/volume/sync"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return
	}
	resp, err := listoClient.Do(req)
	if err != nil && m.agenteArrancando(ctx, mc) {
		// Recién arrancada en frío (un freeze justo detrás de `kling run`):
		// su agente aún no escuchaba. Se le espera un poco y se repite, en
		// vez de avisar de un vaciado que nadie pudo hacer.
		if waitGuest(ctx, "http://"+mc.Addr(api.GuestPort), esperaAgenteVaciado) == nil {
			if req, err2 := http.NewRequestWithContext(ctx, http.MethodPost, url, nil); err2 == nil {
				resp, err = listoClient.Do(req)
			}
		}
	}
	if err != nil {
		log.Printf("%s: guest did not flush its volumes before dying: %v", mc.Name, err)
		return
	}
	resp.Body.Close()
}

// esperaAgenteVaciado es cuánto se espera, como mucho, a que escuche el agente
// de una máquina que aún arranca antes de pedirle que vacíe (dentro del
// plazo del propio vaciado). Un arranque en frío tarda ~0,15 s en el M4.
const esperaAgenteVaciado = 2 * time.Second

// agenteArrancando dice si mc parece estar arrancando su agente: aún no ha
// contestado nunca (conocerAgente no lo ha apuntado), arrancó hace menos de
// vigiaAgenteMax y su imagen lo trae. Una máquina sin agente no se espera.
func (m *Manager) agenteArrancando(ctx context.Context, mc *api.Machine) bool {
	if m.agenteDe(mc.ID) != nil || mc.StartedAt == nil || time.Since(*mc.StartedAt) > vigiaAgenteMax {
		return false
	}
	tiene, err := m.ImageHasAgent(ctx, mc.Image)
	return err == nil && tiene
}

// hayQueVaciar dice si pedirle al invitado que vacíe su caché antes de
// matarlo. Solo si hay algo que pueda haberse escrito y vaya a seguir ahí:
// un volumen escribible, o el overlay de una máquina que se para (no de una
// que se borra). Un invitado con únicamente volúmenes de solo lectura que se
// borra no tiene nada que perder, y pedirle un vaciado retrasaría su apagado
// a cambio de nada.
func hayQueVaciar(mc *api.Machine, conservaDisco bool) bool {
	if conservaDisco {
		return true
	}
	for _, v := range mc.Volumes {
		if !v.ReadOnly {
			return true
		}
	}
	return false
}

// volumeDriveID nombra el disco i-ésimo de volumen.
//
// Los identificadores tienen que ser ESTABLES entre el arranque y la
// restauración: al restaurar un snapshot hay que reapuntar cada disco por su
// identificador, y uno que no coincida deja a la microVM leyendo el fichero de
// otra máquina, o ninguno.
func volumeDriveID(i int) string { return "volume" + strconv.Itoa(i) }

// legacyVolumeDriveID es como se llamaba el disco cuando solo podía haber uno.
//
// Los snapshots congelados con aquella versión lo llevan grabado dentro y no se
// pueden reescribir, así que restaurarlos exige usar este nombre. Es la única
// razón por la que existe.
const legacyVolumeDriveID = api.LegacyVolumeDriveID
