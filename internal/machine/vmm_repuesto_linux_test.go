package machine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/juan52878911/kindling/internal/events"
	knet "github.com/juan52878911/kindling/internal/net"
	"github.com/juan52878911/kindling/pkg/api"
)

// jailerReconocible es jailerConAPI con un VMM que liveVMs reconoce por su
// línea de órdenes, como el de verdad.
var jailerReconocible = strings.Replace(jailerConAPI, "sleep 60 <", `sh -c 'sleep 60 & wait' vmm --id "$id" <`, 1)

// bancoRepuesto es bancoEspera con la opción encendida y máquinas congeladas.
func bancoRepuesto(t *testing.T) *bancoEspera {
	t.Helper()
	b := nuevoBancoEspera(t)
	b.m.bus = events.New()
	t.Setenv(envRepuesto, "1")
	if err := os.WriteFile(os.Getenv("KLING_JAILER_BIN"), []byte(jailerReconocible), 0o755); err != nil {
		t.Fatal(err)
	}
	antes := redConservada
	redConservada = func(*Manager, *knet.Net, string) bool { return true }
	t.Cleanup(func() {
		redConservada = antes
		_ = b.m.persistirYa() // su raíz se borra antes de cerrarlo
	})
	return b
}

func (b *bancoEspera) congelada(t *testing.T, i int) (string, *knet.Net) {
	t.Helper()
	id := fmt.Sprintf("%08x00000000", 0xc0000000+i)
	n := knet.Plan(100+i, id)
	dir := b.m.dir(id)
	if err := errors.Join(os.Symlink("/proc/self/ns/net", filepath.Join(dirNetns, n.NS)), os.MkdirAll(dir, 0o755),
		os.WriteFile(filepath.Join(dir, consolaVMM), []byte("la ejecución anterior"), 0o644)); err != nil {
		t.Fatal(err)
	}
	mc := b.m.addForTest(id)
	b.m.mu.Lock()
	ahora := time.Now()
	mc.State, mc.NetIndex, mc.FrozenAt = api.StateWarm, 100+i, &ahora
	b.m.mu.Unlock()
	b.servirAPI(t, id)
	return id, n
}

func (b *bancoEspera) repuestoDe(id string) *vmmEspera {
	e := &b.m.vmmEspera
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.thaw[id]
}

func (b *bancoEspera) conRepuesto(t *testing.T, i int) (string, *knet.Net, int) {
	t.Helper()
	id, n := b.congelada(t, i)
	b.m.prepararRepuesto(id)
	v := b.repuestoDe(id)
	if v == nil {
		t.Fatal("no se preparó el repuesto")
	}
	t.Cleanup(func() { _ = syscall.Kill(v.pid, syscall.SIGKILL) })
	return id, n, v.pid
}

// sinRepuesto comprueba que no queda nada suyo y que la máquina sigue igual.
func (b *bancoEspera) sinRepuesto(t *testing.T, id string, pid int) {
	t.Helper()
	if !waitGone(pid, 5*time.Second) {
		t.Errorf("el repuesto %d sigue vivo", pid)
	}
	if b.repuestoDe(id) != nil {
		t.Error("sigue en el registro")
	}
	if _, hay := b.m.vmmDeCongelado.Load(id); hay {
		t.Error("sigue apuntado como el VMM de su freeze")
	}
	for _, r := range []string{b.m.jailRoot(id), filepath.Join(b.m.dir(id), consolaRepuesto), filepath.Join(b.m.dir(id), ficheroVMMCongelado)} {
		if _, err := os.Lstat(r); !os.IsNotExist(err) {
			t.Errorf("queda %s (%v)", r, err)
		}
	}
	b.consola(t, id, "la ejecución anterior")
}

func (b *bancoEspera) consola(t *testing.T, id, quiero string) {
	t.Helper()
	if got, err := os.ReadFile(filepath.Join(b.m.dir(id), consolaVMM)); err != nil || string(got) != quiero {
		t.Errorf("consola de la máquina = %q (%v), quería %q", got, err, quiero)
	}
}

