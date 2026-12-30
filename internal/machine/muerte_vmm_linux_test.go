package machine

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/juan52878911/kindling/internal/events"
	"github.com/juan52878911/kindling/pkg/api"
)

func TestSinMemoria(t *testing.T) {
	proc, cg := t.TempDir(), t.TempDir()
	hilo := func(n, status string) { escribir(t, filepath.Join(proc, "task", n, "status"), status) }
	stat := func(s string) { escribir(t, filepath.Join(cg, "memory.stat"), s) }

	hilo("1", "State:\tZ\n")
	hilo("2", "State:\tR\nVmSize:\t  10 kB\n")
	stat("anon 0\nfile 9\n")
	if sinMemoria(proc, cg) {
		t.Error("un hilo aún la tiene")
	}
	hilo("2", "State:\tZ\n")
	if !sinMemoria(proc, cg) {
		t.Error("ningún hilo la tiene y el cgroup está a cero")
	}
	stat("anon 9000000\nfile 9\n")
	if sinMemoria(proc, cg) {
		t.Error("el cgroup aún la cuenta")
	}
	// Ante la duda, no.
	stat("file 0\n")
	if sinMemoria(proc, cg) {
		t.Error("memory.stat sin anon")
	}
	if sinMemoria(proc, t.TempDir()) || sinMemoria(t.TempDir(), cg) {
		t.Error("sin cgroup o sin proceso")
	}
}

// vmmMoribundo es un VMM que ya devolvió su memoria pero cuyo proceso sigue ahí
// hasta que se llama a morir.
func vmmMoribundo(t *testing.T, m *Manager, id string) (pid int, morir func()) {
	t.Helper()
	vmm := exec.Command("sleep", "60")
	if err := vmm.Start(); err != nil {
		t.Fatal(err)
	}
	pid = vmm.Process.Pid
	morir = func() { _ = vmm.Process.Kill(); _ = vmm.Wait() }
	t.Cleanup(morir)
	m.cgroupMemoria, m.cgroupRoot = true, t.TempDir()
	escribir(t, filepath.Join(m.dirCgroup(id), "memory.stat"), "anon 0\n")
	escribir(t, filepath.Join(procVacio(t), strconv.Itoa(pid), "task", "1", "status"), "State:\tZ\n")
	prev := senalMatar
	senalMatar = func(int) {}
	t.Cleanup(func() { senalMatar = prev })
	return pid, morir
}

func esperarLibre(t *testing.T, m *Manager, id string) {
	t.Helper()
	for lim := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if soltar, ok := m.tryLock(id); ok {
			soltar()
			return
		}
		if time.Now().After(lim) {
			t.Fatal("nadie soltó el cerrojo de la máquina")
		}
	}
}

// rm contesta con la RAM devuelta, pero mientras el proceso exista la tumba
// guarda su PID, el cerrojo sigue tomado y no se borra nada suyo.
func TestRemoveContestaConLaMemoriaDevuelta(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	id := newID()
	maquinaConDir(t, m, id, "caja")
	pid, morir := vmmMoribundo(t, m, id)
	m.mu.Lock()
	m.byID[id].PID = pid
	m.mu.Unlock()

	if err := m.Remove(id); err != nil {
		t.Fatal(err)
	}
	m.mu.RLock()
	tumba := m.byID[id].Clone()
	m.mu.RUnlock()
	if !esTumba(tumba) || tumba.PID != pid {
		t.Errorf("tumba %q con PID %d, quería el %d", tumba.Name, tumba.PID, pid)
	}
	if _, ok := m.tryLock(id); ok {
		t.Error("el cerrojo está suelto con el VMM vivo")
	}
	if !existe(m.dir(id)) {
		t.Error("borró su directorio con el VMM vivo")
	}
	morir()
	esperarLibre(t, m, id)
	if _, ok := m.Get(id); ok || existe(m.dir(id)) {
		t.Error("muerto el VMM, no se limpió")
	}
}

// Con volúmenes, rm espera a que el VMM muera: quedan libres al contestar.
func TestRemoveConVolumenesEsperaLaMuerte(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	id := newID()
	maquinaConDir(t, m, id, "caja")
	pid, morir := vmmMoribundo(t, m, id)
	m.mu.Lock()
	m.byID[id].PID = pid
	m.byID[id].Volumes = []api.VolumeAttachment{{Name: "datos", Mount: "/data"}}
	m.mu.Unlock()
	hecho := make(chan error, 1)
	go func() { hecho <- m.Remove(id) }()
	select {
	case <-hecho:
		t.Fatal("contestó con el VMM vivo y su volumen dentro")
	case <-time.After(200 * time.Millisecond):
	}
	morir()
	if err := <-hecho; err != nil {
		t.Fatal(err)
	}
	esperarLibre(t, m, id)
}

// freeze contesta con la máquina ya congelada y la RAM devuelta; el cerrojo no
// se suelta hasta que el proceso muere, así que un thaw no lo encuentra vivo.
func TestFreezeContestaConLaMemoriaDevuelta(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	t.Setenv("KLING_MIN_FREE_DISK_MIB", "0")
	id := newID()
	dir := m.dir(id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	falso := nuevoFcFalso(t)
	mc := m.addForTest(id)
	pid, morir := vmmMoribundo(t, m, id)
	m.mu.Lock()
	mc.MemMiB, mc.PID = 1, pid
	m.socket[id] = falso.Sock
	m.mu.Unlock()
	falso.enGancho(func(metodo, ruta string) {
		if metodo == http.MethodPut && ruta == "/snapshot/create" {
			_ = os.WriteFile(filepath.Join(dir, "snap.file"), []byte("snap"), 0o644)
			escribirPaginas(t, filepath.Join(dir, "mem.file"), paginaDe('A'))
		}
	})
	out, err := m.Freeze(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if out.State != api.StateWarm {
		t.Errorf("estado %s", out.State)
	}
	if _, ok := m.tryLock(id); ok {
		t.Error("el cerrojo está suelto con el VMM vivo")
	}
	if !existe(filepath.Join(dir, ficheroVMMCongelado)) {
		t.Error("el VMM vivo no está apuntado")
	}
	morir()
	esperarLibre(t, m, id)
	if existe(filepath.Join(dir, ficheroVMMCongelado)) {
		t.Error("muerto, sigue apuntado")
	}
}
