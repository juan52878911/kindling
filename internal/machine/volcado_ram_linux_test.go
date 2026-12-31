package machine

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/juan52878911/kindling/internal/events"
	"github.com/juan52878911/kindling/pkg/api"
)

// procVacio apunta procRaiz a un /proc de mentira.
func procVacio(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	prev := procRaiz
	procRaiz = d
	t.Cleanup(func() { procRaiz = prev })
	return d
}

func TestMemoriaAnonima(t *testing.T) {
	proc := procVacio(t)
	for i, c := range []struct {
		status string
		bytes  int64
		ok     bool
	}{
		{"VmRSS:\t  900 kB\nRssAnon:\t  100 kB\nVmSwap:\t   4 kB\n", 104 << 10, true},
		{"RssAnon:\t  100 kB\n", 100 << 10, false}, // sin VmSwap no se sabe
		{"RssAnon:\t  x kB\nVmSwap:\t 0 kB\n", 0, false},
	} {
		escribir(t, filepath.Join(proc, strconv.Itoa(i+10), "status"), c.status)
		if n, ok := memoriaAnonima(i + 10); ok != c.ok || (ok && n != c.bytes) {
			t.Errorf("%q: %d %v", c.status, n, ok)
		}
	}
	if _, ok := memoriaAnonima(99); ok {
		t.Error("un proceso que no existe")
	}
	if _, ok := memoriaAnonima(0); ok {
		t.Error("pid 0")
	}
}

// Un diferencial que no cabe con holgura en RAM va a disco: ni agota la memoria
// del host ni la del cgroup del VMM.
func TestTopeVolcadoRAM(t *testing.T) {
	proc := procVacio(t)
	mc := &api.Machine{MemMiB: 256, PID: 7}
	escribir(t, filepath.Join(proc, "7", "maps"), "")
	if err := os.Symlink("/firecracker", filepath.Join(proc, "7", "exe")); err != nil {
		t.Fatal(err)
	}
	mapa := fmt.Sprintf("%x-%x rw-p 00000000 fe:01 77 /x/mem.file\n", 0x7f0000000000, 0x7f0000000000+256<<20)
	poner := func(anonMiB int, maps string) {
		escribir(t, filepath.Join(proc, "7", "status"), fmt.Sprintf("RssAnon:\t%d kB\nVmSwap:\t0 kB\n", anonMiB<<10))
		escribir(t, filepath.Join(proc, "7", "maps"), maps)
	}
	poner(3, mapa)
	if n, ok := topeVolcadoRAM(mc); !ok || n != 11<<20 {
		t.Errorf("3 MiB escritos: %d %v", n>>20, ok)
	}
	// La que el invitado devolvió se volcaría a ceros: tiene que caber también.
	medio := fmt.Sprintf("%x-%x rw-p 00000000 fe:01 77 /x/mem.file\n", 0x7f0000000000, 0x7f0000000000+156<<20)
	poner(3, medio)
	if n, ok := topeVolcadoRAM(mc); !ok || n != 111<<20 {
		t.Errorf("3 MiB escritos y 100 devueltos: %d %v", n>>20, ok)
	}
	poner(41, mapa)
	if _, ok := topeVolcadoRAM(mc); ok {
		t.Error("más de volcadoRAMMax en RAM")
	}
	// La RAM que el globo devolvió no está en el mapeo del fichero, y el
	// diferencial la lleva entera, como ceros.
	poner(3, "")
	if n, ok := topeVolcadoRAM(mc); !ok || n != 267<<20 {
		t.Errorf("sin contar la memoria que ya no es del fichero: %d %v", n>>20, ok)
	}
}

// Muchos freezes a la vez no se reparten el mismo hueco de RAM: los que no caben
// vuelcan a disco.
func TestRAMDeVolcadosALaVez(t *testing.T) {
	t.Setenv("KLING_MIN_FREE_MIB", "200")
	antes := availableMiB
	availableMiB = func() int { return 200 + 2*5*40 + 39 } // caben cinco de 40
	defer func() { availableMiB = antes }()
	var r ramVolcados
	c := make(chan func(), 50)
	for range 50 {
		go func() { c <- r.apartar(40 << 20) }()
	}
	var sueltan []func()
	for range 50 {
		if s := <-c; s != nil {
			sueltan = append(sueltan, s)
		}
	}
	if len(sueltan) != 5 {
		t.Fatalf("caben %d, quería 5", len(sueltan))
	}
	sueltan[0]()
	sueltan[0]() // repetido, no cuenta dos veces
	if s := r.apartar(40 << 20); s == nil {
		t.Error("al acabar uno no entra otro")
	}
	if r.apartar(40<<20) != nil {
		t.Error("entró uno de más")
	}
	availableMiB = func() int { return 0 }
	if new(ramVolcados).apartar(1) != nil {
		t.Error("sin saber cuánta RAM hay")
	}
}

func tmpfsFalso(t *testing.T) (*volcadoRAM, string) {
	t.Helper()
	d := t.TempDir()
	f, err := os.Open(d)
	if err != nil {
		t.Fatal(err)
	}
	return &volcadoRAM{dir: f}, d
}