func TestRepuestoApagadoNoLanzaNada(t *testing.T) {
	b := bancoRepuesto(t)
	for _, v := range []string{"", "0", "on"} {
		t.Setenv(envRepuesto, v)
		id, _ := b.congelada(t, len(v))
		b.m.repuestoLuego(id)
		time.Sleep(2 * demoraVMMEspera)
		if c := b.cuantosLanzados(t); c != 0 || topeRepuestos() != 0 {
			t.Fatalf("%s=%q: %d lanzamientos, tope %d", envRepuesto, v, c, topeRepuestos())
		}
	}
}

func TestRepuestoSirveASuMaquina(t *testing.T) {
	b := bancoRepuesto(t)
	id, n := b.congelada(t, 1)
	b.m.repuestoLuego(id)
	b.hasta(t, "no se preparó", func() bool { return b.repuestoDe(id) != nil })
	pid := b.repuestoDe(id).pid
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })

	// Mientras espera: apuntado, sin nada de la máquina en su jaula y con la
	// consola de la última ejecución en su sitio.
	if got := pidCongeladoApuntado(b.m.dir(id)); got != pid {
		t.Errorf("apuntado %d, quería %d", got, pid)
	}
	if _, err := os.Lstat(filepath.Join(b.m.jailRoot(id), b.m.root)); !os.IsNotExist(err) {
		t.Errorf("su jaula ya tiene ficheros de la máquina (%v)", err)
	}
	b.consola(t, id, "la ejecución anterior")
	if !b.m.esRepuesto(id, pid) || b.m.esRepuesto(id, pid+1) {
		t.Error("esRepuesto no lo distingue")
	}

	// Otra máquina no lo recibe: lanza el suyo.
	otra, on := b.congelada(t, 2)
	ajeno, _, _, err := b.m.spawnJailed(otra, on, nil, func() error { return nil })
	if err != nil || ajeno == pid {
		t.Fatalf("otra máquina recibió %d (%v)", ajeno, err)
	}
	_ = syscall.Kill(ajeno, syscall.SIGKILL)

	poblado := false
	got, _, _, err := b.m.spawnJailed(id, n, nil, func() error { poblado = true; return nil })
	if err != nil || got != pid || !poblado {
		t.Fatalf("spawnJailed = %d %v (poblado %v), quería el repuesto %d", got, err, poblado, pid)
	}
	b.consola(t, id, "")
	if _, hay := b.m.vmmDeCongelado.Load(id); hay || pidCongeladoApuntado(b.m.dir(id)) != 0 || b.m.esRepuesto(id, pid) {
		t.Error("sigue apuntado como sobrante después de estrenarlo")
	}
	b.m.descartarRepuesto(id) // ya es de la máquina
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("el VMM de la máquina murió: %v", err)
	}
}

// Si no vale, el thaw lanza el suyo.
func TestRepuestoQueNoValeSeSustituye(t *testing.T) {
	for nombre, romper := range map[string]func(b *bancoEspera, id string, pid int, n *knet.Net) error{
		"muerto": func(_ *bancoEspera, _ string, pid int, _ *knet.Net) error {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			waitGone(pid, 5*time.Second)
			return nil
		},
		"binario nuevo": func(b *bancoEspera, _ string, _ int, _ *knet.Net) error {
			nuevo := b.vmm + ".nuevo"
			return errors.Join(os.WriteFile(nuevo, []byte("otro"), 0o755), os.Rename(nuevo, b.vmm))
		},
		"otro netns": func(_ *bancoEspera, _ string, _ int, n *knet.Net) error {
			ruta := filepath.Join(dirNetns, n.NS)
			return errors.Join(os.Remove(ruta), os.Symlink("/proc/self/ns/mnt", ruta))
		},
		"sin consola": func(b *bancoEspera, id string, _ int, _ *knet.Net) error {
			return os.Remove(filepath.Join(b.m.dir(id), consolaRepuesto))
		},
	} {
		t.Run(nombre, func(t *testing.T) {
			b := bancoRepuesto(t)
			id, n, pid := b.conRepuesto(t, 1)
			if err := romper(b, id, pid, n); err != nil {
				t.Fatal(err)
			}
			got, _, _, err := b.m.spawnJailed(id, n, nil, func() error { return nil })
			if err != nil || got == pid || got == 0 {
				t.Fatalf("spawnJailed = %d, %v; quería uno recién lanzado y no el %d", got, err, pid)
			}
			defer syscall.Kill(got, syscall.SIGKILL)
			if !waitGone(pid, 5*time.Second) {
				t.Error("el descartado sigue vivo")
			}
			if c := b.cuantosLanzados(t); c != 2 {
				t.Errorf("%d lanzamientos, quería 2", c)
			}
			if _, hay := b.m.vmmDeCongelado.Load(id); hay {
				t.Error("la marca del descartado quedó puesta")
			}
			b.consola(t, id, "")
		})
	}
	t.Run("no se puede poblar", func(t *testing.T) {
		b := bancoRepuesto(t)
		id, n, pid := b.conRepuesto(t, 1)
		if _, _, _, err := b.m.spawnJailed(id, n, nil, func() error { return syscall.EIO }); !errors.Is(err, syscall.EIO) {
			t.Fatalf("err = %v", err)
		}
		if !waitGone(pid, 5*time.Second) {
			t.Error("quedó vivo tras un thaw fallido")
		}
	})
}

