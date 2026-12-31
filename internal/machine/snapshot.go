package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"log"

	"github.com/juan52878911/kindling/internal/digest"
	"github.com/juan52878911/kindling/internal/esquema"
	"github.com/juan52878911/kindling/internal/fc"
	knet "github.com/juan52878911/kindling/internal/net"
	"github.com/juan52878911/kindling/pkg/api"
	"github.com/juan52878911/kindling/pkg/lazyre"

	"github.com/juan52878911/kindling/internal/durable"
)

var validName = lazyre.New(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// antesDeCrearDirSnapshot, si no es nil, corre en un commit entre comprobar
// que el nombre está libre y crear su directorio: es la ventana en la que otro
// commit con el mismo nombre puede adelantarse. Solo para tests.
var antesDeCrearDirSnapshot func(name string)

func (m *Manager) snapDir(name string) string {
	return filepath.Join(m.root, "snapshots", name)
}

// Commit congela una máquina en marcha como snapshot dorado reutilizable, y la
// deja corriendo.
//
// El snapshot guarda tres cosas: el estado de la VM, su memoria, y una copia del
// overlay tal y como estaba en ese instante. Las tres son necesarias: al
// restaurar, el invitado despierta con su estado de montaje en memoria, así que
// el disco que le demos debe tener exactamente el contenido que tenía al
// congelarse.
func (m *Manager) Commit(ctx context.Context, ref, name string, replace bool) (snapOut *api.Snapshot, errOut error) {
	return m.CommitWith(ctx, ref, name, CommitOptions{Replace: replace})
}

// CommitOptions es cómo se hace un Commit.
type CommitOptions struct {
	Replace bool
	// SkipReady no espera a que el invitado esté listo según su imagen
	// (listo.go); ReadyWait es cuánto se espera (0 = DefaultReadyWait).
	SkipReady bool
	ReadyWait time.Duration
}

// CommitWith es Commit con opciones. La espera a "listo" va ANTES del cerrojo
// de la máquina: puede durar minutos, y mientras nadie más podría pararla ni
// borrarla.
func (m *Manager) CommitWith(ctx context.Context, ref, name string, o CommitOptions) (*api.Snapshot, error) {
	if !o.SkipReady {
		if err := m.listoParaCongelar(ctx, ref, o.ReadyWait); err != nil {
			return nil, err
		}
	}
	// Con la máquina aún en marcha: pausada, el agente no contesta.
	avisos := m.avisoProcesosVivos(ctx, ref)
	// ¿Escucha el agente ahora? Si no, el dorado nace sin agente (o con el
	// invitado a medio arrancar) y cada run -from pagaría el reintento entero
	// del resync (~320 ms con "no route to host"): se recuerda como en Freeze.
	// Y si escucha, el dorado lo dice (ConAgente): sus copias no se entregan
	// sin resync (S4).
	//
	// Solo un "nadie" claro (un RST) lo hace sin agente: un plazo agotado con
	// el host cargado no lo prueba, y un dorado sin_agente salta el resync en
	// TODAS sus copias. Un agente que ya contestó a /healthz (mc.Agent) no
	// hace falta sondearlo: lo resuelve commit.
	agente := agenteSinSondear
	if mc, ok := m.Get(ref); ok && mc.Agent == nil && mc.Reachable() && mc.State == api.StateRunning {
		switch m.sondearAgente(ctx, mc.ID) {
		case sondeoAbierto:
			agente = agenteEscuchaba
		case sondeoCerrado:
			agente = agenteNoEscuchaba
		}
	}
	snap, err := m.commit(ctx, ref, name, o.Replace, nil, false, false, agente)
	if err == nil {
		snap.Warnings = append(snap.Warnings, avisos...)
		if snap.SinAgente {
			snap.Warnings = append(snap.Warnings, avisoSinAgente)
		}
	}
	return snap, err
}

// avisoSinAgente acompaña a un dorado que nace sin agente: sus copias no se
// resincronizan (reloj, entropía, ganchos de identidad).
const avisoSinAgente = "nothing answered on the guest agent port when saving: copies of this template will skip the resync (clock, entropy, identity hooks)"

// agenteAlGuardar es lo que kling save sabe del agente de la plantilla al
// congelarla: si no lo sondeó (un fork, un grafo, una plantilla sin red),
// si escuchaba o si no.
type agenteAlGuardar uint8

const (
	agenteSinSondear agenteAlGuardar = iota
	agenteEscuchaba
	agenteNoEscuchaba
)

// commitPausada es Commit de una máquina que YA está pausada (Pause) y que se
// deja pausada: el snapshot de un grafo pausa todos sus nodos, vuelca uno a
// uno y los reanuda al final, para que todos los volcados sean del mismo
// instante (grafo_snapshot.go). Los volúmenes los suelta quien llama ANTES de
// pausarla (soltarlos pide hablar con el agente, y un invitado pausado no
// contesta), y es también quien se los devuelve: aquí no se tocan.
func (m *Manager) commitPausada(ctx context.Context, ref, name string) (*api.Snapshot, error) {
	return m.commit(ctx, ref, name, false, nil, true, false, agenteSinSondear)
}

// commit es Commit con una comprobación opcional que se ejecuta con el cerrojo
// de la máquina tomado y la máquina releída, justo antes de pausarla. La usa
// Fork para repetir ahí lo que ya miró sin cerrojo (TOCTOU con un
// SetCredentials concurrente, que toma el mismo cerrojo). Con yaPausada, la
// máquina tiene que estar pausada, no se pausa ni se reanuda (commitPausada).
// Con deFork es el snapshot temporal de un fork: no se hashea su overlay (ver
// la DECISIÓN junto a los digests).
func (m *Manager) commit(ctx context.Context, ref, name string, replace bool, comprobar func(*api.Machine) error, yaPausada, deFork bool, agente agenteAlGuardar) (snapOut *api.Snapshot, errOut error) {
	if !validName.MatchString(name) {
		return nil, marcado(ErrInvalidName, "invalid snapshot name: %q", name)
	}
	mc, ok := m.Get(ref)
	if !ok {
		return nil, marcado(ErrNoMachine, "machine %q does not exist", ref)
	}
	// El cerrojo de ciclo de vida de la plantilla, como Freeze, Stop o Remove
	// (M-04). Commit la pausa, le cambia el disco y la vuelca: sin él, un
	// Remove concurrente borraba su directorio bajo un VMM pausado, un Freeze
	// volcaba una máquina cuyo disco era el overlay dorado, y el reapuntado
	// final fallaba dejándola pausada y listada como running.
	defer m.lock(mc.ID)()

	// Se vuelve a leer con el cerrojo tomado: mientras lo esperábamos pudo
	// congelarla, pausarla o borrarla otro.
	cur, ok := m.Get(mc.ID)
	if !ok {
		return nil, marcado(ErrNoMachine, "machine %q does not exist", ref)
	}
	mc = cur
	if err := m.sinReanudar(mc); err != nil {
		return nil, err
	}
	// Sin sondeo (un fork, un grafo, o kling save con el agente ya conocido),
	// un agente que contestó a /healthz basta para decir con_agente: sin
	// ello, un ECONNRESET o un EOF en el resync de una copia contaba como
	// "nadie" y la copia se entregaba sin resincronizar (S4).
	if agente == agenteSinSondear && mc.Agent != nil {
		agente = agenteEscuchaba
	}
	// Como Freeze, y con más razón: el volcado de Commit ES el mem.file del
	// dorado, el que mapean todas las instancias futuras. Un secreto de sesión
	// inyectado por MMDS acabaría en todas. Se mira aquí, con el cerrojo
	// tomado y la máquina releída: un PutMMDS concurrente toma el mismo
	// cerrojo, así que o ya marcó HasSecrets o espera a que acabe el commit.
	// Cubre también fork, que pasa por aquí.
	if mc.Nested {
		return nil, marcado(ErrCommitConflict, "machine %s can't become a snapshot: %s", mc.Name, errAnidadaSinVolcado)
	}
	if mc.HasSecrets {
		return nil, marcado(ErrCommitConflict, "machine %s has session secrets injected via MMDS and can't become "+
			"a snapshot: its RAM would be shared by every instance. Snapshot a machine that never "+
			"received secrets", mc.Name)
	}
	switch {
	case yaPausada && mc.State != api.StatePaused:
		return nil, marcado(ErrCommitConflict, "machine %s should be paused for this snapshot (is %s)", mc.Name, mc.State)
	case !yaPausada && mc.State != api.StateRunning:
		return nil, marcado(ErrCommitConflict, "only a running machine can be committed (is %s)", mc.State)
	}
	if comprobar != nil {
		if err := comprobar(mc); err != nil {
			return nil, err
		}
	}
	// El dorado es un volcado de la RAM entera más una copia del overlay: si
	// no cabe, mejor saberlo antes de soltar volúmenes y pausar (ver
	// reservarDiscoParaVolcado).
	soltarDisco, err := m.reservarDiscoParaVolcado(max(mc.MemMiB, mc.MemMaxMiB)+int(allocatedBytes(filepath.Join(m.dir(mc.ID), "overlay.ext4"))>>20), "save")
	if err != nil {
		return nil, err
	}
	defer soltarDisco()
	// La memoria volcada llevaría montada una carpeta de ESTE host (las vivas)
	// o un disco que no viaja con el snapshot (las copias): cada instancia
	// restaurada despertaría con un montaje que no le corresponde.
	if len(mc.Shares) > 0 {
		return nil, fmt.Errorf("%w: %s has %d shared folder(s) mounted, and a snapshot would carry them to "+
			"every instance restored from it. Commit a machine without -share (freeze/thaw of this one works)",
			ErrSharesCommit, mc.Name, len(mc.Shares))
	}

	m.mu.RLock()
	sock := m.socket[mc.ID]
	m.mu.RUnlock()
	if sock == "" {
		return nil, fmt.Errorf("no socket for %s", mc.ID)
	}

	// Reservado mientras dure el commit: sin meta.json todavía, este directorio
	// es indistinguible de los restos de un commit interrumpido, y el barrido
	// (sweepSnapshotLeftovers) o un RemoveSnapshot lo borrarían bajo nuestros pies.
	soltar := m.reserveDir(reservaSnapshot(name))
	defer soltar()

	dir := m.snapDir(name)
	// Declarado antes que el defer de abajo, para que la reposición del fondo
	// corra DESPUÉS de que el dorado esté en su sitio (o restaurado).
	var tamFondo int
	defer func() {
		if tamFondo > 0 {
			m.restablecerFondo(name, tamFondo)
		}
	}()
	var anterior string // el dorado viejo apartado por -replace
	defer func() {
		if anterior == "" {
			return
		}
		if errOut == nil {
			// El nuevo está entero (meta.json escrito): el viejo sobra.
			if err := os.RemoveAll(anterior); err != nil {
				log.Printf("commit %s: couldn't remove the replaced snapshot at %s: %v", name, anterior, err)
			}
			return
		}
		// La limpieza de abajo (que corre antes: los defer van al revés) ya
		// quitó lo a medias; el viejo vuelve a su sitio.
		if err := os.Rename(anterior, dir); err != nil {
			log.Printf("commit %s: couldn't restore the previous snapshot from %s: %v", name, anterior, err)
			return
		}
		m.invalidateSnapCache(name)
	}()
	if _, err := os.Stat(dir); err == nil {
		if !replace {
			return nil, marcado(ErrCommitConflict, "snapshot %q already exists (use `kling commit -replace` to replace it)", name)
		}
		// Reemplazar pasa por las comprobaciones de RemoveSnapshot y no por un
		// RemoveAll directo: son las que saben negarse si el snapshot tiene
		// instancias vivas, que seguirían mapeando un mem.file que estaríamos
		// pisando debajo de ellas.
		//
		// Pero el viejo NO se borra hasta que el nuevo esté entero: se aparta
		// al lado y vuelve a su sitio si el commit falla (o, si el daemon muere
		// a mitad, al arrancar: recuperarReemplazos). Antes se borraba primero,
		// y un volcado que fallaba por disco lleno dejaba sin ninguno de los dos.
		// El nuevo se escribe en el nombre definitivo, no en un temporal: el
		// volcado graba la ruta de su overlay, y restaurar la abre tal cual.
		//
		// Las copias del fondo son instancias vivas del viejo: se retiran antes
		// y se reponen del nuevo al acabar, salga como salga (fondo.go).
		if tamFondo = m.InfoFondo(name).Size; tamFondo > 0 {
			m.vaciarFondo(name, false)
		}
		var err error
		if anterior, err = m.apartarParaReemplazo(name); err != nil {
			return nil, fmt.Errorf("replacing snapshot %q: %w", name, err)
		}
	}

	snapPath := filepath.Join(dir, "snap.file")
	memPath := filepath.Join(dir, "mem.file")
	goldOverlay := filepath.Join(dir, "overlay.ext4")
	ownOverlay := filepath.Join(m.dir(mc.ID), "overlay.ext4")

	// Una plantilla jailed corre chrooteada: no ve snapDir. El overlay dorado y
	// el volcado se escriben en el jail (en su path absoluto) y se recuperan al
	// host después. goldDst es dónde se copia el overlay para que firecracker lo
	// abra; en el host es goldOverlay, en el jail su réplica dentro del chroot
	// (se fija al crear ese directorio, más abajo).
	jailed := m.jailerJailed && strings.HasPrefix(sock, m.jailRoot(mc.ID))
	goldDst := goldOverlay

	c := fc.New(sock)
	// El volcado escribe la memoria entera: con varios GiB no cabe en los 30 s
	// por defecto del cliente (F-01). Las llamadas de la limpieza usan el mismo
	// plazo porque pueden llegar con un volcado aún en marcha, y la API de
	// Firecracker las atiende de una en una: esperan a que acabe.
	// Un dorado, con el plazo de dorado (plazoVolcadoDorado, C9-19).
	plazo := plazoVolcadoDorado(max(mc.MemMiB, mc.MemMaxMiB))
	if deFork {
		plazo = plazoVolcado(max(mc.MemMiB, mc.MemMaxMiB))
	}
	lento := c.ConPlazo(plazo)

	// LIMPIEZA. Una sola, diferida, para TODAS las salidas de error (M-05).
	// Antes cada camino deshacía su parte a mano y varios se olvidaban de algo:
	// un Pause fallido no devolvía los volúmenes, y un fallo al reapuntar el
	// disco de vuelta o al perforar la memoria salía sin reanudar y sin borrar
	// el directorio a medias. La plantilla quedaba pausada figurando como
	// running —el vigilante no lo ve porque el proceso vive, y el gateway le
	// sigue enrutando peticiones que nadie contesta—.
	//
	// Los flags dicen qué hay que deshacer. Cada uno se marca ANTES de pedir lo
	// que deshace: una petición que falla, o cuyo ctx se cancela, pudo llegar a
	// aplicarse, y deshacer algo que no pasó es inocuo (reapuntar al disco
	// propio, montar un volumen ya montado). El camino feliz los baja al
	// devolver la plantilla a su estado (restaurarPlantilla), así que la
	// limpieza solo hace lo que quede pendiente.
	//
	// Con context.WithoutCancel: si quien pidió el commit se desconecta a
	// mitad, su ctx se cancela, y con él se saltaba la reanudación. Deshacer
	// no es opcional por mucho que ya nadie espere la respuesta.
	var (
		creado      bool // el directorio del snapshot es nuestro: borrarlo si no hay meta
		soltados    bool // se pidió al invitado soltar los volúmenes: devolvérselos
		pausaPedida bool // se pidió la pausa, aunque fallara: puede estar pausada
		pausada     bool // la pausa se confirmó: reanudar sí o sí
		reapuntado  bool // el overlay puede apuntar al dorado: devolverle el suyo
		hecho       bool // meta.json escrito: el snapshot vale y no se toca
	)
	limpio := context.WithoutCancel(ctx)

	// restaurarPlantilla devuelve la plantilla a como estaba: su disco, en
	// marcha, con sus volúmenes. La llaman el camino feliz, en cuanto termina
	// el volcado (para que la plantilla esté parada lo menos posible), y la
	// limpieza. Si devuelve error, la plantilla no era recuperable y ya quedó
	// marcada fallida.
	var avisosCommit []string
	esperarOlvido := func() {}
	restaurarPlantilla := func() error {
		esperarOlvido()
		if reapuntado {
			if err := lento.PatchDrive(limpio, "overlay", ownOverlay); err != nil {
				// No se reanuda: correría escribiendo en el overlay dorado, que
				// es de otras instancias, y su propio disco se quedaría atrás
				// para siempre. Mejor muerta y dicho que viva y corrupta.
				err = fmt.Errorf("returning overlay to machine: %w", err)
				m.fail(mc, fmt.Errorf("commit could not give the template its own disk back: %w", err))
				// La marca se queda mientras viva el VMM con el disco dorado.
				if !m.conPID(mc.ID) {
					quitarMarcaCommit(m.dir(mc.ID))
				}
				reapuntado, pausaPedida, pausada, soltados = false, false, false, false
				return err
			}
			reapuntado = false
			quitarMarcaCommit(m.dir(mc.ID))
		}
		if pausaPedida {
			if err := lento.Resume(limpio); err != nil {
				if pausada {
					// Pausada y sin poder reanudarla: dejarla como running
					// sería mentir. Igual que Freeze.
					err = fmt.Errorf("resuming template after commit: %w", err)
					m.fail(mc, fmt.Errorf("commit paused the template and could not resume it: %w", err))
					pausaPedida, pausada, soltados = false, false, false
					return err
				}
				// La pausa nunca se confirmó: lo normal es que siga en marcha
				// y que Firecracker no tenga nada que reanudar.
				log.Printf("commit %s: resume after a failed pause: %v", mc.Name, err)
			}
			pausaPedida, pausada = false, false
		}
		if soltados {
			soltados = false
			// La plantilla sigue viva y se quedó sin volúmenes al soltarlos: hay
			// que devolvérselos, o seguirá corriendo escribiendo en su overlay.
			// Si no se le pueden devolver, la plantilla no sigue en marcha: sin
			// volumen, lo que escriba acaba en su overlay y muere con ella sin
			// que nadie lo note. El dorado sí vale (se volcó con los volúmenes
			// soltados), así que el commit sigue: lo que se pierde es la
			// plantilla, y queda dicho por qué.
			if err := m.acquireVolumes(mc); err != nil {
				log.Printf("commit %s: the template could not mount its volumes again: %v", mc.Name, err)
				m.fail(mc, fmt.Errorf("commit could not give the template its volumes back: %w", err))
				avisosCommit = append(avisosCommit, fmt.Sprintf("the template %s could not mount its volumes again and was marked failed: %v", mc.Name, err))
			}
		}
		return nil
	}
	defer func() {
		if errOut == nil {
			return
		}
		_ = restaurarPlantilla()
		if creado && !hecho {
			os.RemoveAll(dir)
			m.invalidateSnapCache(name)
			if jailed {
				// Las réplicas en el chroot de la plantilla: el volcado y el
				// overlay dorado que no llegaron a recuperarse. Sin seguir
				// enlaces: el chroot es del VMM (ver enjaulado.go).
				if err := borrarEnJail(m.jailRoot(mc.ID), dir); err != nil {
					log.Printf("commit %s: cleaning up the jail: %v", mc.Name, err)
				}
			}
		}
	}()

	// Exclusivo (Mkdir, no MkdirAll): el Stat de arriba no excluye a nadie.
	// m.lock es por máquina y reserveDir cuenta, no cierra, así que dos commit
	// con el mismo nombre desde máquinas distintas pasaban los dos el Stat y
	// volcaban en el mismo directorio; la limpieza del que fallaba borraba los
	// ficheros del otro. Ahora el segundo se encuentra el directorio hecho,
	// falla como si ya existiera y, sin creado, no borra nada que no sea suyo.
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, err
	}
	if antesDeCrearDirSnapshot != nil {
		antesDeCrearDirSnapshot(name)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, marcado(ErrCommitConflict, "snapshot %q already exists: another commit is writing it", name)
		}
		return nil, err
	}
	creado = true

	// Quien escribe el snapshot es Firecracker, que corre sin privilegios: el
	// directorio tiene que ser suyo antes de pedírselo.
	if err := m.priv.Own(dir); err != nil {
		return nil, err
	}
	if jailed {
		// La réplica del directorio dentro del chroot se crea y se cede por
		// descriptor, sin seguir enlaces: la raíz del chroot es del VMM, que
		// pudo cambiar cualquier componente de esa ruta por un enlace al host,
		// y un MkdirAll y un Chown por ruta, como root, lo seguirían. El overlay
		// dorado se crea después dentro de ESTE directorio (rutaEnDir), no en
		// lo que la ruta resuelva entonces.
		dj, err := abrirDirSinEnlaces(m.jailRoot(mc.ID), dir, true)
		if err != nil {
			return nil, err
		}
		defer dj.Close()
		if m.priv.Enabled {
			if err := dj.Chown(m.priv.UID, m.priv.GID); err != nil {
				return nil, fmt.Errorf("granting the snapshot directory in the jail: %w", err)
			}
		}
		goldDst = rutaEnDir(dj, "overlay.ext4")
	}

	// Lo que tardó el apretón, para el desglose de la respuesta (C9-12).
	var apreton time.Duration

	// Los volúmenes se DESMONTAN antes de congelar, y con la máquina aún
	// corriendo: un invitado pausado no atiende HTTP.
	//
	// Sin esto, la memoria volcada lleva dentro la caché de ext4 —superbloque,
	// mapas de bloques, posición del journal— de un disco que después seguirá
	// cambiando, porque el fichero del volumen NO se copia al snapshot. Cada
	// instancia restaurada arrancaría creyendo un estado que ya no existe.
	if !yaPausada {
		// Con VolumeWait no hay nada montado que soltar, y devolvérselos
		// después lanzaría el servicio en ella (volumen_espera.go).
		soltados = !mc.VolumeWait
		if soltados {
			if err := m.releaseVolumes(mc); err != nil {
				// Un puente que no conoce la ruta no soltó nada: no hay que
				// devolverle nada, ni darla por perdida al no poder hacerlo.
				soltados = !sinOperacionesDeVolumen(err)
				return nil, fmt.Errorf("preparing volumes for freeze: %w", err)
			}
		}

		// Con la plantilla aún en marcha: que suelte lo que no usa, y el
		// dorado lleve solo lo que está en uso (apreton_volcado.go). Es el
		// mem.file que mapearán todas las copias.
		t0 := time.Now()
		if n := apretarAntesDeVolcar(ctx, c, mc); n > 0 {
			log.Printf("commit %s: the guest handed back ~%d MiB before the dump", mc.Name, n)
		}
		apreton = time.Since(t0)
		// Y que escriba lo que tenga pendiente: si no, va en la memoria del
		// dorado y cada copia lo escribe otra vez en su disco al congelarse.
		m.flushVolume(mc, true)

		pausaPedida = true
		if err := c.Pause(ctx); err != nil {
			return nil, err
		}
		pausada = true
	}
	t := nuevoCronoCommit(apreton)

	// El overlay se copia con la máquina pausada, para que sea coherente con la
	// memoria que se va a volcar.
	srcOverlay := m.overlayParaLeer(mc.ID)
	// El overlay lo escribe el VMM: se abre sin seguir enlaces, se comprueba
	// sobre el descriptor que es un fichero regular y se copia DESDE ese
	// descriptor, sin volver a abrir la ruta (ver fijarOverlayParaLeer). El
	// destino se crea y se cede también por descriptor: en el jail está en un
	// directorio del VMM.
	origen, tras, err := fijarOverlayParaLeer(srcOverlay)
	if err != nil {
		return nil, fmt.Errorf("copying overlay: %w", err)
	}
	goldFI, err := m.copiarOverlayDesde(ctx, origen, goldDst, m.priv.OwnFile)
	t.marca("overlay")
	origen.Close()
	if err != nil {
		return nil, fmt.Errorf("copying overlay: %w", err)
	}
	if err := tras(); err != nil {
		_ = os.Remove(goldDst)
		return nil, fmt.Errorf("copying overlay: %w", err)
	}

	// CLAVE: se reapunta el disco a la copia dorada ANTES de volcar, para que el
	// snapshot grabe esa ruta y no la de esta máquina.
	//
	// Sin esto, el snapshot queda atado al directorio de la plantilla: en cuanto
	// se elimina la plantilla, restaurar falla con "No such file or directory"
	// sobre un overlay que ya no existe. El snapshot dorado tiene que ser
	// autocontenido, porque su razón de ser es sobrevivir a la máquina que lo creó.
	// Antes de reapuntarlo, la marca en disco: si el daemon muere con el disco
	// en el dorado, reconcile no readopta el VMM (A7, readoptable).
	if err := marcarCommitEnCurso(m.dir(mc.ID), name, mc.PID, deFork); err != nil {
		return nil, fmt.Errorf("marking the commit as in progress: %w", err)
	}
	reapuntado = true
	if err := c.PatchDrive(ctx, "overlay", goldOverlay); err != nil {
		return nil, fmt.Errorf("repointing overlay to golden copy: %w", err)
	}
	// Un volcado completo deja a cero el mapa de páginas sucias del VMM: si la
	// plantilla era una copia con seguimiento, su siguiente freeze ya no puede
	// ser "desde el dorado" (diff_volcado.go). Se olvida ANTES de pedirlo, y
	// no solo si el commit sale bien: falle lo que falle a partir de aquí, la
	// plantilla se reanuda con el mapa ya reiniciado.
	previa := m.volcadoPrevio(mc, dir)
	conSeguimiento := previa != nil
	if conSeguimiento {
		defer previa.f.Close()
	}
	var vivos []tramo
	// Se escribe mientras vuelca, y restaurarPlantilla la espera.
	esperarOlvido = enParalelo(func() { m.olvidarDiffBase(mc.ID) })
	m.memoriaCargada.Delete(mc.ID)
	// En macOS el VMM, confinado, no escribe en snapshots/: vuelca en el
	// directorio de su máquina y el daemon lo clona a su sitio
	// (publicar_volcado.go).
	volSnap, volMem := snapPath, memPath
	if volcadoEnLaMaquina && !jailed {
		mdir := m.dir(mc.ID)
		volSnap, volMem = filepath.Join(mdir, volcadoTmpSnap), filepath.Join(mdir, volcadoTmpMem)
		quitarVolcadoTemporal(mdir)
		defer quitarVolcadoTemporal(mdir)
	}
	if previa != nil {
		if err := lento.SnapshotDiff(ctx, volSnap, volMem); err != nil {
			log.Printf("commit %s: couldn't dump only what changed, dumping all its memory: %v", mc.Name, err)
			previa = nil
		} else {
			vivos = previa.vivos()
		}
	}
	if previa == nil {
		if err := volcarEntera(ctx, lento, mc.PID, volSnap, volMem); err != nil {
			return nil, err
		}
	}
	if volSnap != snapPath {
		mdir := m.dir(mc.ID)
		if err := m.publicarVolcado(limpio, mdir, volcadoTmpMem, memPath); err != nil {
			return nil, err
		}
		if err := m.publicarVolcado(limpio, mdir, volcadoTmpSnap, snapPath); err != nil {
			return nil, err
		}
		quitarVolcadoTemporal(mdir)
	}
	t.marca("dump")
	if jailed {
		// Recuperar del chroot al host: snapDir es donde runFrom los busca (y
		// los replica de vuelta en el próximo jail). Rename, mismo filesystem,
		// sin seguir enlaces y solo si es el fichero que escribió el VMM (ver
		// recuperarDelJail).
		if err := recuperarDelJail(m.jailRoot(mc.ID), dir, dir, m.uidJail(), "snap.file", "mem.file", "overlay.ext4"); err != nil {
			return nil, err
		}
		// El overlay dorado estuvo en un directorio del VMM: lo que se recupera
		// tiene que ser el fichero que copió el daemon, no un enlace ni otro
		// fichero puesto en su lugar (de él se clonarán todas las instancias).
		if fi, err := os.Lstat(goldOverlay); err != nil || !fi.Mode().IsRegular() || !os.SameFile(fi, goldFI) {
			return nil, fmt.Errorf("recovering overlay.ext4 from jail: it is not the golden copy the daemon wrote")
		}
	}
	// Se devuelve el disco propio y se reanuda YA: la plantilla no debe escribir
	// en el overlay dorado, que a partir de ahora es plantilla de otras
	// instancias, y lo que queda (perforar, hashear) no la necesita parada.
	// Vuelve a montar sus volúmenes: sigue viva hasta que la importación la
	// destruya, y con -keep puede quedarse.
	if err := restaurarPlantilla(); err != nil {
		return nil, err
	}
	t.marca("resume")

	// Con limpio: el volcado ya está completo y la plantilla reanudada, y un
	// cliente que se desconecte aquí tiraba un dorado entero por un perforado
	// cortado.
	var previas *digest.Leaves
	var cambios []digest.Range
	if previa != nil {
		diff := filepath.Join(filepath.Dir(memPath), memDiff)
		if err := os.Rename(memPath, diff); err != nil {
			return nil, err
		}
		if previas = m.hojasMem.de(previa.digest); previas != nil {
			if cambios = cambiosDesde(diff, vivos); cambios == nil {
				previas = nil
			}
		}
		if err := armarMemoria(limpio, previa.f, vivos, diff, memPath); err != nil {
			return nil, fmt.Errorf("putting the memory together: %w", err)
		}
		// De camino al disco mientras se calcula su digest: el fsync de abajo
		// espera a lo que quede. Aparte: con la cola del disco llena, bloquea.
		esperarEscritura := enParalelo(func() { empezarEscritura(memPath) })
		defer esperarEscritura()
		t.marca("assemble")
	}
	// Un dorado perfora y hashea su memoria en un solo pase (paseUnico,
	// C9-02): el digest es el mismo que daban fallocate y digest.Tree. El
	// temporal de un fork no graba digest de memoria (ver abajo): solo
	// perfora, como antes.
	var memDigest string
	if deFork {
		if out, err := perforarHuecos(limpio, memPath); err != nil {
			return nil, fmt.Errorf("punching holes in memory file: %v: %s", err, out)
		}
		t.marca("holes")
	} else {
		hojas, err := paseUnico(limpio, memPath, previas, cambios)
		if err != nil {
			return nil, fmt.Errorf("punching holes in and hashing the memory dump: %w", err)
		}
		memDigest = hojas.Digest()
		m.hojasMem.apuntar(memDigest, hojas)
		t.marca("pass")
	}

	// A disco antes del meta, con la plantilla ya reanudada: el meta es
	// durable y sin esto, tras un corte, daba por bueno un volcado que seguía
	// en la caché. El temporal de un fork no: se restaura en esta llamada y
	// barrerForks lo recoge si el daemon muere (como su digest, más abajo).
	// Los digests, a la vez: los ficheros ya no cambian.
	esperarSync := func() error { return nil }
	if !deFork {
		var serr error
		fin := enParalelo(func() { serr = sincronizarVolcado(snapPath, memPath, goldOverlay) })
		esperarSync = sync.OnceValue(func() error { fin(); return serr })
		// También si falla un digest: la limpieza borra esos ficheros.
		defer func() { _ = esperarSync() }()
	}

	// Digests de integridad del rootfs dorado y del volcado de estado.
	//
	// Se calculan aquí, con los ficheros ya en su forma final (el overlay copiado,
	// el snap volcado, la memoria perforada). El mem.file también (B2), en
	// árbol: perforado, solo se leen sus páginas con datos, y se comprueba una
	// vez por dorado y arranque del daemon, no en cada thaw (verifyIntegrity).
	//
	// DECISIÓN — el snapshot temporal de un fork no graba el digest de su
	// overlay. Son 512 MiB nominales que sha256 lee enteros (los huecos pasan
	// como ceros): medido en fc-test, 1,5 s de un fork de 5 s, con la
	// plantilla ya reanudada pero con quien pidió el fork esperando. Ese digest
	// detecta que un dorado se corrompió en disco entre que se congeló y una
	// restauración futura; el temporal de un fork se restaura en esta misma
	// llamada, segundos después de escribirlo este daemon, y se borra cuando no
	// quedan copias (barrerForks). Sin digest se trata como un dorado antiguo
	// para ese fichero (verifyIntegrity lo salta); el de snap.file, que es
	// pequeño, se sigue grabando y comprobando.
	// El de la memoria, por lo mismo que el del overlay, tampoco en un fork.
	// El de la memoria ya salió del pase único.
	var rootfsDigest, imgDigest, baseDigest string
	if !deFork {
		// El disco de solo lectura sobre el que se congela (disco_base.go):
		// cacheado, solo se lee la primera vez que se usa la imagen. Sin
		// imagen (solo en los tests: Run la exige) no hay disco que cubrir.
		if mc.Image != "" {
			if imgDigest, baseDigest, err = m.digestsDeImagen(mc.Image); err != nil {
				return nil, fmt.Errorf("computing digest of image %q: %w", mc.Image, err)
			}
		}
		if rootfsDigest, err = digest.Tree(goldOverlay); err != nil {
			return nil, fmt.Errorf("computing digest of golden overlay: %w", err)
		}
	}
	snapSHA, err := digest.File(snapPath)
	if err != nil {
		return nil, fmt.Errorf("computing digest of state dump: %w", err)
	}
	// El kernel con el que se congela (K2): sin él, reconstruirlo con otra
	// configuración (K1) rompería restauraciones de este dorado sin ninguna
	// señal de por qué. Cacheado por tamaño+fecha (kernelHash): no es otro
	// fichero grande que hashear entero en cada commit.
	kernelSHA, err := m.kernelHash()
	if err != nil {
		return nil, fmt.Errorf("computing digest of the kernel: %w", err)
	}
	t.marca("digest")
	if err := esperarSync(); err != nil {
		return nil, err
	}
	t.marca("sync")
	// F2: si la plantilla arrancó en frío (mc.From == ""), este binario ya le
	// puso `ipv6.disable=1` en la línea de arranque (knet.BootArg), así que su
	// kernel congelado no lo tiene cargado. Si en cambio es una instancia de
	// otro dorado (fork), la línea de arranque no se repite: la que tiene es
	// la que quedó grabada en la memoria de AQUEL, así que se hereda su marca
	// y no se vuelve a suponer "sí" a ciegas.
	// Una imagen que pide la pila IPv6 (ipv6DeReceta) arrancó con el módulo
	// cargado: su dorado no lleva la marca.
	guestIPv6Stack := mc.From == "" && m.ipv6DeReceta(mc.Image)
	guestIPv6Off := mc.From == "" && !guestIPv6Stack
	if mc.From != "" {
		if origen, _, oerr := m.loadSnapshotCached(mc.From); oerr == nil {
			guestIPv6Off = origen.GuestIPv6Off
			guestIPv6Stack = origen.GuestIPv6Stack
		}
		// Si no se puede leer el dorado de origen (se borró entre tanto), se
		// deja en false: "no consta" es la lectura segura, igual que un
		// dorado antiguo sin el campo.
	}

	snap := &api.Snapshot{
		Name: name, Image: mc.Image, CreatedAt: time.Now(),
		// Sin las etiquetas de grafo: una plantilla no es de ningún grafo, y
		// una máquina nacida de ella tampoco (ver sinEtiquetasGrafo).
		VCPUs: mc.VCPUs, MemMiB: mc.MemMiB, MemMaxMiB: mc.MemMaxMiB, Labels: sinEtiquetasGrafo(mc.Labels),
		Egress:       mc.Egress,
		CPUPct:       mc.CPUPct,
		CPUPctFixed:  mc.CPUPctFixed,
		AllowDomains: mc.AllowDomains,
		// La puerta de exec se congela con la memoria: las instancias la tendrán
		// quiera quien las cree o no, y el snapshot tiene que decirlo.
		AllowExec:      mc.AllowExec,
		EnvKeys:        mc.EnvKeys,
		ShareWait:      mc.ShareWait,
		RootfsDigest:   rootfsDigest,
		MemDigest:      memDigest,
		ImageDigest:    imgDigest,
		BaseDigest:     baseDigest,
		SnapSHA256:     snapSHA,
		KernelSHA256:   kernelSHA,
		GuestIPv6Off:   guestIPv6Off,
		GuestIPv6Stack: guestIPv6Stack,
		// El volumen se graba en el snapshot porque el conjunto de discos de una
		// microVM queda FIJADO al congelarla: a una restaurada no se le puede
		// añadir un disco que no tuviera. Sin esto, el gateway despierta el
		// servicio sin volumen y la herramienta escribe en un overlay que muere
		// con la máquina — sin un solo error por ningún lado.
		// Sin el modo de sincronización: es de esta máquina, y una réplica
		// vuelve a full salvo que lo pida (api.VolumeAttachment.Sync).
		Volumes:   sinSync(mc.Volumes),
		MemBytes:  allocatedBytes(memPath),
		DiskBytes: diskUsage(dir),
		SinAgente: agente == agenteNoEscuchaba,
		ConAgente: agente == agenteEscuchaba,
	}
	// Con qué VMM, kling y macOS se hizo: lo que permite marcarlo obsoleto
	// cuando cambien en vez de fallar al despertar (meta.go).
	m.grabarOrigen(snap, mc)
	if err := m.firmar(snap); err != nil {
		return nil, err
	}
	cerrarVolcado(dir)
	m.priv.EnsureReadable(dir)
	m.overlayDoradoSinJailer(dir)

	b, err := codificarMeta(snap, nil)
	if err != nil {
		return nil, err
	}
	// La marca de fork ANTES del meta: con el meta escrito el snapshot vale y
	// sweepSnapshotLeftovers ya no lo recoge, y sin la marca barrerForks no lo
	// ve. Escrita después (como estaba en Fork), un corte entre las dos dejaba
	// un dorado que no recogía nadie. Al revés no hay hueco: marca sin meta son
	// restos de un commit, que el barrido de restos aparta. El fsync del
	// directorio de writeMeta asienta también su entrada.
	if deFork {
		if err := os.WriteFile(filepath.Join(dir, forkMarca), []byte(mc.ID+"\n"), 0o644); err != nil {
			return nil, fmt.Errorf("marking fork snapshot %s: %w", name, err)
		}
	}
	// Lo mismo con la de un snapshot por imagen (snapshot_imagen.go): sin
	// ella sería un dorado más en `kling snapshots`.
	if marca, ok := m.marcaImagenPendiente(name); ok {
		if err := os.WriteFile(filepath.Join(dir, marcaImagen), marca, 0o644); err != nil {
			return nil, fmt.Errorf("marking image snapshot %s: %w", name, err)
		}
	}
	m.escribirMarcaGloboReposo(dir, mc.ID)
	if err := writeMeta(dir, b); err != nil {
		return nil, err
	}
	// El directorio (mem.file, overlay.ext4...) ya estaba en su forma final
	// antes de este writeMeta; lo que hace falta olvidar es lo que -replace
	// pudo dejar cacheado con el mismo nombre (M-08, M-12).
	m.invalidateSnapCache(name)
	hecho = true
	if conSeguimiento && !deFork {
		c := m.mirarMemoria(mc.ID, memPath)
		c.mapeada, c.digest = false, memDigest
		m.apuntarMemoriaCargada(mc.ID, mc.PID, c)
	}
	// Los digests se acaban de calcular sobre estos mismos ficheros: la
	// primera restauración no tiene que volver a leerlos (1,4 s medidos en la
	// de un fork). Tras reiniciar el daemon se verifican otra vez, como
	// cualquier dorado (integridadYaVista).
	m.anotarIntegridad(name, dir)
	// Los marcadores de sus credenciales: los procesos vivos en el volcado los
	// tienen en memoria, y cada copia tiene que reconocerlos (ver
	// marcadoresDorado). Un fallo deja copias con marcadores nuevos, como
	// antes: se avisa y el dorado vale.
	if !deFork {
		if err := m.guardarMarcadoresDorado(name, mc.ID); err != nil {
			avisosCommit = append(avisosCommit, fmt.Sprintf("recording the credential placeholders of %s: %v; "+
				"processes alive in this template may not reach their credentials in its copies", name, err))
		}
	}
	t.marca("meta")
	log.Printf("commit %s -> %s: %s", mc.Name, name, t)
	// El espejo de su memoria en el almacén, ya, en segundo plano: si no, lo
	// copia entero el primer thaw de una copia congelada en diferencial
	// (cow_memoria.go). No el de un fork: su dorado es temporal.
	if !deFork {
		m.espejarMemoriaDorado(name, mc.Labels)
		// La caché de una capa de modelo ya no sirve a nadie (C9-11). Tras los
		// digests, que la leen la primera vez.
		if mc.Image != "" {
			if _, capa, err := m.imageLayer(mc.Image); err == nil {
				soltarCacheCapa(capa)
			}
		}
	}

	m.bus.Publish(api.Event{Time: time.Now(), Type: api.EvCommitted, ID: mc.ID, Name: name,
		Message: fmt.Sprintf("golden snapshot from %s (%d MiB)", mc.Name, snap.MemBytes>>20)})
	// En una copia: el snap puede ser el de la caché de metas, y los avisos y
	// el desglose (C9-12) son de esta respuesta, no del dorado.
	out := *snap
	out.Warnings = avisosCommit
	out.Timings = t.desglose()
	return &out, nil
}