// El tmpfs lo escribe el VMM: solo vale un fichero regular suyo, sin otro nombre.
func TestVolcadoRAMSoloAbreLoDelVMM(t *testing.T) {
	v, d := tmpfsFalso(t)
	defer v.dir.Close()
	uid := os.Getuid()
	host := filepath.Join(t.TempDir(), "secreto")
	escribir(t, host, "del host")
	bueno := filepath.Join(d, "snap.file")
	escribir(t, bueno, "x")
	if f, err := v.abrir("snap.file", uid); err != nil {
		t.Fatal(err)
	} else {
		f.Close()
	}
	if _, err := v.abrir("snap.file", uid+1); err == nil {
		t.Error("abrió el de otro dueño")
	}
	if err := os.Link(bueno, filepath.Join(d, "duro")); err != nil {
		t.Fatal(err)
	}
	if _, err := v.abrir("snap.file", uid); err == nil {
		t.Error("abrió uno con dos nombres")
	}
	if err := os.Symlink(host, filepath.Join(d, "enlace")); err != nil {
		t.Fatal(err)
	}
	if _, err := v.abrir("enlace", uid); err == nil {
		t.Error("siguió un enlace")
	}
	if err := syscall.Mkfifo(filepath.Join(d, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := v.abrir("fifo", uid); err == nil {
		t.Error("abrió un fifo")
	}
}

// Dos freezes seguidos: el primero deja su diferencial como acumulado y el
// segundo se funde encima, igual que cuando el VMM vuelca a disco.
func TestVolcadoRAMRecuperar(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()
	dir := t.TempDir()
	nuevo, acum := filepath.Join(dir, memDiff), filepath.Join(dir, "mem.file")
	dorado := filepath.Join(t.TempDir(), "mem.file")
	escribirPaginas(t, dorado, paginaDe('x'), nil, nil)
	recuperar := func(snap string, paginas ...[]byte) error {
		v, d := tmpfsFalso(t)
		defer v.cerrar(false, "")
		escribir(t, filepath.Join(d, "snap.file"), snap)
		escribirPaginas(t, filepath.Join(d, memDiff), paginas...)
		_, err := v.recuperar(context.Background(), uid, gid, dir, nuevo, acum, dorado)
		return err
	}
	if err := recuperar("uno", paginaDe('A'), nil, paginaDe('C')); err != nil {
		t.Fatal(err)
	}
	if err := recuperar("dos", nil, paginaDe('B'), paginaDe('D')); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(acum)
	if err != nil {
		t.Fatal(err)
	}
	if want := append(append(paginaDe('A'), paginaDe('B')...), paginaDe('D')...); !bytes.Equal(b, want) {
		t.Error("el acumulado no es la unión de los dos")
	}
	if s, _ := os.ReadFile(filepath.Join(dir, "snap.file")); string(s) != "dos" {
		t.Errorf("snap.file = %q", s)
	}
	if _, err := os.Stat(nuevo); !os.IsNotExist(err) {
		t.Errorf("queda el diferencial suelto: %v", err)
	}

	// Sin el fichero de la memoria no hay volcado que valga.
	v, d := tmpfsFalso(t)
	escribir(t, filepath.Join(d, "snap.file"), "tres")
	if _, err := v.recuperar(context.Background(), uid, gid, dir, nuevo, acum, dorado); err == nil {
		t.Error("sin mem no dio error")
	}
	v.cerrar(false, "")
	if es, _ := os.ReadDir(d); len(es) != 0 {
		t.Errorf("cerrar deja %d ficheros en RAM", len(es))
	}
	// Sin el dorado no se sabe qué páginas sobran, ni hay thaw posible.
	v, d = tmpfsFalso(t)
	escribir(t, filepath.Join(d, "snap.file"), "x")
	escribirPaginas(t, filepath.Join(d, memDiff), paginaDe('A'))
	if _, err := v.recuperar(context.Background(), uid, gid, dir, nuevo, acum, dorado+".no"); err == nil {
		t.Error("sin el dorado no dio error")
	}
	v.cerrar(false, "")
	// Un acumulado que no es un fichero (alguien lo cambió) no se toca.
	raro := t.TempDir()
	v, d = tmpfsFalso(t)
	defer v.cerrar(false, "")
	escribir(t, filepath.Join(d, "snap.file"), "x")
	escribirPaginas(t, filepath.Join(d, memDiff), paginaDe('A'))
	if _, err := v.recuperar(context.Background(), uid, gid, dir, nuevo, raro, dorado); err == nil {
		t.Error("fundió sobre un directorio")
	}
}

// TestAyudanteVolcadoRAM no es un test: es el VMM de TestMontarVolcadoRAM.
func TestAyudanteVolcadoRAM(t *testing.T) {
	jaula := os.Getenv("KLING_TEST_JAULA_RAM")
	if jaula == "" {
		t.Skip("lo lanza TestMontarVolcadoRAM")
	}
	encerrar(t, jaula)
	r := bufio.NewReader(os.Stdin)
	for {
		fmt.Println("listo")
		l, err := r.ReadString('\n')
		if err != nil {
			return
		}
		switch l {
		case "escribe\n":
			fmt.Println(os.WriteFile("/volcado/snap.file", []byte("estado"), 0o600))
		case "llena\n":
			fmt.Println(os.WriteFile("/volcado/mem.diff", make([]byte, 2<<20), 0o600))
		case "mira\n":
			es, err := os.ReadDir("/volcado")
			fmt.Println(len(es), err)
		}
	}
}

// El tmpfs solo lo ve el VMM, con su tope, y al cerrarlo no queda nada ni en su
// jaula ni en la tabla de montajes del host.
func TestMontarVolcadoRAM(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("necesita root")
	}
	m := newTestManager(t)
	m.jailerJailed = true
	jaula := m.jailRoot("id1")
	if err := os.MkdirAll(filepath.Join(jaula, "vieja"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestAyudanteVolcadoRAM$")
	cmd.Env = append(os.Environ(), "KLING_TEST_JAULA_RAM="+jaula)
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNS}
	cmd.Stderr = os.Stderr
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	r := bufio.NewReader(out)
	linea := func() string {
		l, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	pide := func(orden string) string {
		fmt.Fprintln(in, orden)
		l := linea()
		linea() // listo
		return l
	}
	linea()
	antes, _ := os.ReadFile("/proc/self/mountinfo")
	v, err := montarVolcadoRAM(cmd.Process.Pid, jaula, 0, 0, 1<<20)
	if err != nil {
		t.Skipf("sin fsopen/move_mount aquí: %v", err)
	}
	if l := pide("escribe"); l != "<nil>\n" {
		t.Fatalf("el VMM no puede escribir: %s", l)
	}
	f, err := v.abrir("snap.file", 0)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 16)
	n, _ := f.Read(b)
	f.Close()
	if string(b[:n]) != "estado" {
		t.Errorf("leído %q", b[:n])
	}
	if es, _ := os.ReadDir(filepath.Join(jaula, "volcado")); len(es) != 0 {
		t.Error("el host ve el tmpfs por la ruta de la jaula")
	}
	if l := pide("llena"); l == "<nil>\n" {
		t.Error("el tmpfs no tiene tope")
	}
	if ahora, _ := os.ReadFile("/proc/self/mountinfo"); !bytes.Equal(antes, ahora) {
		t.Error("cambió la tabla de montajes del host")
	}
	v.cerrar(true, jaula)
	if l := pide("mira"); l != "0 <nil>\n" {
		t.Errorf("tras cerrar, el VMM ve %s", l)
	}
	// Y se puede volver a montar en el freeze siguiente.
	if v, err = montarVolcadoRAM(cmd.Process.Pid, jaula, 0, 0, 1<<20); err != nil {
		t.Fatal(err)
	}
	v.cerrar(true, jaula)

	// Un daemon que muere a medias no los cierra: lo hace quien lo readopta.
	for range 2 {
		if v, err = montarVolcadoRAM(cmd.Process.Pid, jaula, 0, 0, 1<<20); err != nil {
			t.Fatal(err)
		}
		pide("escribe")
		v.dir.Close()
	}
	m.retirarVolcadoRAM("id1", cmd.Process.Pid)
	if l := pide("mira"); l != "0 <nil>\n" {
		t.Errorf("tras readoptarlo, el VMM ve %s", l)
	}
	if b, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), "mountinfo")); bytes.Contains(b, []byte(" "+dirVolcadoRAM+" ")) {
		t.Error("el tmpfs sigue montado")
	}
}