func TestRepuestoNoDejaRastro(t *testing.T) {
	for nombre, quitar := range map[string]func(b *bancoEspera, id string, n *knet.Net) error{
		"stop o rm": func(b *bancoEspera, id string, _ *knet.Net) error {
			if !b.m.kill(id) {
				return errors.New("kill dice que sigue vivo")
			}
			return nil
		},
		"sin red": func(b *bancoEspera, id string, n *knet.Net) error { b.m.desmontarRed(n, id); return nil },
		"al cerrar": func(b *bancoEspera, id string, _ *knet.Net) error {
			b.m.cerrarFondoRed()
			b.m.prepararRepuesto(id)
			return nil
		},
	} {
		t.Run(nombre, func(t *testing.T) {
			b := bancoRepuesto(t)
			id, n, pid := b.conRepuesto(t, 1)
			if err := quitar(b, id, n); err != nil {
				t.Fatal(err)
			}
			b.sinRepuesto(t, id, pid)
			if c := b.cuantosLanzados(t); c != 1 {
				t.Errorf("%d lanzamientos, quería 1", c)
			}
		})
	}
	t.Run("jailer falla", func(t *testing.T) {
		b := bancoRepuesto(t)
		t.Setenv("KLING_JAILER_BIN", "/bin/false")
		id, _ := b.congelada(t, 1)
		b.m.prepararRepuesto(id)
		b.sinRepuesto(t, id, 1<<30)
	})
	t.Run("su API no contesta", func(t *testing.T) {
		b := bancoRepuesto(t)
		id, _ := b.congelada(t, 1)
		muere := strings.Replace(jailerConAPI, "sleep 60 <", "true <", 1)
		if err := os.WriteFile(os.Getenv("KLING_JAILER_BIN"), []byte(muere), 0o755); err != nil {
			t.Fatal(err)
		}
		// El socket de otra raíz: nadie atiende en el suyo.
		b.m.root = b.m.root + "/x"
		if err := os.MkdirAll(b.m.dir(id), 0o755); err != nil {
			t.Fatal(err)
		}
		b.m.prepararRepuesto(id)
		if b.repuestoDe(id) != nil {
			t.Error("se dio por bueno un VMM muerto")
		}
		if _, err := os.Lstat(b.m.jailRoot(id)); !os.IsNotExist(err) {
			t.Errorf("queda su jaula (%v)", err)
		}
	})
}

