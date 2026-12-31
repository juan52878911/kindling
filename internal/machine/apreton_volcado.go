package machine

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/juan52878911/kindling/internal/fc"
	"github.com/juan52878911/kindling/pkg/api"
)

// Apretar el globo antes de volcar.
//
// Un volcado (freeze, save) escribe la RAM del invitado tal cual está, y lo
// que está LIBRE para el invitado no está a ceros: son páginas que usó y soltó,
// y sobre todo su caché de página, que en un servicio con modelos es casi
// tanto como el propio proceso (Hindsight, medido: 1,1 GiB de proceso y 0,9
// GiB de caché de los ficheros del modelo, que el proceso ya tiene en memoria
// anónima). perforarHuecos solo quita lo que está a ceros, así que todo eso
// iba al mem.file: 1,9 GiB de dorado para 1,1 GiB en uso, y cada copia o cada
// thaw lo faultea desde ahí.
//
// Inflar el globo justo antes hace que el invitado entregue esas páginas, y
// Firecracker las suelta con madvise(DONTNEED): desde entonces se leen a
// ceros, y el volcado las perfora. Después se desinfla a la línea base, para
// que el estado volcado —el que heredan las copias— tenga el presupuesto
// entero y el globo como al arrancar. La caché que el invitado soltó vuelve a
// entrar desde el disco de la imagen si hace falta, y ese fichero sí lo
// comparten todas las copias en la caché del HOST.
//
// A diferencia de squeeze, aquí da igual que la máquina comparta memoria con
// un dorado (MemShared): el VMM muere con el volcado y lo que se perdería de
// compartido no llega a existir. Solo en Firecracker: en macOS el framework
// vuelve a poblar las páginas al desinflar (ver squeezeLocked) y el volcado
// no se perfora. KLING_SQUEEZE_BEFORE_DUMP=0 lo apaga.
//
// Antes de congelar (no de guardar un dorado) se le pide además al agente que
// suelte su caché de página: ver soltarCacheInvitado.

// plazoSoltarCache acota lo que se espera al agente (sync y drop_caches). Si
// no contesta a tiempo, el volcado sigue: lo que suelte después se pierde
// para este volcado y nada más. Variable para los tests.
var plazoSoltarCache = 2 * time.Second

// soltarCacheInvitado pide al agente de mc (POST /drop-caches) que suelte su
// caché de página limpia. Va justo antes del apretón de un freeze.
//
// El apretón solo no la alcanzaba: el objetivo deja un colchón de
// balloonSqueezeMarginMiB, que en un invitado pequeño es más que lo que tiene
// libre de verdad, así que el globo se llenaba de páginas libres y la caché
// iba entera al volcado (256 MiB con node: 94 MiB de volcado, 62 de caché).
// Soltada antes, el globo se lleva esas páginas y el volcado las perfora:
// 41 MiB.
//
// drop_caches solo suelta lo que no está mapeado: el código de los procesos
// vivos sigue en memoria. Lo que un proceso NUEVO lea tras el thaw vuelve a
// entrar desde el disco de la imagen; el agente lo pide por adelantado
// (pkg/guest/lectura_previa.go). Medido: el primer exec de node tras el thaw,
// 109-118 → 152-160 ms; el de python, igual; el segundo, igual que antes; la
// primera petición a un servidor que ya corría, 16 → 19 ms.
//
// No al guardar un dorado: ahí la caché la comparten todas las copias a
// través del mem.file, y soltarla hace que cada copia la vuelva a leer en su
// memoria propia (medido: dorado 60 → 45 MiB, cada copia 34 → 42 MiB de PSS).
//
// Devuelve los MiB que bajó Cached según el agente; 0 si no hay agente, no
// conoce la ruta o no contesta. Nunca falla: es una ayuda al volcado, no un
// paso de él.
func soltarCacheInvitado(ctx context.Context, mc *api.Machine) int {
	if !mc.Reachable() {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, plazoSoltarCache)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+mc.Addr(api.GuestPort)+api.GuestDropCachesPath, nil)
	if err != nil {
		return 0
	}
	resp, err := listoClient.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0
	}
	var r api.GuestDropCaches
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&r); err != nil {
		return 0
	}
	return max(r.CachedBeforeMiB-r.CachedAfterMiB, 0)
}

// apretonVolcadoApagado: en esta plataforma no se aprieta antes de volcar, o
// KLING_SQUEEZE_BEFORE_DUMP=0 lo apaga. Vale también para soltar la caché.
func apretonVolcadoApagado() bool {
	return globoSinEstadisticas || os.Getenv("KLING_SQUEEZE_BEFORE_DUMP") == "0"
}

