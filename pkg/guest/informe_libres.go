package guest

// El tamaño de los bloques libres de los que el invitado avisa al host (free
// page reporting).

import (
	"errors"
	"io/fs"
	"log"
	"strconv"

	"github.com/juan52878911/kindling/pkg/api"
)

// ordenInformePath es una variable para las pruebas.
var ordenInformePath = "/sys/module/page_reporting/parameters/page_reporting_order"

// maxOrdenInforme es el mayor orden del kernel (MAX_ORDER).
const maxOrdenInforme = 10

// ajustarInformeLibres pone el orden que pidió el host al arrancar
// (api.FreePageOrderBootParam). No basta la línea de comandos del kernel: 6.1
// pisa ese valor al registrar el driver del globo.
func ajustarInformeLibres(valor string) {
	if valor == "" {
		return
	}
	if n, err := strconv.Atoi(valor); err != nil || n < 0 || n > maxOrdenInforme {
		log.Printf("warning: ignoring %s=%q: want 0 to %d", api.FreePageOrderBootParam, valor, maxOrdenInforme)
		return
	}
	// Un kernel sin el informe no tiene el parámetro, y no pasa nada.
	if err := escribirParametro(ordenInformePath, valor); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("warning: free page reporting keeps the kernel's block size: %v", err)
	}
}