// Solo para una congelada que nadie tiene tomada, con su red y sin otro VMM.
func TestRepuestoSoloParaUnaCongelada(t *testing.T) {
	for nombre, cambiar := range map[string]func(b *bancoEspera, id string) func(){
		"despierta": func(b *bancoEspera, id string) func() {
			b.m.mu.Lock()
			b.m.byID[id].State = api.StateRunning
			b.m.mu.Unlock()
			return nil
		},
		"tomada": func(b *bancoEspera, id string) func() { return b.m.lock(id) },
		"borrada": func(b *bancoEspera, id string) func() {
			b.m.mu.Lock()
			delete(b.m.byID, id)
			b.m.mu.Unlock()
			return nil
		},
		"sin red": func(*bancoEspera, string) func() {
			redConservada = func(*Manager, *knet.Net, string) bool { return false }
			return nil
		},
		"bloqueado": func(b *bancoEspera, _ string) func() { b.m.JailerBlocked = "no"; return nil },
	} {
		t.Run(nombre, func(t *testing.T) {
			b := bancoRepuesto(t)
			id, _ := b.congelada(t, 1)
			if soltar := cambiar(b, id); soltar != nil {
				defer soltar()
			}
			b.m.prepararRepuesto(id)
			if c := b.cuantosLanzados(t); c != 0 {
				t.Errorf("%d lanzamientos", c)
			}
		})
	}
	t.Run("con otro VMM vivo", func(t *testing.T) {
		b := bancoRepuesto(t)
		id, _, pid := b.conRepuesto(t, 1)
		b.m.prepararRepuesto(id)
		if v := b.repuestoDe(id); b.cuantosLanzados(t) != 1 || v == nil || v.pid != pid {
			t.Error("se lanzó un segundo VMM para la misma máquina")
		}
	})
}

func TestRepuestoTope(t *testing.T) {
	b := bancoRepuesto(t)
	t.Setenv(envRepuestoMax, "2")
	uno, _, pidUno := b.conRepuesto(t, 1)
	dos, _, _ := b.conRepuesto(t, 2)
	tres, _ := b.congelada(t, 3)
	b.m.prepararRepuesto(tres)
	if b.repuestoDe(tres) != nil || b.cuantosLanzados(t) != 2 {
		t.Fatal("en una tanda, el tercero le quitó el sitio a otro")
	}
	antes := repuestoCede
	repuestoCede = 0
	t.Cleanup(func() { repuestoCede = antes })
	// El más antiguo, con su máquina en uso: no se le quita.
	soltar := b.m.lock(uno)
	b.m.prepararRepuesto(tres)
	soltar()
	if b.repuestoDe(uno) == nil || b.repuestoDe(tres) != nil {
		t.Fatal("se llevó el de una máquina que alguien tiene tomada")
	}
	b.m.prepararRepuesto(tres)
	if b.repuestoDe(tres) == nil || b.repuestoDe(dos) == nil {
		t.Fatal("no cedió el más antiguo")
	}
	b.sinRepuesto(t, uno, pidUno)
}

// Muchos freezes, thaws y descartes a la vez: cada VMM acaba en su máquina o
// muerto, y nunca hay más que el tope.
func TestRepuestoALaVez(t *testing.T) {
	b := bancoRepuesto(t)
	t.Setenv(envRepuestoMax, "3")
	antes := repuestoCede
	repuestoCede = 0
	t.Cleanup(func() { repuestoCede = antes })
	var wg sync.WaitGroup
	pids := make([]int, 6)
	for i := range pids {
		id, n := b.congelada(t, 10+i)
		wg.Add(3)
		go func() { defer wg.Done(); b.m.prepararRepuesto(id) }()
		go func() { defer wg.Done(); b.m.descartarRepuesto(id) }()
		go func() {
			defer wg.Done()
			defer b.m.lock(id)()
			pid, _, _, err := b.m.spawnJailed(id, n, nil, func() error { return nil })
			if err != nil {
				t.Errorf("%s: %v", id, err)
			}
			pids[i] = pid
			b.m.mu.Lock()
			b.m.byID[id].State, b.m.byID[id].PID = api.StateRunning, pid
			b.m.mu.Unlock()
		}()
	}
	wg.Wait()
	vistos := map[int]bool{}
	for i, pid := range pids {
		if pid == 0 || vistos[pid] || syscall.Kill(pid, 0) != nil {
			t.Errorf("máquina %d: VMM %d repetido o muerto", i, pid)
		}
		vistos[pid] = true
		defer syscall.Kill(pid, syscall.SIGKILL)
	}
	for id, pid := range b.m.liveVMs() {
		if !vistos[pid] {
			t.Errorf("sobra el VMM %d de %s", pid, id)
		}
	}
	if len(b.m.vmmEspera.thaw) != 0 {
		t.Errorf("quedan %d repuestos de máquinas despiertas", len(b.m.vmmEspera.thaw))
	}
}