// Con el disco lleno, la marca de «volcado en curso» falla antes de la pausa: el
// invitado no se entera, y su próximo freeze sigue siendo diferencial.
func TestFreezeSinPoderMarcarNoTocaElInvitado(t *testing.T) {
	t.Setenv("KLING_MIN_FREE_DISK_MIB", "0")
	m := newTestManager(t)
	m.bus = events.New()
	id := newID()
	dir := m.dir(id)
	// Un directorio con algo dentro no se puede pisar con un rename.
	if err := os.MkdirAll(filepath.Join(dir, marcaEnCurso, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, marcaOK), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(m.root, "dorado.mem")
	escribirPaginas(t, base, paginaDe('A'), paginaDe('B'))
	falso := nuevoFcFalso(t)
	mc := m.addForTest(id)
	m.mu.Lock()
	mc.DiffBase, mc.MemMiB = base, 1
	m.socket[id] = falso.Sock
	m.mu.Unlock()
	huecosProbados.Store(filepath.Dir(dir), true)
	if _, err := m.Freeze(context.Background(), id); err == nil {
		t.Fatal("se congeló sin la marca")
	}
	if n := len(falso.llamadasA(http.MethodPatch, "/vm")) + len(falso.llamadasA(http.MethodPut, "/snapshot/create")); n != 0 {
		t.Errorf("%d peticiones al VMM", n)
	}
	if v := vivaDe(t, m, id); v.DiffBase != base || v.State != api.StateRunning {
		t.Errorf("quedó %s con base %q", v.State, v.DiffBase)
	}
}