// plazoApretonVolcado acota lo que se espera al driver del invitado: un
// freeze tarda ~2 s y no debe doblarse por un invitado que no coopera.
const plazoApretonVolcado = 2 * time.Second

// apretarAntesDeVolcar devuelve los MiB que el invitado llegó a entregar, 0 si
// no había globo, no había nada que reclamar o está apagado. Nunca falla: un
// volcado sin apretón es el de siempre.
func apretarAntesDeVolcar(ctx context.Context, c *fc.Client, mc *api.Machine) int {
	if apretonVolcadoApagado() {
		return 0
	}
	// Con un informe recién pedido, y de vuelta al ritmo de reposo antes de
	// volcar: el intervalo viaja en el snapshot (globo_ritmo.go).
	stats, volverAlReposo, err := estadisticasFrescas(ctx, c)
	if err != nil {
		return 0 // sin globo (imagen anterior a él): el volcado de siempre
	}
	defer volverAlReposo()
	reclaim := int(stats.FreeMemory >> 20)
	if avail := int(stats.AvailableMemory >> 20); avail > reclaim {
		reclaim = avail
	}
	// ActualMiB puede venir OBSOLETO: el driver reporta cada segundo, y una
	// copia recién restaurada trae en el dorado el valor que el invitado vio
	// la última vez (medido: el inflado de un apretón anterior, ya desinflado).
	// Lo disponible nunca supera el total menos el globo, así que el objetivo
	// se acota al total: con un actual obsoleto, pedir más daba un 400 del VMM.
	target := stats.ActualMiB + reclaim
	if tot := int(stats.TotalMemory >> 20); tot > 0 && target > tot {
		target = tot
	}
	target -= balloonSqueezeMarginMiB
	if target <= stats.ActualMiB {
		return 0
	}
	if err := c.PatchBalloon(ctx, target); err != nil {
		log.Printf("warning: %s: could not inflate the balloon before the dump: %v", mc.ID[:12], err)
		return 0
	}
	entregado := esperarGlobo(ctx, c, target, plazoApretonVolcado) - stats.ActualMiB
	// A la línea base y no a 0, como squeeze: con techo (mem_max) el globo
	// retiene la diferencia. Sin cancelar: el volcado sigue aunque el cliente
	// se haya ido, y un globo inflado en el dorado lo heredarían las copias.
	base := globoBase(mc)
	if err := c.PatchBalloon(context.WithoutCancel(ctx), base); err != nil {
		log.Printf("warning: %s: could not deflate the balloon before the dump: %v", mc.ID[:12], err)
	} else {
		esperarDesinflado(ctx, c, base)
	}
	return max(entregado, 0)
}

// plazoDesinflado acota la espera de esperarDesinflado. Pasado, se vuelca igual.
const plazoDesinflado = 300 * time.Millisecond

// esperarDesinflado espera a que el invitado recupere las páginas del globo.
//
// Pausarlo antes deja el desinflado a medias DENTRO del volcado: cada thaw y
// cada copia lo termina por su cuenta al reanudar, y devolver una página a la
// lista de libres escribe en su struct page. En un invitado de 256 MiB son 1,5
// MiB de memoria propia por copia, casi la mitad de lo que ensuciaba una recién
// restaurada.
func esperarDesinflado(ctx context.Context, c *fc.Client, baseMiB int) {
	ctx, cancel := context.WithTimeout(ctx, plazoDesinflado)
	defer cancel()
	t := time.NewTicker(2 * time.Millisecond)
	defer t.Stop()
	for {
		if s, err := c.BalloonStats(ctx); err != nil || s.ActualMiB <= baseMiB {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// esperarGlobo espera, como mucho plazo, a que el globo se acerque al
// objetivo, y devuelve a cuánto llegó (ActualMiB) según el invitado. Los
// últimos MiB no se esperan: el driver, al quedarse sin páginas libres, duerme
// 200 ms antes de seguir.
func esperarGlobo(ctx context.Context, c *fc.Client, targetMiB int, plazo time.Duration) int {
	deadline := time.Now().Add(plazo)
	paso := time.Millisecond
	actual := 0
	for {
		s, err := c.BalloonStats(ctx)
		if err == nil {
			actual = s.ActualMiB
			if actual >= targetMiB-16 {
				return actual
			}
		}
		if !time.Now().Before(deadline) {
			return actual
		}
		select {
		case <-ctx.Done():
			return actual
		case <-time.After(paso):
			paso = min(2*paso, 5*time.Millisecond)
		}
	}
}