// Un thaw que falla antes de lanzar nada no toma el repuesto por la máquina
// despierta, ni con él en el registro ni después de reiniciar el daemon.
func TestThawNoReadoptaElRepuesto(t *testing.T) {
	b := bancoRepuesto(t)
	id, _, pid := b.conRepuesto(t, 1)
	if _, err := b.m.Thaw(context.Background(), id); err == nil {
		t.Fatal("despertó una máquina sin volcado")
	}
	if mc, _ := b.m.Get(id); mc.State != api.StateWarm || b.repuestoDe(id) == nil {
		t.Fatalf("quedó %s, repuesto %v", mc.State, b.repuestoDe(id))
	}
	// Otro daemon que no lo tiene en su registro.
	b.m.vmmEspera.mu.Lock()
	delete(b.m.vmmEspera.thaw, id)
	b.m.vmmEspera.mu.Unlock()
	if _, err := b.m.Thaw(context.Background(), id); err == nil {
		t.Fatal("despertó una máquina sin volcado")
	}
	if mc, _ := b.m.Get(id); mc.State != api.StateWarm {
		t.Fatalf("quedó %s", mc.State)
	}
	if !waitGone(pid, 5*time.Second) {
		t.Error("el thaw dejó vivo un VMM vacío que no es suyo")
	}
}

// Con un repuesto, o con el disco lento, se carga en pausa mientras se retira el
// sello, sin retener la puerta de arranque, y el invitado no corre hasta que el sello está retirado y las barreras del host, puestas. Si
// algo falla antes, no corre nunca y el volcado sigue valiendo.
func TestThawEnPausaNoCorreAntesDeTiempo(t *testing.T) {
	t.Run("con repuesto", func(t *testing.T) { thawEnPausa(t, true) })
	t.Run("disco lento", func(t *testing.T) { thawEnPausa(t, false) })
}

