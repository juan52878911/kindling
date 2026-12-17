package machine

import (
	"context"
	"log"
	"os"
	"strconv"

	"github.com/juan52878911/kindling/internal/fc"
	"github.com/juan52878911/kindling/pkg/api"
)

// Informe de páginas libres del globo (free page reporting).
//
// Con el globo solo, lo que el invitado libera se queda en el host hasta que
// alguien aprieta (squeeze, el apretón al estar lista, el de antes de volcar).
// Con el informe, el driver virtio-balloon del invitado avisa de los bloques
// libres (ver ordenInforme, cada ~2 s) y Firecracker los
// suelta con madvise(DONTNEED), como al inflar: el RSS sigue a lo que el
// invitado usa sin que nadie tenga que pedirlo. No quita caché de página (eso
// sigue siendo cosa del apretón), solo lo que el invitado ya dio por libre.
//
// Hace falta en los dos lados: Firecracker 1.14 o posterior (el campo
// free_page_reporting de PUT /balloon; uno anterior lo rechaza con un 400, y
// se vuelve a pedir sin él) y un kernel de invitado con CONFIG_PAGE_REPORTING
// (VIRTIO_BALLOON lo selecciona desde Linux 5.7: el de kindling lo trae; uno
// sin él no negocia la función y todo sigue como antes). Va en la
// configuración del globo y viaja en el snapshot, así que lo heredan las
// copias de un dorado: en ellas, soltar una página la devuelve a la del
// mem.file compartido. Solo en Firecracker. KLING_FREE_PAGE_REPORTING=0 lo
// apaga.

// El tamaño de esos bloques. El del kernel es el de pageblock, 4 MiB con su
// configuración en x86, y con él casi nada de lo que suelta un invitado llega
// al host: una sola página en uso en medio de un bloque —un inodo— lo retiene
// entero. Medido con 256 MiB tras soltar la caché (reclamo_ociosas.go), la RAM
// propia que queda con bloques de 64, 16, 8 y 4 KiB: postgres 49, 42, 39 y 36
// MiB; node 12, 8, 7 y 7. Pidiendo y soltando memoria sin parar, el tiempo y la
// CPU son los mismos con los del kernel que con 4 KiB.
//
// El coste está en el host: cada hueco es un mapa más, y Linux da a un proceso
// vm.max_map_count (65530). Por eso el bloque crece con la RAM del invitado:
// con los huecos alternos, el peor caso, salen 32768 mapas.
const (
	ordenInformeMin = 1  // 8 KiB con páginas de 4 KiB
	ordenInformeMax = 10 // 4 MiB
	maxHuecosRAM    = 16384
)

// ordenInforme es el orden (2^n páginas) para un invitado de memMiB.
func ordenInforme(memMiB int) int {
	orden := ordenInformeMin
	for orden < ordenInformeMax && memMiB<<8>>(orden+1) > maxHuecosRAM {
		orden++
	}
	return orden
}

// informeBootArg se lo pide al agente del invitado. Nada en macOS: kling-hv
// cobra cada aviso como un bloque de 2 MiB contra su cuota (INFORME_CUOTA), y
// muchos pequeños dejarían sin devolver los grandes.
func informeBootArg(memMiB int) string {
	if !informePaginasLibres() {
		return ""
	}
	return " " + api.FreePageOrderBootParam + "=" + strconv.Itoa(ordenInforme(memMiB))
}

// informePaginasLibres dice si se pide el informe de páginas libres.
func informePaginasLibres() bool {
	return !globoSinEstadisticas && os.Getenv("KLING_FREE_PAGE_REPORTING") != "0"
}

// configurarGlobo da a la microVM id, antes de arrancarla, su globo con amount
// MiB retenidos, deflate_on_oom, estadísticas y, si se puede, el informe de
// páginas libres. Si el VMM rechaza el informe, se repite sin él.
func (m *Manager) configurarGlobo(ctx context.Context, c *fc.Client, id string, amount int) error {
	if !informePaginasLibres() {
		return c.SetBalloon(ctx, amount, true, balloonStatsPollSec, false)
	}
	err := c.SetBalloon(ctx, amount, true, balloonStatsPollSec, true)
	if err == nil {
		return nil
	}
	if err2 := c.SetBalloon(ctx, amount, true, balloonStatsPollSec, false); err2 != nil {
		return err2
	}
	log.Printf("%s: the VMM does not take free_page_reporting (%v): balloon without it", shortID(id), err)
	return nil
}
