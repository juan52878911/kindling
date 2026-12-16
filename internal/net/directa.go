package net

import (
	"errors"
	"log"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
)

// operacionesRed son los pasos del montaje y el desmontaje de una red hechos
// desde el daemon, sin procesos (directa_linux.go).
type operacionesRed struct {
	montarEnlace    func(n *Net, owner int) error
	sysctls         func(ns string, claves []string) error
	borrarNetns     func(ns string) error
	borrarEnlace    func(ifname string) error
	borrarConntrack func(cae func(ip [4]byte) bool) error
	generacionNft   func() (uint32, error)
}

// sinOperaciones hace que cada paso vaya por su comando: es el valor en un
// sistema sin directa_linux.go y en los tests que cuentan procesos.
var sinOperaciones = operacionesRed{
	montarEnlace:    func(*Net, int) error { return errors.ErrUnsupported },
	sysctls:         func(string, []string) error { return errors.ErrUnsupported },
	borrarNetns:     func(string) error { return errors.ErrUnsupported },
	borrarEnlace:    func(string) error { return errors.ErrUnsupported },
	borrarConntrack: func(func([4]byte) bool) error { return errors.ErrUnsupported },
	generacionNft:   func() (uint32, error) { return 0, errors.ErrUnsupported },
}

// redDirecta son las de este sistema (operacionesDelSistema). Variable para los
// tests.
var redDirecta = operacionesDelSistema

var avisosDirecta sync.Map // paso -> *sync.Once

// directaHecha dice si un paso directo salió bien. Si no, lo deja en el log la
// primera vez (salvo que no exista en este sistema) y quien llama lanza el
// comando de siempre.
func directaHecha(paso string, err error) bool {
	if err != nil && !errors.Is(err, errors.ErrUnsupported) {
		o, _ := avisosDirecta.LoadOrStore(paso, new(sync.Once))
		o.(*sync.Once).Do(func() {
			log.Printf("net: WARNING: %s without helper processes failed (%v); using the commands", paso, err)
		})
	}
	return err == nil
}

// generacionBuena es la generación de nftables con la que la última
// comprobación encontró todas las reglas del host en su sitio (0: ninguna).
var generacionBuena atomic.Uint32

// iptablesEsNft dice si iptables guarda sus reglas en nftables. Con el iptables
// antiguo sus cambios no mueven la generación, así que no vale de testigo.
var iptablesEsNft = sync.OnceValue(func() bool {
	out, err := exec.Command("iptables", "--version").Output()
	return err == nil && strings.Contains(string(out), "nf_tables")
})

// generacionReglas es el número que el kernel sube con cada cambio de cualquier
// regla del host, o false si no se puede saber.
func generacionReglas() (uint32, bool) {
	if !iptablesEsNft() {
		return 0, false
	}
	gen, err := redDirecta.generacionNft()
	return gen, err == nil && gen != 0
}