func thawEnPausa(t *testing.T, repuesto bool) {
	sinDisco, sinBarreras := errors.New("sin disco"), errors.New("sin barreras")
	for _, c := range []struct {
		nombre              string
		sello, barreras     error
		falla               string // ruta de la API que da un 400
		reanuda, seConserva bool
		seVa, sinSchema     bool // quien lo pidió se va esperando al disco; sello de v0.8-v0.20
		hecho, marcaVieja   bool // el rename del sello se hace; queda la marca de otro volcado
	}{
		{nombre: "bien", reanuda: true},
		{nombre: "el sello no se retira", sello: sinDisco, seConserva: true},
		{nombre: "el sello no se retira, con una marca vieja", sello: sinDisco, marcaVieja: true, seConserva: true},
		{nombre: "el sello se retira y falla su fsync", sello: sinDisco, hecho: true, seConserva: true},
		{nombre: "sin barreras", barreras: sinBarreras, seConserva: true},
		{nombre: "se va", seVa: true, seConserva: true},
		{nombre: "se va, sello sin schema", seVa: true, sinSchema: true, seConserva: true},
		{nombre: "no carga", falla: "PUT /snapshot/load", seConserva: true},
		{nombre: "no reanuda", falla: "PATCH /vm", reanuda: true},
	} {
		t.Run(c.nombre, func(t *testing.T) {
			b := bancoRepuesto(t)
			f := &fcFalso{fallos: map[string]fallosFC{}, estado: estadoNoArrancado}
			if metodo, ruta, ok := strings.Cut(c.falla, " "); ok {
				f.fallar(metodo, ruta, 400, "no")
			}
			b.api = f.atender
			usarBarrerasFalsas(t, func() error { return c.barreras })
			viejo, cargado := renombrarMarca, make(chan struct{})
			t.Cleanup(func() { renombrarMarca = viejo })

			b.m.launchGate = make(chan struct{}, 1)
			id, _ := b.congelada(t, 1)
			if repuesto {
				b.m.prepararRepuesto(id)
			}
			t.Cleanup(func() {
				for _, pid := range b.m.liveVMs() {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			dir := b.m.dir(id)
			img := filepath.Join(b.m.root, "images")
			if err := errors.Join(os.MkdirAll(img, 0o755), os.WriteFile(filepath.Join(img, "x.ext4"), nil, 0o644)); err != nil {
				t.Fatal(err)
			}
			volcadoSellado(t, dir)
			if c.sinSchema {
				quitarSchema(t, dir)
			}
			if c.marcaVieja {
				if err := os.WriteFile(filepath.Join(dir, marcaEnCurso), []byte(`{"snap_sha256":"de otro volcado"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			b.m.mu.Lock()
			b.m.byID[id].Image, b.m.byID[id].VCPUs, b.m.byID[id].MemMiB = "x", 1, 1
			b.m.mu.Unlock()
			sellado := func() bool { return volcadoValido(dir, nil) == nil }
			var una sync.Once
			renombrarMarca = func(de, a string) error {
				if filepath.Base(a) == marcaEnCurso {
					<-cargado // un fsync lento: la carga no lo espera
					time.Sleep(20 * time.Millisecond)
					if len(b.m.launchGate) != 0 && c.falla != "PUT /snapshot/load" {
						t.Error("retiene la puerta de arranque mientras espera al disco")
					}
					if c.seVa {
						cancel()
					}
					if c.hecho {
						if err := viejo(de, a); err != nil {
							return err
						}
					}
					if c.sello != nil {
						return c.sello
					}
				}
				return viejo(de, a)
			}
			f.enGancho(func(metodo, ruta string) {
				switch metodo + " " + ruta {
				case "PUT /snapshot/load":
					if !sellado() {
						t.Error("el sello ya no estaba al cargar: la carga lo esperó")
					}
					una.Do(func() { close(cargado) })
				case "PATCH /vm":
					if sellado() {
						t.Error("el invitado corre con el volcado sellado")
					}
				}
			})
			_, err := b.m.Thaw(ctx, id)
			una.Do(func() { close(cargado) })
			if !c.reanuda && err == nil {
				t.Fatal("despertó")
			}
			for _, quiero := range []error{c.sello, c.barreras} {
				if quiero != nil && !errors.Is(err, quiero) {
					t.Errorf("err = %v, quería %v", err, quiero)
				}
			}
			cargas := f.llamadasA("PUT", "/snapshot/load")
			if len(cargas) != 1 || !strings.Contains(string(cargas[0].Cuerpo), `"resume_vm":false`) {
				t.Fatalf("cargas: %+v", cargas)
			}
			if n := len(f.llamadasA("PATCH", "/vm")); (n > 0) != c.reanuda {
				t.Errorf("%d peticiones de reanudar", n)
			}
			if c.seConserva && !sellado() {
				t.Error("el invitado no corrió y el volcado se dio por perdido")
			}
			if c.reanuda && sellado() {
				t.Error("el invitado pudo correr y el volcado vale")
			}
		})
	}
}

// El daemon muere con un repuesto esperando: el siguiente lo mata y la máquina
// sigue congelada.
func TestReiniciarMataElRepuesto(t *testing.T) {
	b := bancoRepuesto(t)
	id, _, pid := b.conRepuesto(t, 1)
	dir := b.m.dir(id)
	volcadoSellado(t, dir)
	if err := b.m.persistirYa(); err != nil {
		t.Fatal(err)
	}
	// Como un SIGKILL: el que muere no limpia nada.
	b.m.vmmEspera.mu.Lock()
	delete(b.m.vmmEspera.thaw, id)
	b.m.vmmEspera.mu.Unlock()

	m, err := NewManager(b.m.root, b.vmm, "", events.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	if !waitGone(pid, 5*time.Second) {
		t.Error("quedó huérfano")
	}
	mc, ok := m.Get(id)
	if !ok || mc.State != api.StateWarm || mc.PID != 0 {
		t.Fatalf("la máquina quedó %+v", mc)
	}
}

// Un freeze pendiente en su registro no se tira porque haya un repuesto vivo.
func TestRepuestoNoTiraUnFreezePendiente(t *testing.T) {
	m, dir, _ := maquinaConRegistro(t, true)
	if err := os.Remove(m.alm.acumuladoDiff(idRegistro)); err != nil {
		t.Fatal(err) // sin él no se puede pasar
	}
	m.priv = &Privileges{}
	sock := filepath.Join(dir, "fc.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("la ruta del socket no cabe: %v", err)
	}
	defer l.Close()
	cmd, _ := lanzarProcesoFalso(t, argSocketVMM, sock)
	if got := m.vmmVivoDe(idRegistro); got != cmd.Process.Pid {
		t.Fatalf("vmmVivoDe = %d, quería %d", got, cmd.Process.Pid)
	}
	m.apuntarVMMDeCongelado(idRegistro, cmd.Process.Pid)
	m.aplicarRegistrosPendientes()
	if !hayRegistro(dir) {
		t.Error("tiró la única copia de la memoria de un freeze")
	}
	// Uno que no está apuntado es el invitado, en pausa: reconcile lo reanuda.
	m.olvidarVMMDeCongelado(idRegistro)
	m.aplicarRegistrosPendientes()
	if hayRegistro(dir) {
		t.Error("con el invitado vivo el registro sobra")
	}
}

// Un repuesto no se lanza a costa de la RAM que el host se guarda.
func TestRepuestoNoSinRAM(t *testing.T) {
	b := bancoRepuesto(t)
	t.Setenv("KLING_MIN_FREE_MIB", "500")
	antes := availableMiB
	defer func() { availableMiB = antes }()
	availableMiB = func() int { return 500 + repuestoMiB - 1 }
	id, _ := b.congelada(t, 1)
	b.m.prepararRepuesto(id)
	if b.repuestoDe(id) != nil {
		t.Fatal("se lanzó sin RAM")
	}
	availableMiB = func() int { return 500 + repuestoMiB }
	b.m.prepararRepuesto(id)
	if b.repuestoDe(id) == nil {
		t.Fatal("no se lanzó habiendo RAM")
	}
}

// Un host que no deja montar en un VMM ya lanzado (setns o move_mount
// prohibidos) no se nota: esa máquina y las siguientes van por el bind del host.
func TestSinPoderMontarEnElVMM(t *testing.T) {
	if os.Geteuid() != 0 || os.Getenv("KLING_TEST_MOUNTS") != "1" {
		t.Skip("needs root and KLING_TEST_MOUNTS=1")
	}
	for _, conRepuesto := range []bool{false, true} {
		t.Run(fmt.Sprintf("repuesto=%v", conRepuesto), func(t *testing.T) {
			b := bancoRepuesto(t)
			sabe, meter := montajesPropios, meterAlmacen
			t.Cleanup(func() { montajesPropios, meterAlmacen = sabe, meter })
			montajesPropios = func() bool { return true }
			intentos, falla := 0, error(syscall.ESRCH)
			meterAlmacen = func(int, string, string, uint64) error {
				intentos++
				return fmt.Errorf("setns: %w", falla)
			}
			b.m.alm = nuevoAlmacen(b.m.root, &Privileges{})
			lanzar := func(i int) (int, error) {
				id, n := b.congelada(t, i)
				d := b.m.alm.dirInstancia(id)
				if err := errors.Join(os.MkdirAll(d, 0o700), os.WriteFile(filepath.Join(d, "overlay.ext4"), []byte("disco"), 0o600)); err != nil {
					t.Fatal(err)
				}
				if conRepuesto {
					b.m.prepararRepuesto(id)
					if (b.repuestoDe(id) != nil) != (i < 3) {
						t.Errorf("máquina %d: repuesto %v", i, b.repuestoDe(id))
					}
				}
				pid, _, _, err := b.m.spawnJailed(id, n, nil, func() error { return nil })
				if err == nil {
					t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL); _ = b.m.borrarJail(id) })
					if b, rerr := os.ReadFile(filepath.Join(b.m.jailRoot(id), d, "overlay.ext4")); rerr != nil || string(b) != "disco" {
						t.Errorf("máquina %d: en su jaula %q %v", i, b, rerr)
					}
				}
				return pid, err
			}
			// Que muriera el VMM no dice nada del host.
			if _, err := lanzar(1); !errors.Is(err, syscall.ESRCH) || b.m.sinMontajes.Load() {
				t.Fatalf("%v, sinMontajes=%v", err, b.m.sinMontajes.Load())
			}
			intentos, falla = 0, syscall.EPERM
			for i := 2; i < 5; i++ {
				if _, err := lanzar(i); err != nil {
					t.Fatalf("máquina %d: %v", i, err)
				}
			}
			if intentos != 1 {
				t.Errorf("%d intentos de montar, quería 1", intentos)
			}
		})
	}
}
