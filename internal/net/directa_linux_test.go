package net

import (
	"encoding/binary"
	"errors"
	"fmt"
	stdnet "net"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"testing"
)

// conRedDeVerdad enciende la vía directa y salta el test sin root o sin ip. Pide
// un netns propio: las direcciones del rango son las de las máquinas del host.
func conRedDeVerdad(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("pide root")
	}
	if _, err := exec.LookPath("ip"); err != nil {
		t.Skip("sin ip")
	}
	dirs, err := DireccionesHost()
	if err != nil {
		t.Fatal(err)
	}
	if len(OcupadosEnHost(dirs, "")) > 0 {
		t.Skip("hay redes de máquinas en este netns: lánzalo con unshare -n")
	}
	viejo, oldPrep := redDirecta, netnsPreparado.Load()
	redDirecta = redDirectaReal
	t.Cleanup(func() {
		vaciarConntrackHost() // el trabajador aún usa redDirecta y los comandos
		redDirecta = viejo
		netnsPreparado.Store(oldPrep)
	})
}

var volatil = regexp.MustCompile(`^\d+: |link-netnsid \d+|@if\d+|valid_lft.*|qlen \d+|state \S+|,LOWER_UP|,NO-CARRIER|NO-CARRIER,|,M-DOWN`)

// fotoDeRed es lo que se ve de una red desde los dos lados, sin lo que cambia
// de una a otra (índices, MAC aleatorias del veth).
func fotoDeRed(t *testing.T, n *Net) string {
	t.Helper()
	macTap := strings.ToLower(TapMAC)
	var b strings.Builder
	for _, o := range [][]string{
		{"ip", "-4", "addr", "show", "dev", n.HostIf},
		{"ip", "-n", n.NS, "addr"},
		{"ip", "-n", n.NS, "route", "show", "table", "all"},
		{"ip", "-n", n.NS, "-d", "tuntap"},
	} {
		// Sin stderr: `ip tuntap` recorre /proc y se queja de cada proceso que
		// muere entretanto.
		out, err := exec.Command(o[0], o[1:]...).Output()
		if err != nil {
			t.Fatalf("%v: %v", o, err)
		}
		for _, l := range strings.Split(string(out), "\n") {
			if strings.Contains(l, "link/ether") && !strings.Contains(l, macTap) {
				continue
			}
			if l = strings.TrimSpace(volatil.ReplaceAllString(l, "")); l != "" {
				fmt.Fprintln(&b, l)
			}
		}
	}
	_, err := enHiloDeNetns(n.NS, func() error {
		for _, kv := range append(append(sysctlsImprescindibles(), sysctlsNetns(n.NSIf)...), sysctlsIPv6(n.NSIf)...) {
			k, _, _ := strings.Cut(kv, "=")
			v, err := os.ReadFile("/proc/sys/" + strings.ReplaceAll(k, ".", "/"))
			fmt.Fprintln(&b, k, strings.TrimSpace(string(v)), err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// La red que monta el daemon por netlink es la misma que montaban los comandos:
// direcciones, rutas, MAC y dueño del tap, y cada sysctl.
func TestRedDirectaEsLaDeLosComandos(t *testing.T) {
	conRedDeVerdad(t)
	montar := func(directa bool) string {
		n := Plan(9, "abcd9999ef")
		defer n.Teardown()
		redDirecta = sinOperaciones
		if directa {
			redDirecta = redDirectaReal
			oldE, oldB := ejecutar, ipBatch
			defer func() { vaciarConntrackHost(); ejecutar, ipBatch = oldE, oldB }()
			ejecutar = func(a ...string) error { t.Errorf("la vía directa lanzó %v", a); return oldE(a...) }
			ipBatch = func(ns string, o ...string) error {
				t.Errorf("la vía directa lanzó ip -batch")
				return oldB(ns, o...)
			}
		}
		netnsPreparado.Store(directa)
		if err := n.montarEnlace(nuevaTrazaSetup(n.NS), 1000); err != nil {
			t.Fatal(err)
		}
		if err := aplicarSysctls(n.nsEn, n.NS, n.NSIf); err != nil {
			t.Fatal(err)
		}
		return fotoDeRed(t, n)
	}
	con, sin := montar(false), montar(true)
	if con != sin {
		t.Errorf("con comandos:\n%s\ndirecta:\n%s", con, sin)
	}
	if !strings.Contains(sin, GuestGW) || !strings.Contains(sin, "user 1000") || !strings.Contains(sin, strings.ToLower(TapMAC)) {
		t.Errorf("la foto no ve el tap:\n%s", sin)
	}
}

// Borrar quita el netns y el veth, también los de una creación a medias, y
// repetirlo no falla.
func TestBorradoDirecto(t *testing.T) {
	conRedDeVerdad(t)
	n := Plan(10, "abcd8888ef")
	netnsPreparado.Store(false)
	for range 2 { // el primero prepara /run/netns con ip
		if err := n.montarEnlace(nuevaTrazaSetup(n.NS), 1000); err != nil {
			t.Fatal(err)
		}
		n.Teardown()
		if n.Exists() || existeRuta(dirNetns+n.NS) || existeRuta("/sys/class/net/"+n.HostIf) {
			t.Fatal("Teardown dejó algo")
		}
	}
	if err := os.WriteFile(dirNetns+n.NS, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n.Teardown()
	if existeRuta(dirNetns + n.NS) {
		t.Fatal("queda el fichero de un netns a medias")
	}
	if err := borrarEnlaceDirecto(n.HostIf); err != nil {
		t.Fatalf("borrar lo que no está: %v", err)
	}
}

// Si la vía directa falla a medias, lo que dejó se quita y la red sale con los
// comandos.
func TestRedDirectaFallidaSigueConLosComandos(t *testing.T) {
	conRedDeVerdad(t)
	n := Plan(11, "abcd7777ef")
	t.Cleanup(n.Teardown)
	netnsPreparado.Store(false)
	if err := n.montarEnlace(nuevaTrazaSetup(n.NS), 1000); err != nil {
		t.Fatal(err)
	}
	n.Teardown()
	redDirecta.montarEnlace = func(n *Net, owner int) error {
		if err := redDirectaReal.montarEnlace(n, owner); err != nil {
			t.Fatal(err)
		}
		return syscall.EIO
	}
	if err := n.montarEnlace(nuevaTrazaSetup(n.NS), 1000); err != nil {
		t.Fatal(err)
	}
	if !n.Exists() {
		t.Fatal("no hay red")
	}
}

// Cada montaje entra en un netns nuevo y sale: ningún hilo se queda dentro.
func TestRedDirectaNoPierdeHilos(t *testing.T) {
	conRedDeVerdad(t)
	antes := hilosPerdidos.Load()
	netnsPreparado.Store(true)
	host, _ := os.Readlink("/proc/self/ns/net")
	for i := range 20 {
		n := Plan(20+i, fmt.Sprintf("%08x", 0xee00+i))
		if err := n.montarEnlace(nuevaTrazaSetup(n.NS), 1000); err != nil {
			t.Fatal(err)
		}
		n.Teardown()
	}
	if d := hilosPerdidos.Load() - antes; d != 0 {
		t.Errorf("%d hilos perdidos", d)
	}
	hilos, _ := os.ReadDir("/proc/self/task")
	for _, h := range hilos {
		if ns, err := os.Readlink("/proc/self/task/" + h.Name() + "/ns/net"); err == nil && ns != host {
			t.Errorf("el hilo %s sigue en %s", h.Name(), ns)
		}
	}
}

// Solo se borran los flujos de las máquinas que se van; los de las demás y los
// de fuera del rango siguen.
func TestBorrarConntrackDirecto(t *testing.T) {
	conRedDeVerdad(t)
	if out, err := exec.Command("ip", "link", "set", "lo", "up").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, ip := range []string{"172.30.0.6", "172.30.0.10", "10.99.0.1"} {
		if out, err := exec.Command("ip", "addr", "add", ip+"/32", "dev", "lo").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		t.Cleanup(func() { quiet("ip", "addr", "del", ip+"/32", "dev", "lo") })
	}
	// Una regla que mire el estado enciende el seguimiento en este netns.
	if out, err := exec.Command("iptables", "-A", "OUTPUT", "-m", "conntrack", "--ctstate", "INVALID", "-j", "DROP").CombinedOutput(); err != nil {
		t.Skipf("sin conntrack: %v: %s", err, out)
	}
	t.Cleanup(func() { quiet("iptables", "-F", "OUTPUT") })
	for _, ip := range []string{"172.30.0.6", "172.30.0.10", "10.99.0.1"} {
		c, err := stdnet.Dial("udp", ip+":9")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = c.Write([]byte("x"))
		c.Close()
	}
	hay := func() string {
		out, err := exec.Command("conntrack", "-L").Output()
		if err != nil {
			t.Skip("sin conntrack")
		}
		return string(out)
	}
	if h := hay(); !strings.Contains(h, "dst=172.30.0.6 ") || !strings.Contains(h, "dst=172.30.0.10 ") {
		t.Fatalf("no hay flujos que borrar:\n%s", h)
	}
	if err := borrarConntrackDirecto(func(ip [4]byte) bool { return ip == [4]byte{172, 30, 0, 6} || ip[0] == 10 }); err != nil {
		t.Fatal(err)
	}
	h := hay()
	if strings.Contains(h, "dst=172.30.0.6 ") {
		t.Errorf("sigue el flujo de la máquina que se fue:\n%s", h)
	}
	if !strings.Contains(h, "dst=172.30.0.10 ") || !strings.Contains(h, "dst=10.99.0.1 ") {
		t.Errorf("se borró un flujo ajeno:\n%s", h)
	}
	// Los que dejó un daemon muerto: su /30 no está en el host. Aquí las /30
	// de .6 y .10 sí están (en lo); se quita la de .10.
	if out, err := exec.Command("ip", "addr", "del", "172.30.0.10/32", "dev", "lo").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	conntrackHuerfano.hecho = false
	barrerConntrackHuerfano()
	if h := hay(); strings.Contains(h, "dst=172.30.0.10 ") || !strings.Contains(h, "dst=10.99.0.1 ") {
		t.Errorf("tras el barrido de huérfanos:\n%s", h)
	}
}

// Cualquier cambio de reglas, también el de otro programa, cambia la
// generación; leer no.
func TestGeneracionNftCambiaConCadaRegla(t *testing.T) {
	conRedDeVerdad(t)
	if !iptablesEsNft() {
		t.Skip("iptables no es nf_tables")
	}
	gen := func() uint32 {
		g, err := generacionNftDirecta()
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	ipt := func(a ...string) {
		if out, err := exec.Command("iptables", a...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	ipt("-A", "INPUT", "-s", "192.0.2.1", "-j", "DROP")
	a := gen()
	ipt("-S")
	if b := gen(); b != a {
		t.Errorf("leer las reglas cambió la generación: %d → %d", a, b)
	}
	ipt("-F", "INPUT")
	if b := gen(); b == a {
		t.Error("vaciar una cadena no cambió la generación")
	}
}

// Un barrido de huérfanos que falla no cuenta como hecho: lo repite el
// siguiente montaje, y con uno bueno basta.
func TestBarridoDeHuerfanosSeReintenta(t *testing.T) {
	antes, antesHecho := redDirecta, conntrackHuerfano.hecho
	t.Cleanup(func() { redDirecta, conntrackHuerfano.hecho = antes, antesHecho })
	conntrackHuerfano.hecho = false
	intentos := 0
	redDirecta.borrarConntrack = func(func([4]byte) bool) error {
		if intentos++; intentos == 1 {
			return syscall.ENOBUFS
		}
		return nil
	}
	for range 3 {
		barrerConntrackHuerfano()
	}
	if intentos != 2 {
		t.Fatalf("%d barridos, quería 2: el que falló y el bueno", intentos)
	}
}

// El kernel da el error de un volcado a medias en el NLMSG_DONE.
func TestErrnoNL(t *testing.T) {
	menos := func(e syscall.Errno) []byte {
		return binary.NativeEndian.AppendUint32(nil, uint32(-int32(e)))
	}
	if err := errnoNL(menos(0)); err != nil {
		t.Error(err)
	}
	if err := errnoNL(menos(syscall.ENOMEM)); !errors.Is(err, syscall.ENOMEM) {
		t.Errorf("%v, quería ENOMEM", err)
	}
	if errnoNL(nil) == nil {
		t.Error("un error sin código pasa por éxito")
	}
}