// Snapshots lista los snapshots dorados y cuántas instancias vivas tiene cada uno.
func (m *Manager) Snapshots() []*api.Snapshot {
	entries, err := os.ReadDir(filepath.Join(m.root, "snapshots"))
	if err != nil {
		return nil
	}

	live := map[string]int{}
	m.mu.RLock()
	for _, mc := range m.byID {
		if mc.From != "" && mc.State == api.StateRunning {
			live[mc.From]++
		}
	}
	m.mu.RUnlock()

	out := make([]*api.Snapshot, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// Los snapshots por imagen son una caché del daemon, no dorados del
		// usuario: tienen su propia lista (SnapshotsImagen).
		if esSnapshotImagen(m.snapDir(e.Name())) {
			continue
		}
		s, disco, err := m.loadSnapshotCached(e.Name())
		if err != nil {
			continue
		}
		s.DiskBytes = disco
		s.Instances = live[e.Name()]
		m.anotarCredencialesPlantilla(s)
		m.marcarObsoleto(s)
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// snapCacheEntry es lo que loadSnapshotCached recuerda de un dorado: el
// snapshot ya parseado y su ocupación en disco, con la huella (mtime de
// meta.json y del directorio) con la que se calcularon. snap NUNCA se entrega
// a quien llama: se clona (ver cloneSnapshot), para que nadie pueda pisar lo
// cacheado escribiendo en DiskBytes/Instances o anotando el que recibió.
type snapCacheEntry struct {
	metaMod int64
	dirMod  int64
	snap    *api.Snapshot
	disco   int64
}

// loadSnapshotCached es loadSnapshot + diskUsage con caché por mtime de
// meta.json y del directorio (M-08).
//
// Antes, Snapshots() releía y parseaba el meta.json y recorría el directorio
// entero de CADA dorado en CADA llamada: el gateway llama a Snapshots() en
// cada tick del reaper y en cada arranque en frío desde un snapshot (runFrom),
// así que con unas pocas decenas de servicios eso es E/S de fondo constante.
// Un dorado no cambia salvo por una anotación o un `commit -replace` con el
// mismo nombre — los dos pasan por writeMeta/removeSnapshot, que invalidan
// esta entrada (ver invalidateSnapCache) — así que memorizar el resultado
// hasta que eso ocurra no pierde ninguna actualización real.
//
// La huella (mtime de meta.json + mtime del directorio) es un cinturón además
// del tirante de la invalidación explícita: cubre cambios que no pasan por
// esas dos funciones, como restaurar un directorio desde la papelera a mano.
func (m *Manager) loadSnapshotCached(name string) (*api.Snapshot, int64, error) {
	dir := m.snapDir(name)
	metaFi, err := os.Stat(filepath.Join(dir, "meta.json"))
	if err != nil {
		return nil, 0, marcado(ErrNoSnapshot, "snapshot %q does not exist", name)
	}
	dirFi, err := os.Stat(dir)
	if err != nil {
		return nil, 0, marcado(ErrNoSnapshot, "snapshot %q does not exist", name)
	}
	metaMod, dirMod := metaFi.ModTime().UnixNano(), dirFi.ModTime().UnixNano()

	m.mu.RLock()
	entry, hay := m.snapCache[name]
	m.mu.RUnlock()
	if hay && entry.metaMod == metaMod && entry.dirMod == dirMod {
		return cloneSnapshot(entry.snap), entry.disco, nil
	}

	snap, err := m.loadSnapshot(name)
	if err != nil {
		return nil, 0, err
	}
	disco := m.discoSnapshot(name)

	m.mu.Lock()
	if m.snapCache == nil {
		m.snapCache = map[string]snapCacheEntry{}
	}
	m.snapCache[name] = snapCacheEntry{metaMod: metaMod, dirMod: dirMod, snap: snap, disco: disco}
	m.mu.Unlock()
	return cloneSnapshot(snap), disco, nil
}

// invalidateSnapCache olvida todo lo cacheado sobre un dorado: el snapshot
// parseado y su disco (loadSnapshotCached), y el tamaño asignado de su
// mem.file (hotMemFilesMiBLocked, M-12). Se llama justo después de escribir su
// meta.json (writeMeta, en Commit y en editMeta) o de apartar su directorio
// (removeSnapshot): la próxima lectura vuelve a mirar el disco en vez de
// servir un dorado que ya no es el que hay ahí.
func (m *Manager) invalidateSnapCache(name string) {
	m.mu.Lock()
	delete(m.snapCache, name)
	delete(m.memAllocCache, name)
	m.mu.Unlock()
}

// cloneSnapshot copia un *api.Snapshot para que quien lo recibe pueda pisar
// DiskBytes o Instances —o anotarlo— sin tocar al que vive en snapCache ni al
// que puede estar leyendo otro goroutine a la vez (mismo motivo que M-03 con
// api.Machine: compartir el slice/map de otro y escribir en el sitio es una
// carrera de datos, no solo un bug de lógica).
func cloneSnapshot(s *api.Snapshot) *api.Snapshot {
	c := *s
	c.Volumes = append([]api.VolumeAttachment(nil), s.Volumes...)
	c.AllowDomains = append([]string(nil), s.AllowDomains...)
	if s.Labels != nil {
		c.Labels = make(map[string]string, len(s.Labels))
		for k, v := range s.Labels {
			c.Labels[k] = v
		}
	}
	if s.Annotations != nil {
		c.Annotations = make(map[string]json.RawMessage, len(s.Annotations))
		for k, v := range s.Annotations {
			c.Annotations[k] = v
		}
	}
	return &c
}

func (m *Manager) loadSnapshot(name string) (*api.Snapshot, error) {
	s, _, _, err := m.loadSnapshotMeta(name)
	return s, err
}

// loadSnapshotMeta es loadSnapshot devolviendo también el meta.json tal cual
// estaba y su versión: lo que editMeta necesita para migrarlo con copia y
// conservar lo que no conoce (ver meta.go).
func (m *Manager) loadSnapshotMeta(name string) (*api.Snapshot, []byte, int, error) {
	// El nombre llega de la URL. Sin validarlo, un "../../etc" saldría del
	// directorio de datos: recorrido de rutas de manual.
	if !validName.MatchString(name) {
		return nil, nil, 0, marcado(ErrInvalidName, "invalid snapshot name: %q", name)
	}
	ruta := filepath.Join(m.snapDir(name), "meta.json")
	b, err := os.ReadFile(ruta)
	if err != nil {
		return nil, nil, 0, marcado(ErrNoSnapshot, "snapshot %q does not exist", name)
	}
	// Uno de un kling más nuevo (schema mayor) es un error y no se toca: ni
	// se restaura ni se anota ni se aparta (esquema.ErrMasNuevo).
	s, v, err := decodificarMeta(ruta, b)
	if err != nil {
		return nil, nil, v, err
	}
	// El DIRECTORIO manda sobre lo que diga el meta.
	//
	// `runFrom` resuelve el snapshot por `snapDir(nombre)`, o sea por directorio.
	// Si el meta declara otro nombre —un meta copiado a mano, un renombrado a
	// medias— el listado enseñaría un servicio que no se puede instanciar, y dos
	// directorios que declaren el mismo nombre saldrían como DUPLICADOS
	// indistinguibles. Observado: `sequentialthinking` apareció dos veces, con
	// tamaños distintos y un solo directorio en disco.
	if s.Name != name {
		log.Printf("snapshot %q: its meta claims the name %q; going with the directory",
			name, s.Name)
		s.Name = name
	}
	return s, b, v, nil
}

// verifyIntegrity comprueba que el rootfs dorado y el volcado de estado no se
// corrompieron desde que se congelaron.
//
// DECISIÓN — qué se hashea y qué no:
//
//	overlay.ext4 (rootfs), snap.file y mem.file -> SÍ, la PRIMERA vez.
//
// El fichero de memoria es el grande —cientos de MiB— y restaurar promete ~30 ms;
// leerlo entero por sha256 en cada thaw tiraría esa cifra por tierra. Por eso
// estuvo fuera hasta B2: sin su hash, quien reescribiera el mem.file de un
// dorado conservando tamaño y fecha cambiaba la RAM de todas sus copias sin
// que nada lo viera. Ahora va en árbol (los huecos de la perforación no se
// leen) y, como los otros dos, una sola vez por dorado (abajo).
//
// CORRECCIÓN, medida: la versión anterior de esta nota daba por hecho que "el
// rootfs y el snap.file son pequeños". No lo son. El overlay dorado son 512 MiB
// nominales, y sha256 los lee ENTEROS —los huecos de un fichero disperso se leen
// como ceros, y por el hash pasan igual—. Medido en fc-test: hashearlo cuesta
// 2.866 ms de los 4.280 que tarda una instanciación, el 67%.
//
// El razonamiento era bueno; el supuesto estaba mal por dos órdenes de magnitud.
//
// Lo que arregla el desfase no es hashear menos sino hashear MENOS VECES: un
// dorado es INMUTABLE desde que se congela, así que verificarlo en cada una de
// las 142 instanciaciones no aporta nada sobre verificarlo en la primera. Se
// recuerda el veredicto y se reusa mientras el fichero no cambie de tamaño ni de
// fecha; si cambia, se vuelve a verificar. Un dorado corrupto se sigue detectando,
// y se detecta igual de pronto.
//
// Los snapshots anteriores a esta comprobación no tienen digests grabados: se
// saltan en vez de fallar, o reimportar dejaría de ser opcional para todos.
// Solo los que tampoco tienen firma (y esos ya solo se restauran con
// daemon.require_signed off, comprobarFirma): uno firmado sin ningún digest
// no lo escribió kindling (A2).
func (m *Manager) verifyIntegrity(snap *api.Snapshot, snapDir string) error {
	if snap.RootfsSHA256 == "" && snap.RootfsDigest == "" && snap.SnapSHA256 == "" && snap.MemDigest == "" {
		if snap.Signature != "" {
			return marcado(errCorrupto, "template %q is signed but has no digests to verify it against; recreate it:\n%s",
				snap.Name, remedioDorado(snap.Name))
		}
		return nil // snapshot legacy: no hay digests que comprobar
	}
	// El disco de solo lectura, en cada restauración: son dos stat con la
	// caché caliente, y una imagen se puede reemplazar sin tocar el dorado.
	if err := m.comprobarDiscoBase(snap); err != nil {
		return err
	}
	// La huella se toma ANTES de hashear: es la de los ficheros que se van a
	// leer. Tomada después, un cambio a medio hashear quedaba anotado como
	// verificado y ya no se volvía a mirar mientras viviera el daemon.
	huella, hayHuella := huellaDe(snapDir)
	if hayHuella && m.integridadVista(snap.Name, huella) {
		return nil
	}
	rootfs := snap.RootfsDigest // v2: en árbol; los dorados de antes, sha256 plano
	if rootfs == "" {
		rootfs = snap.RootfsSHA256
	}
	for _, chk := range []struct{ file, want string }{
		{"overlay.ext4", rootfs},
		{"snap.file", snap.SnapSHA256},
		{"mem.file", snap.MemDigest}, // vacío en los dorados de antes de B2
	} {
		if chk.want == "" {
			continue
		}
		got, hojas, ok, err := digest.MatchesLeaves(filepath.Join(snapDir, chk.file), chk.want)
		if err != nil {
			return fmt.Errorf("couldn't read %s to verify its integrity: %w", chk.file, err)
		}
		if !ok {
			return marcado(errCorrupto, "snapshot %q is corrupt: %s doesn't match what was frozen "+
				"(sha256 expected %s…, found %s…). Reimport it with `kling mcp import %s -force`",
				snap.Name, chk.file, digestCorto(chk.want), digestCorto(got), snap.Name)
		}
		if chk.file == "mem.file" {
			m.hojasMem.apuntar(got, hojas)
		}
	}
	if trasHashearIntegridad != nil {
		trasHashearIntegridad()
	}
	if hayHuella {
		m.anotarHuella(snap.Name, huella)
	}
	return nil
}

// trasHashearIntegridad, si no es nil, corre entre hashear un dorado y anotar
// su veredicto (verifyIntegrity). Solo para los tests.
var trasHashearIntegridad func()

// errCorrupto marca que un dorado no está como se congeló (verifyIntegrity):
// no es algo pasajero que se arregle reintentando.
var errCorrupto = errors.New("corrupt golden snapshot")

// digestCorto da los 12 primeros caracteres del hex de un digest, con o sin
// prefijo de algoritmo.
func digestCorto(d string) string {
	if i := strings.LastIndexByte(d, ':'); i >= 0 {
		d = d[i+1:]
	}
	return d[:min(12, len(d))]
}

// huellaSnapshot describe los ficheros verificados sin leerlos: tamaño y fecha de
// los tres que se hashean. Basta para saber si el dorado sigue siendo el mismo, y
// cuesta tres stat en vez de cientos de MiB de sha256. Un mem.file que no está
// (no pasa en un dorado de verdad) cuenta como tamaño y fecha 0.
//
// No se mira ctime, que root no puede falsear: cada restauración con jailer
// hace un enlace duro al dorado, y eso lo cambia. Contra quien conserve tamaño
// y fecha a propósito protege la verificación tras reiniciar el daemon.
type huellaSnapshot struct {
	tam   [3]int64
	fecha [3]int64
}

func huellaDe(snapDir string) (huellaSnapshot, bool) {
	var h huellaSnapshot
	for i, f := range [3]string{"overlay.ext4", "snap.file", "mem.file"} {
		st, err := os.Stat(filepath.Join(snapDir, f))
		if err != nil {
			if i == 2 && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return h, false
		}
		h.tam[i] = st.Size()
		h.fecha[i] = st.ModTime().UnixNano()
	}
	return h, true
}

// integridadYaVista dice si este dorado, EXACTAMENTE como está ahora en disco, ya
// pasó la verificación. El veredicto vive en memoria y no en disco a propósito:
// tras reiniciar el daemon se vuelve a verificar una vez, que es barato y cubre
// una corrupción ocurrida mientras estaba parado.
func (m *Manager) integridadYaVista(name, snapDir string) bool {
	h, ok := huellaDe(snapDir)
	return ok && m.integridadVista(name, h)
}

// integridadVista dice si la huella h de name es la que pasó la verificación.
func (m *Manager) integridadVista(name string, h huellaSnapshot) bool {
	m.mu.RLock()
	visto, hay := m.integridad[name]
	m.mu.RUnlock()
	return hay && visto == h
}

func (m *Manager) anotarIntegridad(name, snapDir string) {
	if h, ok := huellaDe(snapDir); ok {
		m.anotarHuella(name, h)
	}
}

// anotarHuella apunta h como la huella verificada de name.
func (m *Manager) anotarHuella(name string, h huellaSnapshot) {
	m.mu.Lock()
	if m.integridad == nil {
		m.integridad = map[string]huellaSnapshot{}
	}
	m.integridad[name] = h
	m.mu.Unlock()
}

// huellaKernel es el kernelSHA256 cacheado de Manager.kernelSHA, junto con el
// tamaño y la fecha del vmlinux que lo produjeron (K2). Igual que huellaSnapshot:
// basta un stat para saber si sigue valiendo, en vez de volver a hashear.
type huellaKernel struct {
	tam   int64
	fecha int64
	hash  string
}

// kernelHash devuelve el sha256 del kernel en uso (KernelPath), cacheado por
// tamaño+fecha del fichero (K2).
//
// Se pide en cada Commit y en cada runFrom, y rehashear un vmlinux de varias
// decenas de MiB en cada restauración sería justo el tipo de coste que este
// proyecto existe para evitar. El vmlinux es un fichero compartido por todas
// las microVMs y solo cambia cuando alguien reconstruye el kernel (K1) o lo
// reemplaza a mano; entre esos dos momentos, tamaño y fecha no se mueven.
func (m *Manager) kernelHash() (string, error) {
	path := m.KernelPath()
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	tam, fecha := st.Size(), st.ModTime().UnixNano()

	m.mu.RLock()
	h := m.kernelSHA
	m.mu.RUnlock()
	if h.hash != "" && h.tam == tam && h.fecha == fecha {
		return h.hash, nil
	}

	hash, err := digest.File(path)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	m.kernelSHA = huellaKernel{tam: tam, fecha: fecha, hash: hash}
	m.mu.Unlock()
	return hash, nil
}

// overlayDoradoSinJailer deja escribible por el grupo del VMM el overlay de un
// dorado, SOLO sin jailer (KLING_JAILER=0): ahí Firecracker abre la ruta del
// host tal cual al cargar el snapshot, en lectura y escritura, y no hay jail
// donde darle su propia copia bajo esa ruta. Con jailer (el modo por defecto)
// el dorado queda de solo lectura: ver runFrom.
func (m *Manager) overlayDoradoSinJailer(snapDir string) {
	if !m.priv.Enabled || m.jailerJailed {
		return
	}
	_ = os.Chmod(filepath.Join(snapDir, "overlay.ext4"), 0o660)
}

// avisoKernel dice, para el log, si el kernel instalado ahora no es el mismo
// con el que se congeló `que` (K2), o "" si lo es o no se sabe.
//
// Es un aviso y no un error: ni restaurar un dorado ni descongelar usan
// vmlinux. El kernel del invitado viaja dentro de mem.file con el resto de su
// memoria, y Firecracker no vuelve a leer el fichero (runFrom y Thaw ni
// siquiera lo enlazan en el jail). Negarse dejaba sin servicio todos los
// dorados y las congeladas tras reconstruir el kernel (K1), y funcionarían
// perfectamente. Lo que sí usaría el kernel nuevo es el siguiente ARRANQUE EN
// FRÍO de esa plantilla o máquina: para eso queda el aviso.
//
// recordedSHA vacío es anterior a este campo: nada que comparar.
func (m *Manager) avisoKernel(recordedSHA, que string) string {
	err := m.kernelIgual(recordedSHA)
	if !errors.Is(err, errKernelCambiado) {
		return ""
	}
	return fmt.Sprintf("%s was frozen with a different kernel than the one installed now; "+
		"restoring doesn't use it (the guest kernel lives in its memory), but a cold boot would", que)
}

// errKernelCambiado es que el kernel instalado no es el grabado al congelar.
var errKernelCambiado = errors.New("the kernel changed")

// avisoIPv6Invitado dice, para el log y el bus de eventos, si las instancias
// del dorado `name` arrancan con el módulo IPv6 del kernel todavía cargado
// (F2): "" si el dorado ya lleva GuestIPv6Off, o si a este dorado ya se le
// avisó antes en la vida de este daemon (sync.Map, igual que resyncAvisado:
// un aviso por dorado, no uno por instancia).
//
// Es un aviso y no un bloqueo: `applyIPv6Barrier` cierra el paso en el
// namespace del host lo mismo con o sin este campo (defensa en profundidad,
// no la única capa) — ver SECURITY.md, "IPv6: cerrado, no solo ausente". Lo
// que falta en estos dorados es la capa de dentro: el invitado, si el módulo
// sigue cargado, aún podría auto-asignarse una link-local en su propia pila.
func (m *Manager) avisoIPv6Invitado(name string, guestIPv6Off bool) string {
	if guestIPv6Off {
		return ""
	}
	if _, yaAvisado := m.ipv6Avisado.LoadOrStore(name, true); yaAvisado {
		return ""
	}
	return fmt.Sprintf("snapshot %q was frozen before the IPv6 barrier: its guest kernel still has "+
		"the IPv6 module loaded (the host namespace blocks it either way, see SECURITY.md). "+
		"To fix this instance's lineage, commit a fresh golden from a machine booted with the "+
		"current kindling (`kling commit -replace <machine> %s`)", name, name)
}

// kernelIgual compara recordedSHA con el kernel instalado ahora; vacío se
// acepta (anterior al campo). Es la parte común de avisoKernel (dorados)
// y del Thaw de una warm (sello del volcado, ver kernelDelVolcado).
func (m *Manager) kernelIgual(recordedSHA string) error {
	if recordedSHA == "" {
		return nil
	}
	actual, err := m.kernelHash()
	if err != nil {
		return fmt.Errorf("hashing the current kernel: %w", err)
	}
	if actual != recordedSHA {
		return errKernelCambiado
	}
	return nil
}

// RemoveSnapshot borra un snapshot dorado, salvo que tenga instancias vivas.
func (m *Manager) RemoveSnapshot(name string) error { return m.removeSnapshot(name, false) }

// removeSnapshot es RemoveSnapshot; propio=true lo llama el commit que TIENE la
// reserva de ese nombre (el camino de -replace), que no debe toparse con ella.
//
// Se niega mientras alguien más tenga reservado el snapshot: un commit que lo
// está escribiendo o una restauración (runFrom) que lo está leyendo. La
// restauración reserva ANTES de leer nada y no aparece en byID hasta mucho
// después —copiar el overlay dorado, montar la red—, así que mirar solo las
// instancias vivas dejaba borrar el mem.file bajo un LoadSnapshot en curso, que
// fallaba con un ENOENT crudo (M-15).
//
// La comprobación y la retirada del directorio van bajo el MISMO m.mu, y la
// retirada es un rename a la papelera (instantáneo, como en el barrido): entre
// "nadie lo usa" y "ya no está" no cabe una reserva nueva. El borrado de verdad,
// que con un mem.file de GiB tarda, va después y sin cerrojo.
func (m *Manager) removeSnapshot(name string, propio bool) error {
	// Las copias precalentadas son instancias vivas del snapshot: sin
	// retirarlas, borrarlo se negaría (fondo.go).
	if !propio {
		m.vaciarFondo(name, true)
	}
	destino, restos, rerr, err := m.retirarSnapshot(name, propio, m.apartarSnapshot)
	if err != nil {
		return err
	}
	if restos {
		log.Printf("snapshot %q: removing the leftovers of an interrupted commit", name)
	}
	// Y su veredicto de integridad: ya no describe nada, y sin borrarlo el
	// mapa crecía con cada nombre que llegó a existir.
	m.mu.Lock()
	delete(m.integridad, name)
	m.mu.Unlock()
	// Y su anclado en RAM, si lo tenía (C9-10): también al reemplazarlo, que
	// el mapeo es del fichero que se va.
	m.soltarAnclado(name)
	// Sus credenciales se van con ella (al borrar, no al reemplazar: un
	// commit -replace las conserva). El almacén va sellado solo con el nombre,
	// así que si se quedara, la siguiente plantilla con ese nombre las heredaría.
	var errCred error
	if !propio {
		if errCred = m.borrarCredencialesPlantilla(name); errCred != nil {
			errCred = fmt.Errorf("snapshot %q: removing its credentials: %w", name, errCred)
		}
	}
	if rerr != nil {
		// Sin papelera (otro sistema de ficheros, permisos): se borra en su
		// sitio, como siempre. La ventana vuelve a existir, pero solo aquí.
		log.Printf("snapshot %q: couldn't move it to the trash (%v); deleting it in place", name, rerr)
		return errors.Join(os.RemoveAll(m.snapDir(name)), errCred)
	}
	return errors.Join(os.RemoveAll(destino), errCred)
}

// retirarSnapshot comprueba que nadie usa el snapshot name y lo quita de su
// sitio con apartar, todo bajo el mismo m.mu (ver removeSnapshot). err es que
// no se puede retirar; rerr, que apartar falló (y el directorio sigue ahí).
func (m *Manager) retirarSnapshot(name string, propio bool, apartar func(string) (string, error)) (destino string, restos bool, rerr, err error) {
	if _, err := m.loadSnapshot(name); err != nil {
		// Sin meta.json pero con directorio: son los restos de un commit que se
		// interrumpió antes de escribirlo (el meta es lo último). Antes esto
		// abortaba aquí, así que esos GiB solo se recuperaban con un rm -rf a
		// mano, y `commit -replace` con el mismo nombre fallaba igual.
		if !restosDeCommit(m.snapDir(name)) {
			return "", false, nil, err
		}
		restos = true
	}

	m.mu.Lock()
	enUso := m.reserved[reservaSnapshot(name)]
	if propio {
		enUso-- // la reserva del propio commit que reemplaza
	}
	if enUso > 0 {
		m.mu.Unlock()
		if restos {
			return "", restos, nil, marcado(ErrSnapshotInUse, "snapshot %q is being committed right now", name)
		}
		return "", restos, nil, marcado(ErrSnapshotInUse, "snapshot %q is in use right now (an instance is being restored from it, "+
			"or it is being committed); retry in a moment", name)
	}
	if !restos {
		var users []string
		for _, mc := range m.byID {
			if snapshotDeOrigen(mc) == name && mc.State != api.StateStopped {
				users = append(users, mc.Name)
			}
		}
		if len(users) > 0 {
			m.mu.Unlock()
			return "", restos, nil, marcado(ErrSnapshotInUse, "snapshot %q has %d live instance(s) (%v)", name, len(users), users)
		}
	}
	destino, rerr = apartar(name)
	m.mu.Unlock()
	// El directorio ya no está donde estaba (o está a punto de dejar de
	// estarlo): lo que loadSnapshotCached/hotMemFilesMiBLocked recordaban de
	// este nombre ya no vale (M-08, M-12).
	m.invalidateSnapCache(name)
	return destino, restos, rerr, nil
}

// sufijoAnterior marca el dorado viejo que un `commit -replace` apartó
// mientras escribe el nuevo: snapshots/.<nombre>.anterior-<ns>. Empieza por
// punto: ni Snapshots ni los barridos lo toman por un snapshot.
const sufijoAnterior = ".anterior-"

// apartarAnterior es el apartar de un commit -replace: el dorado viejo no va
// a la papelera (que se vacía sola), va al lado, para poder devolverlo si el
// nuevo no llega a completarse.
func (m *Manager) apartarAnterior(name string) (string, error) {
	destino := filepath.Join(m.root, "snapshots", "."+name+sufijoAnterior+strconv.FormatInt(time.Now().UnixNano(), 10))
	if err := os.Rename(m.snapDir(name), destino); err != nil {
		return "", err
	}
	return destino, nil
}

// recuperarReemplazos resuelve, al arrancar, los `commit -replace` que un
// daemon anterior dejó a medias: si el nuevo dorado llegó a su meta.json, el
// viejo sobra; si no, el viejo vuelve a su sitio y lo a medias se aparta.
func (m *Manager) recuperarReemplazos() {
	base := filepath.Join(m.root, "snapshots")
	entradas, err := os.ReadDir(base)
	if err != nil {
		return
	}
	for _, e := range entradas {
		nombre, _, ok := strings.Cut(strings.TrimPrefix(e.Name(), "."), sufijoAnterior)
		if !e.IsDir() || !strings.HasPrefix(e.Name(), ".") || !ok || !validName.MatchString(nombre) {
			continue
		}
		anterior := filepath.Join(base, e.Name())
		_, err := m.loadSnapshot(nombre)
		if esquema.EsMasNuevo(err) {
			// El nuevo lo escribió un kling más nuevo: está entero, pero este
			// binario no lo entiende. No se decide nada; los dos se quedan.
			log.Printf("snapshot %q: %v; leaving the old one at %s", nombre, err, anterior)
			continue
		}
		if err == nil {
			log.Printf("snapshot %q: the replacement finished before the daemon stopped; removing the old one", nombre)
			_ = os.RemoveAll(anterior)
			continue
		}
		if _, err := os.Stat(m.snapDir(nombre)); err == nil {
			if _, err := m.apartarSnapshot(nombre); err != nil {
				log.Printf("snapshot %q: couldn't set the unfinished replacement aside (%v); the old one stays at %s",
					nombre, err, anterior)
				continue
			}
		}
		if err := os.Rename(anterior, m.snapDir(nombre)); err != nil {
			log.Printf("snapshot %q: couldn't restore the old one from %s: %v", nombre, anterior, err)
			continue
		}
		m.invalidateSnapCache(nombre)
		log.Printf("snapshot %q: the replacement didn't finish; the previous snapshot is back", nombre)
	}
}

// apartarSnapshot mueve el directorio del snapshot a la papelera y devuelve
// dónde quedó. Solo renombra: se puede (y se debe) llamar con m.mu tomado.
func (m *Manager) apartarSnapshot(name string) (string, error) {
	papelera := filepath.Join(m.root, "machines", papeleraDir)
	if err := os.MkdirAll(papelera, 0o700); err != nil {
		return "", err
	}
	destino := filepath.Join(papelera, fmt.Sprintf("snap-%s-%d", name, time.Now().UnixNano()))
	if err := os.Rename(m.snapDir(name), destino); err != nil {
		return "", err
	}
	return destino, nil
}

// apartarParaReemplazo retira el snapshot name para que un commit -replace
// escriba el nuevo, sin borrarlo: devuelve dónde quedó (ver apartarAnterior).
func (m *Manager) apartarParaReemplazo(name string) (string, error) {
	destino, _, rerr, err := m.retirarSnapshot(name, true, m.apartarAnterior)
	if err != nil {
		return "", err
	}
	if rerr != nil {
		return "", fmt.Errorf("setting the old snapshot aside: %w", rerr)
	}
	return destino, nil
}

// explainRestoreErr traduce los fallos de restauración de Firecracker con causa
// conocida a un error que dice qué pasó y qué hacer. Los que no reconoce pasan
// intactos: adornar un error sin entenderlo es peor que dejarlo crudo.
//
// El caso que motiva esto: el snapshot graba la frecuencia del TSC del host, y
// esa frecuencia se mide de nuevo en cada arranque — tras reiniciar el host,
// TODOS los snapshots anteriores dejan de restaurar a la vez, con un
// "Could not set TSC scaling ... Invalid argument (os error 22)" que no apunta
// a nada. La recuperación es siempre la misma: rehacer el snapshot.
func explainRestoreErr(err error, what, remedy string) error {
	if !api.EsFalloTSC(err) {
		return err
	}
	return fmt.Errorf("%s can't be restored on this host: the snapshot records the CPU's TSC "+
		"frequency, which changes on every host boot, so a host reboot invalidates every "+
		"snapshot taken before it (this is a Firecracker limitation, not corruption).\n"+
		"Recover by recreating it:\n%s\nUnderlying error: %v", what, remedy, err)
}

// runFrom instancia una microVM desde un snapshot dorado.
//
// Todas las instancias mapean el MISMO fichero de memoria: Firecracker lo mapea
// en privado, así que comparten las páginas que no escriben y solo divergen las
// que tocan. La segunda instancia y las siguientes salen casi gratis en RAM.
func (m *Manager) runFrom(ctx context.Context, req api.RunRequest) (*api.Machine, error) {
	return m.runFromCon(ctx, req, nil)
}

// runFromCon es runFrom; con ai, la restauración de un snapshot por imagen
// (snapshot_imagen.go): req viene ya normalizada por run como para un
// arranque en frío, nada se hereda del snapshot salvo lo que ya fija su clave
// (vCPU, memoria, disco, exec), y lo propio de la máquina se le da tras el
// resync. Para quien la ve, una máquina arrancada en frío.
func (m *Manager) runFromCon(ctx context.Context, req api.RunRequest, ai *arranqueImagen) (*api.Machine, error) {
	// Una copia que no se pone viva se descarta y se restaura otra, una vez
	// (copia_muerta.go).
	return conCopiaDeRepuesto(ctx, req.Name, func() { m.puertaRetroceder("dead copy", origenPuerta(req), false) }, func() (*api.Machine, error) {
		return m.runFromUna(ctx, req, ai)
	})
}

// runFromUna es una restauración de runFromCon.
func (m *Manager) runFromUna(ctx context.Context, req api.RunRequest, ai *arranqueImagen) (*api.Machine, error) {
	// Las fases, en el log, solo de las de un snapshot por imagen: es lo que
	// sustituye a un arranque en frío y lo que hay que poder comparar.
	fases := nuevoCronoCreacion()
	// Antes de reservar el snapshot y de publicar nada (ver Run).
	if m.JailerBlocked != "" {
		return nil, errors.New(m.JailerBlocked)
	}
	// El snapshot queda RESERVADO mientras dure la restauración, desde antes de
	// leer su meta.json: RemoveSnapshot se niega a borrarlo mientras tanto. Sin
	// esto, un `kling snapshots rm` durante la copia del overlay o el montaje de
	// la red —la ventana más ancha del daemon, antes de aparecer en byID— le
	// quitaba el mem.file a LoadSnapshot (M-15). Se suelta al volver: para
	// entonces la instancia, si arrancó, ya cuenta como viva en byID. El
	// nombre se valida antes: no se reserva "snap:../../etc".
	if !validName.MatchString(req.From) {
		return nil, fmt.Errorf("invalid snapshot name: %q", req.From)
	}
	defer m.reserveDir(reservaSnapshot(req.From))()

	// Cacheado (M-08): esto se llama en cada instanciación desde este dorado, y
	// el meta.json no cambia entre una y la siguiente.
	snap, _, err := m.loadSnapshotCached(req.From)
	if err != nil {
		return nil, err
	}
	// Carpetas vivas (run() ya rechazó las copias): solo en una plantilla cuyo
	// agente espera ese mismo número antes de lanzar el servicio. En otra, el
	// servicio ya corre en la memoria del dorado sin ellas.
	if len(req.Shares) > 0 && len(req.Shares) != snap.ShareWait {
		if snap.ShareWait == 0 {
			return nil, fmt.Errorf("%w: template %s was not saved waiting for shared folders, and its service is already running without them; "+
				"save one from a machine started with share_wait (kling run -share-wait N), or boot cold with -image", ErrShareRequest, req.From)
		}
		return nil, fmt.Errorf("%w: template %s waits for %d shared folder(s) and is being given %d", ErrShareRequest, req.From, snap.ShareWait, len(req.Shares))
	}
	// OBSOLETO: hecho con un VMM que el de ahora no sabe cargar. Se falla
	// aquí, antes de hashear, copiar ni arrancar nada: el error crudo del VMM
	// al cargar no dice que la causa es la actualización (meta.go).
	if causa := m.causaObsoletoEn(snap.VMM, snap.Arch, m.snapDir(req.From)); causa != "" {
		if ai != nil {
			ai.danado = true
		}
		return nil, errObsoleto(req.From, causa)
	}

	// INTEGRIDAD. Antes de tocar nada: si el rootfs dorado o el volcado de estado
	// se corrompieron en disco desde que se congelaron, restaurar produciría una
	// microVM en un estado que ya no es el suyo —o un pánico del invitado— sin una
	// sola señal de la causa. Se falla aquí, claro y pronto, antes de copiar el
	// overlay y de arrancar el VMM.
	if err := m.comprobarFirma(snap); err != nil {
		if ai != nil {
			ai.danado = true
		}
		return nil, err
	}
	if err := m.verifyIntegrity(snap, m.snapDir(req.From)); err != nil {
		if ai != nil {
			ai.danado = true
		}
		return nil, err
	}
	// Aquí no se precarga el mem.file del dorado aunque esté frío: leerlo
	// entero compite por el disco con los fallos de página que sí hacen falta
	// (ver TestRunFromUnaNoLeeElDorado). Calentar es cosa de CalentarDorado.
	// KERNEL (K2): solo se avisa. Ver avisoKernel.
	if aviso := m.avisoKernel(snap.KernelSHA256, fmt.Sprintf("snapshot %q", req.From)); aviso != "" {
		log.Print(aviso)
	}
	// IPv6 EN EL INVITADO (F2): solo se avisa, y una vez por dorado. Ver
	// avisoIPv6Invitado.
	// Si la imagen del dorado pide la pila IPv6, no hay nada que avisar: es lo
	// declarado, y rehacer el dorado no lo cambiaría.
	if aviso := m.avisoIPv6Invitado(req.From, snap.GuestIPv6Off || m.ipv6DeReceta(snap.Image) || ai != nil); aviso != "" {
		log.Print(aviso)
		// m.bus es nil en algún arnés de test que ejercita runFrom sin
		// necesitar el bus de eventos para nada más; en producción (NewManager)
		// siempre está.
		if m.bus != nil {
			m.bus.Publish(api.Event{Time: time.Now(), Type: api.EvGuestIPv6, Name: req.From, Message: aviso})
		}
	}

	// La ejecución se encendió (o no) al arrancar la plantilla, en la línea de
	// comandos del kernel que se congeló con la memoria: no se puede conceder al
	// restaurar. Pedirla sobre un snapshot que no la tiene es un error, no un
	// silencio que acabaría en un 404 del invitado.
	if req.AllowExec && !snap.AllowExec {
		return nil, fmt.Errorf("%w: snapshot %q was made from a machine without exec; "+
			"commit one created with allow_exec (kling run -allow-exec) to use it as a sandbox",
			ErrExecNotInSnapshot, req.From)
	}

	// HERENCIA desde el snapshot. RunRequest ya promete que "el resto de campos
	// se heredan del snapshot", y la política de red no era una excepción: sin
	// esto, un servicio importado con -egress internet despertaba SIEMPRE sin
	// red, porque quien lo instancia —el gateway, el fondo, el modo efímero—
	// solo conoce el nombre del snapshot. El síntoma era un "fetch failed"
	// dentro del invitado que no señalaba a ninguna parte.
	//
	// Lo que venga en la petición manda; el snapshot solo rellena el hueco.
	// El de un snapshot por imagen es el de su máquina de preparación (sin
	// red): no se hereda, como no lo heredaría un arranque en frío.
	if req.Egress == "" && ai == nil {
		req.Egress = snap.Egress
		// Los dominios permitidos viajan con el egress: si se hereda uno, se hereda
		// el otro, o un servicio importado con allowlist despertaría con la lista
		// vacía —sin poder salir a ninguno de sus dominios— sin señal de por qué.
		if len(req.AllowDomains) == 0 {
			req.AllowDomains = snap.AllowDomains
		}
	}
	// Credenciales de plantilla (credenciales.go): se entregan al final, con la
	// máquina viva. Se comprueba YA que se van a poder entregar, porque una
	// réplica de un servicio sin su clave es una réplica rota, y mejor decirlo
	// antes de gastar un arranque que descubrirlo por un 401 dentro.
	credsPlantilla, err := m.cargarCredencialesPlantilla(req.From)
	if err != nil {
		return nil, err
	}
	if len(credsPlantilla) > 0 && req.Egress != string(knet.EgressAllowlist) {
		// Los dominios concretos van en el mensaje: "sus dominios" obliga a ir a
		// buscarlos a otro sitio (snapshots inspect) antes de poder arrancar.
		return nil, fmt.Errorf("template %s has credentials, which need -egress allowlist (this instance would have %q); "+
			"run it with -egress allowlist -allow %s, or clear them with kling template credential %s -clear",
			req.From, req.Egress, strings.Join(snap.AllowDomains, ","), req.From)
	}
	// El techo de CPU, igual. El planificador ya lo pasaba a mano, pero `kling
	// run -from` no: la réplica caía al 50 % de un core del daemon aunque el
	// dorado se hubiera hecho con más. Para un modelo VON de 2 vCPU eso es
	// cuatro veces más lento, y el síntoma —un modelo que genera a paso de
	// tortuga— no apunta al snapshot.
	// Precedencia: el flag > el dorado > la receta de la imagen > el valor
	// por defecto de quien pide > el del daemon (ver techoCPUPorDefecto).
	// Fijo (sin impulso de arranque) si lo fijó quien hizo el dorado, o si
	// quien pide trae uno distinto del del dorado: el planificador del gateway
	// manda siempre el del dorado, y eso no es pedirlo.
	cpuFijo := snap.CPUPctFixed || (req.CPUPct > 0 && req.CPUPct != snap.CPUPct)
	if ai != nil {
		// run ya lo decidió como para un arranque en frío.
		cpuFijo = ai.cpuFijo
	}
	if req.CPUPct <= 0 {
		req.CPUPct = snap.CPUPct
	}
	if req.CPUPct <= 0 {
		req.CPUPct = m.techoCPUPorDefecto(snap.Image, max(req.VCPUs, snap.VCPUs), req.CPUPctDefault)
	}

	// Reserva de memoria, igual que en Run y por la misma razón: el gateway
	// despierta varios servicios a la vez cuando el anfitrión aprieta, y sin
	// reservar veían todos la misma memoria libre. Ahora el segundo ve que no
	// cabe y el gateway hace sitio antes de reintentar.
	// La clave de compartición es el snapshot de origen: todas sus instancias
	// mapean el MISMO mem.file dorado, así que la segunda y siguientes solo
	// reservan su fracción divergente. Es aquí donde la densidad se vuelve real.
	// Las etiquetas del snapshot se heredan; las de la petición mandan. Se
	// calculan aquí porque el dueño que sale de ellas es el de la cuota.
	etiquetas := api.MergeLabels(sinEtiquetasGrafo(snap.Labels), req.Labels)
	// Su disco es una copia del overlay del dorado: su tamaño lógico.
	discoMiB := tamañoLogicoMiB(filepath.Join(m.snapDir(req.From), "overlay.ext4"))
	if ai != nil {
		// Las de la máquina de preparación no son de esta; el disco, el que
		// pidió (su clave lo fija).
		etiquetas, discoMiB = req.Labels, req.DiskMiB
	}
	if err := m.comprobarCuota(etiquetas[api.LabelOwner], UsoCuota{
		Maquinas: 1, MemMiB: memCuota(snap.MemMiB, snap.MemMaxMiB), DiscoMiB: discoCuota(discoMiB)}); err != nil {
		return nil, err
	}
	if err := m.admitir(); err != nil {
		return nil, err
	}
	releaseMem, merr := m.reserveMemoryMakingRoom(ctx, snap.MemMiB, req.From, "")
	if merr != nil {
		return nil, merr
	}
	defer releaseMem()

	// El id, y con él la ranura de red del fondo, se toman al final de los
	// filtros baratos (cuota, admisión, memoria): una alta rechazada antes no
	// quema una ranura. Si la creación se abandona antes de asignarRed, la
	// ranura se descarta en el acto (no espera al plazo de Recoger).
	id := m.nuevoIDMaquina()
	if req.Name == "" {
		req.Name = req.From + "-" + id[:6]
		if ai != nil {
			req.Name = snap.Image + "-" + id[:6] // como en frío
		}
	}
	defer m.ranuraDescartar(id)

	// El directorio nace RESERVADO: desde aquí hasta la entrada en byID —copiar
	// el overlay dorado, resolver volúmenes, montar la red— es de lejos la
	// ventana más ancha del daemon, y el barrido de huérfanos corre cada 10 s en
	// cuanto el disco aprieta. Ver makeMachineDir.
	dir, unreserve, err := m.makeMachineDir(id)
	if err != nil {
		return nil, err
	}
	defer unreserve()

	// Copia del overlay dorado: mismo contenido, fichero propio. Compartirlo
	// haría que las instancias se pisaran el disco entre ellas. Con reflink
	// (nativo o en el almacén) la copia comparte los bloques del dorado hasta
	// que la instancia escribe: coste constante, sea cual sea su tamaño (ver
	// cow.go).
	fases.marca(fcChecks)
	overlay := filepath.Join(dir, "overlay.ext4")

	// Namespace propio, pero con tap0 y la misma IP interna que tenía la máquina
	// al congelarse: es lo que permite que un solo snapshot sirva para N copias.
	egress, err := knet.ParseEgress(req.Egress)
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	// El volumen se resuelve ANTES de arrancar nada: si se pide uno sobre un
	// snapshot que no lo lleva, hay que decirlo aquí y no tras el arranque.
	// El volumen se HEREDA del snapshot, igual que la política de salida: quien
	// despierta un servicio no tiene por qué saber con qué volumen se importó,
	// y el gateway desde luego no lo sabe.
	if len(req.VolumeSet()) == 0 {
		req.Volumes = snap.VolumeSet()
	}
	vols, verr := m.reservarVolumenes(req, id, req.Name)
	// Igual que en Run: se suelta al salir, haya publicado o no. Aqui la ventana
	// era la mas ancha del daemon —incluye copiar el overlay del dorado— y por
	// eso reservar es lo que de verdad la cierra.
	defer m.soltarReservas(id)
	if verr != nil {
		os.RemoveAll(dir)
		return nil, verr
	}
	shares, serr := m.resolveShares(ctx, req, vols)
	if serr != nil {
		os.RemoveAll(dir)
		return nil, serr
	}
	var shareAtts []api.ShareAttachment
	for _, sh := range shares {
		// La máquina de la plantilla se creó sin carpetas, así que tampoco
		// con dispositivos virtio-fs (no se añaden en caliente): por FUSE.
		sh.att.Transport = ""
		shareAtts = append(shareAtts, sh.att)
	}
	for _, v := range vols {
		if !v.readOnly {
			repairVolume(ctx, v.path)
		}
	}
	// El CONJUNTO de discos quedó fijado al congelar: Firecracker no admite
	// añadir ni quitar discos a una VM restaurada. Solo se puede reapuntar cada
	// uno a otro fichero, así que el número tiene que coincidir exactamente.
	grabados := snap.VolumeSet()
	if n, quiere := len(grabados), len(vols); n != quiere {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("service %q was imported with %d volume(s) and is being given %d.\n"+
			"A restored microVM can't have disks added or removed: reimport it if you want to change it",
			req.From, n, quiere)
	}
	// El MODO tampoco se puede cambiar, y esto es lo que impedía verlo.
	//
	// PatchDrive solo reapunta el fichero: is_read_only quedó fijado al congelar,
	// igual que el conjunto de discos. Pedir :ro sobre un snapshot que se congeló
	// en escritura no monta nada en solo lectura — monta en ESCRITURA y encima
	// engaña a la contabilidad, que lo apunta como lector y deja entrar a más.
	// El resultado son varios ext4 montados en escritura sobre el mismo fichero,
	// que es exactamente lo que el resto de este fichero existe para impedir.
	//
	// El punto de montaje va por el mismo camino: viaja en la línea de comandos
	// del kernel, que se congeló con la memoria.
	for i, v := range vols {
		g := grabados[i]
		if v.readOnly != g.ReadOnly {
			os.RemoveAll(dir)
			modo := func(ro bool) string {
				if ro {
					return "read-only"
				}
				return "write"
			}
			return nil, fmt.Errorf("volume %q was frozen in %s and is being requested in %s.\n"+
				"The mode is RECORDED in the snapshot and can't change on restore: "+
				"reimport the service if you want the other one",
				v.name, modo(g.ReadOnly), modo(v.readOnly))
		}
		if v.mount != g.Mount {
			os.RemoveAll(dir)
			return nil, fmt.Errorf("volume %q was frozen mounted at %s and is being requested at %s.\n"+
				"The mount point travels in the kernel command line, which was frozen "+
				"with memory: reimport the service if you want to move it",
				v.name, g.Mount, v.mount)
		}
	}

	netcfg, err := m.asignarRed(id)
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	// Disco y red a la vez (clonarYMontarRed): se esperan los dos antes de ceder.
	modoCoW, esperarHost, err := m.clonarYMontarRed(ctx, fases, dir, netcfg, id, egress, req.AllowDomains,
		func(ctx context.Context) (string, error) {
			return m.clonarOverlayInstancia(ctx, req.From, filepath.Join(m.snapDir(req.From), "overlay.ext4"), id, overlay)
		})
	// En el almacén, el overlay no vive en dir: los fallos de antes de
	// publicarla, que solo borran dir, lo dejaban ahí hasta el barrido.
	// Publicada, lo recoge su borrado (limpiarMaquina) como el de cualquiera.
	publicada := false
	if modoCoW == cowModoStore {
		defer func() {
			if !publicada {
				m.borrarOverlayAlmacen(id)
			}
		}()
	}
	if err != nil {
		return nil, err
	}
	// Con el overlay en el almacén, overlay es un enlace a él y Own (chown, que
	// sigue enlaces) se lo daría en propiedad al VMM: ahí es del daemon y el VMM
	// lo usa por grupo (ver clonarInstancia).
	// Y el overlay normal, por descriptor abierto con O_NOFOLLOW: un enlace
	// plantado en su sitio no lleva el chown a un fichero de fuera (B-4).
	err = m.priv.Own(dir)
	if err == nil && modoCoW != cowModoStore {
		err = m.priv.OwnNoFollow(overlay)
	}
	if err != nil {
		m.desmontarRed(netcfg, id)
		os.RemoveAll(dir)
		return nil, err
	}

	creada := time.Now()
	from, deImagen := req.From, ""
	if ai != nil {
		from, deImagen = "", req.From
	}
	mc := &api.Machine{
		ID: id, Name: req.Name, Image: snap.Image, From: from, ImageSnapshot: deImagen,
		State: api.StateCreated, VCPUs: snap.VCPUs, MemMiB: snap.MemMiB, MemMaxMiB: snap.MemMaxMiB,
		DiskMiB: discoMiB,
		IP:      netcfg.NSIP, NetIndex: netcfg.Index, Egress: string(egress),
		AllowDomains: req.AllowDomains,
		HostPorts:    req.HostPorts,
		TTLSeconds:   req.TTLSeconds, CPUPct: req.CPUPct, CPUPctFixed: cpuFijo,
		Volumes:   attachments(vols),
		AllowExec: snap.AllowExec, OnTTL: req.OnTTL,
		// El entorno es el del dorado: está en su memoria (entorno.go).
		EnvKeys:   snap.EnvKeys,
		ShareWait: snap.ShareWait,
		Shares:    shareAtts,
		Labels:    etiquetas,
		CreatedAt: creada,
		TTLAt:     &creada,
		// El tope del overlay, ya con el disco recién copiado y antes de que
		// lo toque ningún VMM (cow_vigilante.go).
		OverlayMaxBytes: topeOverlayAlCrear(overlay, discoMiB),
	}
	if ai != nil {
		// Lo suyo, como en frío: sus nombres de variables y su comando.
		mc.EnvKeys, mc.ShareWait, mc.NetMiBps = api.MachineEnvKeys(ai.env), 0, req.NetMiBps
		if ai.comando != nil {
			mc.Entrypoint, mc.Cmd = ai.comando.Entrypoint, ai.comando.Cmd
		}
	}
	// El cerrojo de ciclo de vida, igual que en Run y por lo mismo (M-06): sin
	// él, un Remove concurrente veía la máquina en created con PID 0, borraba
	// su directorio y su entrada, y esta función seguía restaurando un VMM que
	// acababa huérfano. Justo antes de publicarla: hasta aquí nadie puede
	// nombrarla (ver doc.go).
	soltarCiclo := m.lockUnaVez(id)
	defer soltarCiclo()
	defer m.marcarCreando(id, origenPuerta(req))()
	// La cuota de su dueño se decide al publicarla (cuota_inquilino.go).
	if err := m.publicarCon(ctx, mc); err != nil {
		m.desmontarRed(netcfg, id)
		os.RemoveAll(dir)
		return nil, err
	}
	publicada = true
	if ai != nil {
		ai.id = id
	}

	// La máquina queda en disco ANTES de que exista su VMM (ver persistirYa);
	// si no puede, no se lanza. Va ANTES de la puerta: la escritura (fsync) no
	// debe ocupar un hueco de las restauraciones que cargan en KVM.
	if err := m.persistirYa(); err != nil {
		m.desmontarRed(netcfg, id)
		m.fail(mc, err)
		return nil, err
	}
	fases.marca(fcPersist)

	var sock string
	var pid int
	var c *fc.Client
	snapDir := m.snapDir(req.From)

	// El VMM nace ya en su cgroup, como en Thaw, con el techo de ARRANQUE: un
	// núcleo entero mientras restaura y hasta que contesta su agente (resync);
	// después, el configurado. El defer lo baja en cualquier salida. Ver
	// arranque_cpu.go. El techo por defecto, bajo el candado: mc está
	// publicada desde arriba, y List()/Get()/persist() la copian desde otras
	// goroutines (M-02).
	if mc.CPUPct <= 0 {
		m.mu.Lock()
		mc.CPUPct = techoDelDaemon(mc.VCPUs)
		m.mu.Unlock()
	}
	impulso := m.nuevoImpulso(id, mc.CPUPct, mc.VCPUs, mc.CPUPctFixed)
	defer impulso.fin()
	cg := m.cgroupParaLanzar(id, impulso.tope, memoriaCgroup(mc))
	if cg != nil {
		defer cg.Close()
	}
	var enCg bool

	// abortar es la única salida de error a partir de aquí.
	//
	// m.fail() llama a kill(), que lee el PID de la MÁQUINA, y ese PID no se
	// escribe hasta el final de esta función: sin matar explícitamente el proceso
	// que acabamos de lanzar, cada restauración fallida —un snapshot con el TSC
	// invalidado tras reiniciar el host, por ejemplo— deja un firecracker vivo
	// reteniendo su RAM, invisible para `kling ps` y para la contabilidad de
	// memoria. El arranque en frío ya aprendió esta lección (ver Run); este
	// camino no la había copiado.
	abortar := func(err error) (*api.Machine, error) {
		// Antes de matarlo: si la API se cortó porque el VMM ya había muerto,
		// el error lo dice (y no un EOF a secas).
		err = m.vmmCaido(err, id, pid)
		if pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		m.desmontarRed(netcfg, id)
		m.fail(mc, err)
		return nil, err
	}
	if m.JailerBlocked != "" {
		return abortar(errors.New(m.JailerBlocked))
	}
	if m.jailerJailed {
		// Restauración dentro de un jail: firecracker corre chrooteado. Todo lo
		// que va a abrir tiene que estar replicado dentro del jail EN SU RUTA
		// ABSOLUTA, porque LoadSnapshot abre cada drive con el path que quedó
		// grabado —comprobado en el laboratorio—.
		//
		// Lo que va dentro: el snapshot y sus discos, el rootfs base, el overlay
		// dorado (que el snapshot abre) y la copia propia, más los volúmenes.
		volPaths := make([]string, len(vols))
		for i, v := range vols {
			volPaths[i] = v.path
		}
		// Los discos de solo lectura de la imagen: la base y, si el servicio se
		// empaquetó por capas, su capa.
		//
		// NO se re-pasa kling.layer= aquí, ni haría falta: la línea de comandos del
		// kernel se congeló DENTRO de la memoria, y el invitado restaurado despierta
		// con la capa ya montada en su tabla de montajes. Lo único que hace falta es
		// que el fichero siga estando donde el snapshot lo grabó — que es justo lo
		// que hace este enlace. Por eso tampoco hay campo Layer en el meta: se
		// resuelve del nombre de la imagen, como la base, y los snapshots viejos no
		// necesitan nada nuevo dentro.
		imgBase, imgLayer, ierr := m.imageLayer(snap.Image)
		if ierr != nil {
			return abortar(ierr)
		}
		toLink := append([]string{
			filepath.Join(snapDir, "snap.file"),
			filepath.Join(snapDir, "mem.file"),
			imgBase,
			imgLayer,
			overlay,
		}, volPaths...)
		// El snapshot grabó la ruta del overlay DEL DORADO, y Firecracker la abre
		// en lectura y escritura al cargarlo, antes de que el PATCH de abajo la
		// cambie por la de esta instancia. En esa ruta, dentro del jail, va la
		// copia propia de la instancia (mismo contenido): el dorado, que es de
		// root y de solo lectura para el VMM, no se le expone nunca.
		if espejo := m.memoriaUnica(req.From); espejo != "" {
			precargarEnFondo(ctx, espejo, precargarDespertar)
		}
		unica := ""
		pid, sock, enCg, err = m.spawnJailed(id, netcfg, cg, func() (err error) {
			if err := m.prepareJail(id, toLink...); err != nil {
				return err
			}
			if unica, err = m.prepararUnica(id, req.From); err != nil {
				return err
			}
			return m.linkComo(id, filepath.Join(snapDir, "overlay.ext4"), overlay)
		})
		if err != nil {
			return abortar(err)
		}
		c = fc.New(sock)
		if err := m.waitSocket(ctx, c, id, pid); err != nil {
			return abortar(err)
		}
		if err := m.montarUnica(id, pid, unica); err != nil {
			return abortar(err)
		}
	} else {
		sock = filepath.Join(dir, "fc.sock")
		_ = os.Remove(sock)
		pid, enCg, err = m.spawn(id, sock, netcfg, cg)
		if err != nil {
			return abortar(err)
		}
		c = fc.New(sock)
		if err := m.waitSocket(ctx, c, id, pid); err != nil {
			return abortar(err)
		}
	}

	// macOS: la política de salida viaja con la instancia, no con el snapshot.
	if err := m.redAntesDeArrancar(ctx, c, id); err != nil {
		return abortar(err)
	}
	m.credsPrevias.Delete(id) // solo la usa el thaw
	fases.marca(fcVMM)

	// Puerta de arranque: restaurar es cargar un snapshot en KVM, tan intensivo
	// como encender en frío, y es EL camino del gateway cuando despierta varios
	// servicios de golpe. Sin acotarlo, esa ráfaga simultánea cuelga el host bajo
	// anidamiento. Se toma aquí, con el VMM ya lanzado y su jail poblado, y no
	// antes: lanzar el proceso, esperar su socket y enlazar los ficheros del jail
	// no tocan KVM, y dentro de la puerta ocupaban ~18 de los ~68 ms que cada
	// alta retenía su hueco en una ráfaga (G-02). Los topes de antes (admisión
	// de memoria, montajes de red) siguen delante. El defer suelta el hueco al
	// volver; si el contexto se cancela en la cola, abortar mata el VMM ya
	// lanzado y deshace lo montado, como un fallo de spawn.
	release, glErr := m.enterRestore(ctx)
	if glErr != nil {
		return abortar(glErr)
	}
	defer release()
	fases.marca(fcGateWait)
	start := time.Now()
	// Pausada: hay que reapuntar el overlay antes de dejarla correr. Con el
	// plazo del volcado y no el de 30 s: cargar también es mover la memoria
	// entera (F-01).
	// Con seguimiento de páginas sucias si la copia se va a congelar en
	// diferencial (diff_volcado.go): solo lo que escriba desde el dorado.
	enDiff := cargarConSeguimiento(ai != nil, m.cow.actual())
	// macOS: las rutas del daemon, para que el VMM no abra las del snap.file
	// (reapuntar.go). En Linux, nil.
	rp, rerr := m.reapuntarDe(ctx, c, pid, func() (*fc.Repoint, error) {
		base, capa, err := m.imageLayer(snap.Image)
		if err != nil {
			return nil, err
		}
		discos := make([]discoDeConfianza, len(vols))
		for i, v := range vols {
			id := grabados[i].DriveID
			if id == "" {
				id = volumeDriveID(i)
			}
			discos[i] = discoDeConfianza{id: id, path: v.path, readOnly: v.readOnly}
		}
		return rutasDeConfianza(m.kernelDe(false), base, capa, overlay, discos), nil
	})
	if rerr != nil {
		return abortar(rerr)
	}
	if err := c.ConPlazo(plazoVolcado(max(snap.MemMiB, snap.MemMaxMiB))).LoadSnapshotRepoint(ctx,
		filepath.Join(snapDir, "snap.file"),
		filepath.Join(snapDir, "mem.file"), false, enDiff, rp); err != nil {
		// Un 507 de kling-hv (sin cupo de VMs) es falta de capacidad.
		err = sinCapacidadVMM(err)
		// Con causa conocida (TSC tras reiniciar el host) se traduce ANTES de
		// propagar: este error acaba en el 502 del gateway y en el CLI, y el
		// texto crudo de Firecracker no le dice a nadie qué hacer.
		err = explainRestoreErr(err, fmt.Sprintf("snapshot %q", req.From), fmt.Sprintf(
			"  kling mcp import %s -force    (imported MCP service)\n"+
				"  kling commit -replace <machine> %s    (manual snapshot)", req.From, req.From))
		// Si no era el TSC, lo que se sepa de con qué se hizo (meta.go).
		if !api.EsFalloTSC(err) {
			err = m.explicarRestauracion(err, req.From, snap)
		}
		return abortar(err)
	}
	// Un dorado de antes de globo_ritmo.go trae las estadísticas del globo
	// cada 1 s; la copia, al de reposo.
	// Si el dorado se congeló ya en el de reposo (globo_ritmo.go), ni se manda.
	ritmoGloboReposoSi(ctx, c, doradoConGloboReposo(m.snapDir(req.From)))
	m.marcarGloboReposo(id)
	// Su caudal de red, si no es el que quedó en el snapshot (red_caudal.go).
	m.caudalTrasCargar(ctx, c, id)
	// Nada de SetEntropy aquí: tras cargar un snapshot no se pueden añadir
	// dispositivos. El virtio-rng ya viene dentro, porque la plantilla lo tenía
	// al congelarse; y CONFIG_VMGENID hace que el invitado resiembre su pool al
	// detectar que ha sido restaurado.
	// Con kling-vz y on_ttl=remove, el overlay de esta copia va sin
	// sincronizar (desechable.go): se marca aquí, con la VM aún sin crear.
	patch := c.PatchDrive
	if overlayDesechable(mc) {
		patch = c.PatchDriveDisposable
	}
	if err := patch(ctx, "overlay", overlay); err != nil {
		return abortar(fmt.Errorf("repointing overlay: %w", err))
	}
	// Cada volumen se reapunta igual que el overlay: el dispositivo ya existe
	// dentro del snapshot, y aquí solo se le dice a qué fichero del host mira.
	// Es lo que permite que el mismo snapshot dorado sirva a volúmenes distintos.
	//
	// El identificador tiene que ser el que quedó GRABADO al congelar, que en
	// los snapshots de una sola unidad era "volume" a secas. Equivocarlo deja a
	// la microVM mirando el fichero de otra máquina, o ninguno.
	// El nombre del disco se LEE del snapshot, no se deduce.
	//
	// Antes se deducía del meta.json (¿lista de volúmenes o campos sueltos?), y
	// eso rompía la cadena: el meta cambia en cada commit, el nombre del disco
	// dentro del VMM no. Restaurar de un snapshot legacy y volver a congelar esa
	// instancia producía un meta con lista sobre un VMM cuyo disco seguía
	// llamándose "volume" — y la siguiente restauración fallaba con drive not
	// found, de forma determinista y sin arreglo salvo reimportar.
	usados := make([]string, len(vols))
	for i, v := range vols {
		id, err := m.patchVolumeDrive(ctx, c, grabados[i], i, len(vols), v.path, syncDeVolumen(backendVMM, v))
		if err != nil {
			return abortar(fmt.Errorf("repointing volume %s: %w", v.name, err))
		}
		usados[i] = id
	}
	// El nombre que de verdad funcionó se anota en la máquina, para que el
	// próximo commit lo escriba en su meta y la cadena se auto-repare: la
	// generación siguiente ya no necesita heurística ni reintento.
	m.mu.Lock()
	mc.Volumes = withDriveIDs(mc.Volumes, usados)
	m.mu.Unlock()
	fases.marca(fcLoad)
	// Las barreras del host se comprobaron en paralelo con el montaje: aquí se
	// espera su resultado, y no hay camino a Resume sin pasar por esta línea.
	// El invitado no emite hasta que se reanuda.
	if err := esperarHost(); err != nil {
		return abortar(fmt.Errorf("host INPUT rules: %w", err))
	}
	if err := c.Resume(ctx); err != nil {
		return abortar(err)
	}
	// Cargada y reanudada: la compuerta, para la siguiente (P3). El resync
	// (hasta 2 s, 4 s con su reintento) espera al invitado, no al host.
	release()
	// macOS: sin reenvíos el host no llega al invitado, y acquireVolumes de
	// aquí abajo ya necesita hablarle.
	if err := m.abrirReenvios(ctx, c, id); err != nil {
		return abortar(err)
	}
	// Reloj y CSPRNG propios ANTES de entregar la máquina: cada instancia de
	// este dorado despertó con la memoria de todas las demás. Síncrono y
	// acotado; un agente que no lo sabe hacer no bloquea (ver resync.go).
	fases.marca(fcResume)
	// Si el agente debía contestar y no lo hace, la copia no se entrega
	// (resyncCopia): se quedaría con el reloj y el CSPRNG del dorado.
	//
	// En un snapshot por imagen el resync lleva también lo de ESTA máquina y
	// el agente lanza el servicio al acabarlo. Si no pudo ser (un agente
	// anterior, un entorno que no cabe) va en otra petición, por la misma
	// conexión, que se cierra al acabar (clienteDeOperacion).
	ctxAgente := ctx
	var arranque *api.GuestStart
	if ai != nil {
		arranque = &api.GuestStart{Env: ai.env, Cmd: ai.comando, Token: id}
		var cerrar func()
		ctxAgente, cerrar = clienteDeOperacion(ctx)
		defer cerrar()
	}
	resync, err := m.resyncCopia(ctxAgente, id, snap, pid, arranque)
	if err != nil {
		// El diagnóstico (otra goroutine) necesita el VMM vivo. Si el resync
		// llevaba el arranque no se le espera: el servicio podría estar
		// corriendo ya, y otra copia lo va a lanzar.
		if arranque == nil {
			esperarDiagnostico(resync.diag)
		}
		log.Printf("%s: discarding the copy %s of snapshot %s (%v)", mc.Name, shortID(id), req.From, err)
		return m.descartarCopia(id, soltarCiclo, abortar, fmt.Errorf("snapshot %s: %w", req.From, err))
	}
	fases.marca(fcResync)
	// Sin resync no se lanza el servicio: sus procesos nacerían con el CSPRNG
	// de la plantilla.
	if ai != nil {
		if !resync.ok {
			return m.descartarCopia(id, soltarCiclo, abortar,
				fmt.Errorf("image snapshot %s: the guest agent did not resync after the restore", req.From))
		}
		if !resync.arrancada {
			if err := m.entregarMaquina(ctxAgente, id, arranque); err != nil {
				return abortar(fmt.Errorf("image snapshot %s: %w", req.From, err))
			}
		}
		fases.marca(fcStart)
	}
	// Y ahora que los discos apuntan a los ficheros de ESTA instancia, el
	// invitado los monta. Se congelaron desmontados a propósito, para que su
	// memoria no llevara dentro la caché de un ext4 que después cambia.
	//
	// Un fallo aquí es un fallo de la máquina: sin volumen, la herramienta
	// escribe en un directorio del overlay que muere con ella, y eso no da ni un
	// aviso hasta que alguien busca lo que guardó.
	if len(vols) > 0 {
		if err := m.acquireVolumes(mc); err != nil {
			return abortar(err)
		}
	}
	// Las credenciales de la plantilla, a ESTA instancia: marcadores nuevos en
	// su MMDS y la clave en su proxy. Antes de devolverla: el puente lee MMDS al
	// lanzar cada sesión, así que la primera ya nace con el marcador. Un fallo
	// aborta la restauración por lo dicho arriba.
	var dominiosCred, anyDBCred []string
	if len(credsPlantilla) > 0 {
		creds, _, err := m.entregarCredenciales(ctx, id, netcfg, c, credsPlantilla, m.marcadoresDorado(req.From))
		if err != nil {
			return abortar(fmt.Errorf("handing %s the credentials of template %s: %w", mc.Name, req.From, err))
		}
		dominiosCred, anyDBCred = dominiosDe(creds), anyDatabaseDe(creds)
	}
	elapsed := time.Since(start).Milliseconds()

	// Si el kernel no lo dejó nacer en su cgroup, se mete ahora, con el techo
	// de arranque: lo baja entregarRestaurada, abajo.
	if !enCg {
		if warn := m.limitCPU(mc.ID, pid, impulso.tope, memoriaCgroup(mc)); warn != "" {
			log.Printf("warning: %s: %s", mc.Name, warn)
		}
	}

	m.mu.Lock()
	now := time.Now()
	mc.PID = pid
	mc.State = api.StateRunning
	mc.StartedAt, mc.VMMStartedAt = &now, &now
	mc.VMM = m.origenActual().vmm
	mc.ThawMS = elapsed
	mc.CredentialDomains, mc.CredentialAnyDatabase = dominiosCred, anyDBCred
	// En Firecracker la RAM de la copia es el mem.file del dorado, MAP_PRIVATE:
	// compartida con las demás copias hasta que la escriben (ver Squeeze).
	mc.MemShared = restaurarComparteMemoria
	if enDiff {
		mc.DiffBase = filepath.Join(snapDir, "mem.file")
		c := m.mirarMemoria(id, mc.DiffBase)
		c.digest = snap.MemDigest
		m.apuntarMemoriaCargada(id, pid, c)
	}
	m.socket[id] = sock
	m.persist()
	m.mu.Unlock()
	tel.exito(OpRun, DurRestore, elapsed)

	if ai != nil {
		// Como tras un arranque en frío: sin ganchos de restauración (el
		// servicio acaba de nacer), la vigía de "listo" desde cero, y el
		// impulso hasta que pase la sonda.
		m.tocarSnapshotImagen(req.From)
		m.conocerAgente(id)
		impulso.entregar()
		m.vigilarListo(id, nil)
	} else {
		// Volúmenes montados y credenciales en MMDS: ahora los ganchos de la
		// imagen (identidad por copia, etc.), en segundo plano.
		m.trasRestaurar(ctx, id, api.ResyncInstance, resync)
		// Fin del impulso de arranque: ya, si el dorado se guardó listo (lo
		// normal) o no declara sonda; si no, cuando la pase.
		impulso.entregarRestaurada(resync.listo)
	}
	// El desglose queda en la máquina y en /metrics en TODAS las creaciones,
	// no solo en las de un snapshot por imagen.
	m.precargarUnica(req.From)
	creacion := fases.cerrar()
	tel.creacion(creacion)
	m.mu.Lock()
	mc.Create = creacion
	m.persist()
	out := *mc
	m.mu.Unlock()
	// El desglose del VMM (solo macOS), después de crearla (K-03).
	m.tiemposVMMTrasCrear(c, id, creacion)
	log.Printf("%s from snapshot %s: %s", mc.Name, req.From, notaCreacion(creacion))
	// Las carpetas vivas, como en el arranque en frío: el agente de la copia
	// las espera para lanzar el servicio.
	if hasLiveShares(&out) {
		m.startShares(id)
		if err := m.waitShares(ctx, id, shareAttachWait); err != nil {
			soltarCiclo()
			_ = m.Remove(id)
			return nil, err
		}
		m.decorarShares(&out)
	}

	msg := fmt.Sprintf("instantiated from %s in %d ms%s", req.From, elapsed, resyncNota(resync.took, resync.ok))
	if ai != nil {
		msg = fmt.Sprintf("started from the image snapshot %s in %d ms", req.From, elapsed)
	}
	m.bus.Publish(api.Event{Time: now, Type: api.EvStarted, ID: id, Name: mc.Name, Message: msg})
	return &out, nil
}

// descartarCopia aborta una copia que no se resincronizó (F8) y la borra: un
// fallo del invitado, no de la petición, así que quedarse failed con su nombre
// solo hacía que el reintento con el mismo -name diera ErrNameTaken. Como el
// camino de las carpetas compartidas: suelta el cerrojo de ciclo y Remove.
func (m *Manager) descartarCopia(id string, soltarCiclo func(), abortar func(error) (*api.Machine, error), err error) (*api.Machine, error) {
	_, err = abortar(err)
	soltarCiclo()
	if rerr := m.Remove(id); rerr != nil {
		log.Printf("%s: removing the copy that did not resync: %v", shortID(id), rerr)
	}
	return nil, err
}

// writeMeta guarda el meta.json de un snapshot de forma atómica.
//
// Al lado y renombrar, nunca encima. os.WriteFile TRUNCA primero: un corte a
// media escritura —o simplemente un lector concurrente, y Snapshots() se sirve
// en cada petición del gateway— deja un meta vacío o partido. El servicio
// "desaparece" del catálogo, y encima de forma PERMANENTE: RemoveSnapshot se
// niega a borrar lo que no puede leer, así que el directorio queda varado.
//
// El renombrado dentro de un mismo sistema de ficheros es atómico: o está el
// meta viejo o el nuevo. El proyecto ya usa este patrón en writePending y
// saveRecipe; aquí faltaba.
func writeMeta(dir string, b []byte) error {
	// Durable, no solo atomico. Un meta perdido en un corte no da error: el
	// servicio DESAPARECE del catalogo en silencio (Snapshots() salta lo que no
	// puede leer), y RemoveSnapshot se niega despues a borrar lo ilegible, asi
	// que el directorio queda varado con su mem.file de cientos de MB.
	return durable.Escribir(filepath.Join(dir, "meta.json"), b, 0o644)
}

// patchVolumeDrive reapunta un disco de volumen y devuelve el nombre que de
// verdad funcionó.
//
// Prefiere el grabado en el snapshot. Si no lo hay —snapshots anteriores al
// campo— cae en la heurística de siempre, y si esa falla con un solo volumen,
// reintenta con el nombre antiguo: eso cura los snapshots que la heurística ya
// dejó rotos, sin exigir reimportar el servicio.
//
// sync, si no está vacío, es el kling_sync que se manda con la ruta
// (syncDeVolumen): el volumen de una réplica no hereda el modo del dorado.
func (m *Manager) patchVolumeDrive(ctx context.Context, c *fc.Client,
	grabado api.VolumeAttachment, i, total int, path, sync string) (string, error) {

	id := grabado.DriveID
	if id == "" {
		id = volumeDriveID(i)
	}
	patch := func(id string) error { return c.PatchDriveSync(ctx, id, path, sync) }
	err := patch(id)
	if err == nil {
		return id, nil
	}
	// Con un solo volumen no hay ambigüedad posible: o el disco se llama
	// "volume0" o se llama "volume", nunca los dos. Así que reintentar no puede
	// reapuntar el disco de otro por error.
	if total == 1 && id != legacyVolumeDriveID {
		if err2 := patch(legacyVolumeDriveID); err2 == nil {
			log.Printf("this snapshot's disk is called %q, not %q (legacy chain); "+
				"noted for next time", legacyVolumeDriveID, id)
			return legacyVolumeDriveID, nil
		}
	}
	return "", err
}

// withDriveIDs devuelve los adjuntos con el nombre de disco que REALMENTE
// funcionó, para que el próximo commit lo escriba en su meta y la cadena se
// auto-repare.
//
// Devuelve un slice NUEVO y no toca vols. Antes escribía en su sitio, y vols
// es el de una máquina ya publicada: cualquier copia por valor tomada antes
// (List, Get, la foto de persist) compartía ese mismo array, y json.Marshal lo
// leía fuera del lock mientras esto lo escribía (M-03). Quien llama asigna el
// resultado bajo m.mu.
func withDriveIDs(vols []api.VolumeAttachment, ids []string) []api.VolumeAttachment {
	out := append([]api.VolumeAttachment(nil), vols...)
	for i := range out {
		if i < len(ids) && ids[i] != "" {
			out[i].DriveID = ids[i]
		}
	}
	return out
}

// reservaSnapshot es la clave con la que un commit en curso reserva su
// directorio en m.reserved, el mismo registro que protege los de las máquinas.
func reservaSnapshot(name string) string { return "snap:" + name }

// restosDeCommit dice si dir es un snapshot a medias: existe pero no tiene
// meta.json, que es lo último que escribe un commit.
func restosDeCommit(dir string) bool {
	if _, err := os.Stat(dir); err != nil {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, "meta.json"))
	return errors.Is(err, os.ErrNotExist)
}

// sweepSnapshotLeftovers aparta a la papelera los snapshots a medias que lleven
// más de dirGrace sin tocarse y que nadie esté escribiendo. Solo mueve (rápido);
// vaciarPapelera borra. Se llama con m.mu tomado.
func (m *Manager) sweepSnapshotLeftovers() {
	m.sweepSnapshotLeftoversDe(m.candidatosRestos())
}

// candidatosRestos son los directorios de snapshots/ que, al mirarlos, eran
// un commit a medias (restosDeCommit). Sin m.mu: es la parte con E/S, dos
// stat por snapshot; sweepSnapshotLeftoversDe lo vuelve a mirar, con el
// cerrojo, solo en estos.
func (m *Manager) candidatosRestos() []os.DirEntry {
	base := filepath.Join(m.root, "snapshots")
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var out []os.DirEntry
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && restosDeCommit(filepath.Join(base, e.Name())) {
			out = append(out, e)
		}
	}
	return out
}

