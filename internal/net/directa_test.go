package net

import (
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// Los tests de este paquete sustituyen los comandos (ejecutar, ipBatch…) y
// miran cuáles se lanzan: por defecto la vía directa está apagada. Los que la
// prueban en un kernel de verdad la encienden (directa_linux_test.go).
var redDirectaReal operacionesRed

func init() { redDirectaReal, redDirecta = redDirecta, sinOperaciones }

// Con la generación de la última comprobación buena no se mira ninguna regla;
// en cuanto cambia, sí. Una comprobación que encuentra algo fuera de su sitio,
// o durante la que algo cambia, no da por buena la generación nueva.
func TestHostSinCambiosNoMiraLasReglas(t *testing.T) {
	f := &iptablesFalso{}
	usarIptablesFalso(t, f)
	if err := SetupHost(AccesoAgente{UIDs: []int{1000}}); err != nil {
		t.Fatal(err)
	}
	oldNft, oldDir, oldBuena := iptablesEsNft, redDirecta, generacionBuena.Load()
	t.Cleanup(func() { iptablesEsNft, redDirecta = oldNft, oldDir; generacionBuena.Store(oldBuena) })
	generacionBuena.Store(0)
	var gen atomic.Uint32
	gen.Store(7)
	redDirecta.generacionNft = func() (uint32, error) { return gen.Load(), nil }
	miradas := 0
	alMirar := func() {}
	guardarTablas = func() (string, error) { miradas++; g := f.guardado(); alMirar(); return g, nil }
	mirar := func(quiere int, caso string) {
		t.Helper()
		miradas = 0
		if err := asegurarHostInput(); err != nil {
			t.Fatal(err)
		}
		if miradas != quiere {
			t.Fatalf("%s: %d lecturas de las reglas, quería %d", caso, miradas, quiere)
		}
	}
	iptablesEsNft = func() bool { return false }
	mirar(1, "iptables antiguo")
	mirar(1, "iptables antiguo, otra vez")
	iptablesEsNft = func() bool { return true }
	mirar(1, "la primera")
	mirar(0, "sin cambios")
	gen.Add(1)
	mirar(1, "alguien cambió una regla")
	mirar(0, "sin cambios desde entonces")

	// Un reload a mitad de la comprobación: se leyó antes, la siguiente mira.
	gen.Add(1)
	quiere := slices.Clone(f.input)
	alMirar = func() { f.mu.Lock(); f.input = nil; f.mu.Unlock(); gen.Add(1); alMirar = func() {} }
	mirar(1, "cambia mientras se mira")
	mirar(1, "la que sigue al cambio")
	if !slices.Equal(f.input, quiere) {
		t.Fatalf("INPUT = %v, quería %v repuesta", f.input, quiere)
	}
	mirar(1, "tras reponer, una comprobación entera")
	mirar(0, "y ya está")
}

// La instantánea reconoce las reglas como las imprime iptables-save: los
// estados en su orden y el motivo por defecto de REJECT a la vista.
func TestInstantaneaReconoceLoQueImprimeIptables(t *testing.T) {
	old := guardarTablas
	t.Cleanup(func() { guardarTablas = old })
	guardarTablas = func() (string, error) {
		return strings.Join([]string{"*filter",
			"-A INPUT -s 172.30.0.0/16 -i vh-+ -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT",
			"-A KL-ACCESO -p tcp -m tcp --dport 8080 -m conntrack --ctstate NEW -j REJECT --reject-with icmp-port-unreachable",
			"-A KL-ACCESO -p tcp -m tcp --dport 22 -j REJECT --reject-with tcp-reset", "COMMIT"}, "\n"), nil
	}
	snap := leerInstantanea()
	for _, r := range []string{
		"iptables -A INPUT -i vh-+ -s 172.30.0.0/16 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT",
		"iptables -A KL-ACCESO -p tcp --dport 8080 -m conntrack --ctstate NEW -j REJECT",
	} {
		if !snap.tiene(strings.Fields(r)) {
			t.Errorf("no reconoce %s", r)
		}
	}
	for _, r := range []string{
		"iptables -A INPUT -i vh-+ -s 172.30.0.0/16 -m conntrack --ctstate ESTABLISHED -j ACCEPT",
		"iptables -A KL-ACCESO -p tcp --dport 22 -j REJECT",
	} {
		if snap.tiene(strings.Fields(r)) {
			t.Errorf("da por puesta %s", r)
		}
	}
}
