package machine

import (
	"fmt"
	"log"
	"os"
	"strings"
	"time"
)

// trazaFreeze apunta, con KLING_FREEZE_TRACE=1, cuánto tarda cada paso de un
// freeze y lo escribe en una línea del log al acabar. Sin la variable es nil y
// no cuesta nada.
type trazaFreeze struct {
	nombre string
	ini    time.Time
	ult    time.Time
	pasos  []string
}

func trazaFreezeNueva(nombre string) *trazaFreeze {
	if os.Getenv("KLING_FREEZE_TRACE") != "1" {
		return nil
	}
	ahora := time.Now()
	return &trazaFreeze{nombre: nombre, ini: ahora, ult: ahora}
}

func (t *trazaFreeze) paso(nombre string) {
	if t == nil {
		return
	}
	ahora := time.Now()
	t.pasos = append(t.pasos, fmt.Sprintf("%s %.1f", nombre, float64(ahora.Sub(t.ult).Microseconds())/1000))
	t.ult = ahora
}

func (t *trazaFreeze) fin() {
	if t == nil {
		return
	}
	log.Printf("freeze trace %s ms: %s | total %.1f", t.nombre, strings.Join(t.pasos, " "),
		float64(time.Since(t.ini).Microseconds())/1000)
}