// sweepSnapshotLeftoversDe es sweepSnapshotLeftovers sobre los candidatos
// de candidatosRestos. Se llama con m.mu tomado.
func (m *Manager) sweepSnapshotLeftoversDe(entries []os.DirEntry) {
	base := filepath.Join(m.root, "snapshots")
	for _, e := range entries {
		if m.reserved[reservaSnapshot(e.Name())] > 0 || !restosDeCommit(filepath.Join(base, e.Name())) {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) < dirGrace {
			continue
		}
		papelera := filepath.Join(m.root, "machines", papeleraDir)
		if err := os.MkdirAll(papelera, 0o700); err != nil {
			return
		}
		destino := filepath.Join(papelera, fmt.Sprintf("snap-%s-%d", e.Name(), time.Now().UnixNano()))
		if err := os.Rename(filepath.Join(base, e.Name()), destino); err != nil {
			log.Printf("reconcile: couldn't move the leftovers of snapshot %q: %v", e.Name(), err)
			continue
		}
		// Ya con m.mu tomado: se olvida en su sitio (ver invalidateSnapCache).
		delete(m.snapCache, e.Name())
		delete(m.memAllocCache, e.Name())
		log.Printf("reconcile: snapshot %q was an interrupted commit; its leftovers go to the trash", e.Name())
	}
}

// clonarYMontarRed hace la copia del overlay dorado (clon: disco) y el montaje
// de la red; no dependen entre sí. Si falla una se deshace la otra y se borra
// dir; el overlay del almacén que haya salido bien lo recoge quien llama con el
// modo devuelto. Las fases fcDisk y fcNet llevan el tiempo propio de cada rama.
//
// Devuelve además la espera de la comprobación de las barreras del host
// (montarRedAparte): quien llama la ejecuta justo antes de reanudar el
// invitado, y un fallo ya habrá desmontado la red.
func (m *Manager) clonarYMontarRed(ctx context.Context, fases *cronoCreacion, dir string, n *knet.Net, id string,
	egress knet.Egress, domains []string, clon func(context.Context) (string, error)) (string, func() error, error) {
	fases.marca(fcDisk)
	var (
		modo    string
		errClon error
		dClon   time.Duration
		hecho   = make(chan struct{})
	)
	go func() {
		defer close(hecho)
		t0 := time.Now()
		modo, errClon = clon(ctx)
		dClon = time.Since(t0)
	}()
	t1 := time.Now()
	esperarHost, errRed := m.montarRedAparte(n, id, egress, domains)
	dRed := time.Since(t1)
	<-hecho
	fases.d[fcDisk] += dClon
	fases.d[fcNet] += dRed
	fases.ultima = time.Now()
	modo, err := m.cerrarClonYRed(dir, n, id, modo, errClon, errRed)
	return modo, esperarHost, err
}

// cerrarClonYRed decide el resultado de las dos ramas y deshace lo que toque.
func (m *Manager) cerrarClonYRed(dir string, n *knet.Net, id, modo string, errClon, errRed error) (string, error) {
	if errClon == nil && errRed == nil {
		return modo, nil
	}
	if errRed == nil {
		m.desmontarRed(n, id)
	}
	os.RemoveAll(dir)
	if errClon != nil {
		return modo, fmt.Errorf("copying golden overlay: %w", errClon)
	}
	return modo, fmt.Errorf("setting up network: %w", errRed)
}
