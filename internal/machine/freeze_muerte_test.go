package machine

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/juan52878911/kindling/internal/events"
	"github.com/juan52878911/kindling/pkg/api"
)

// El VMM no se mata hasta que su volcado está sellado y él apuntado: si el
// daemon muere antes, reconcile lo reanuda, y si muere después, la máquina
// queda warm. Al revés, una muerte del daemon entre las dos cosas perdía la
// RAM. El que sobrevive al plazo sigue apuntado.
func TestFreezeSellaAntesDeMatarElVMM(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	t.Setenv("KLING_MIN_FREE_DISK_MIB", "0")
	id := newID()
	dir := m.dir(id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	vmm := exec.Command("sleep", "60")
	if err := vmm.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vmm.Process.Kill(); _ = vmm.Wait() })

	falso := nuevoFcFalso(t)
	mc := m.addForTest(id)
	m.mu.Lock()
	mc.MemMiB = 1
	mc.PID = vmm.Process.Pid
	m.socket[id] = falso.Sock
	m.mu.Unlock()
	falso.enGancho(func(metodo, ruta string) {
		if metodo == http.MethodPut && ruta == "/snapshot/create" {
			_ = os.WriteFile(filepath.Join(dir, "snap.file"), []byte("snap"), 0o644)
			escribirPaginas(t, filepath.Join(dir, "mem.file"), paginaDe('A'))
		}
	})

	senal := make(chan struct{}, 1)
	soltar := make(chan struct{})
	prevSenal, prevPlazo := senalMatar, plazoMuerte
	senalMatar = func(int) {
		senal <- struct{}{}
		<-soltar
	}
	plazoMuerte = 20 * time.Millisecond
	t.Cleanup(func() { senalMatar, plazoMuerte = prevSenal, prevPlazo })

	hecho := make(chan error, 1)
	go func() {
		_, err := m.Freeze(context.Background(), id)
		hecho <- err
	}()
	select {
	case <-senal:
	case err := <-hecho:
		t.Fatalf("Freeze acabó sin matar el VMM: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("Freeze no llegó a matar el VMM")
	}
	for _, f := range []string{marcaOK, ficheroVMMCongelado} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("se mata el VMM sin %s en disco: %v", f, err)
		}
	}
	close(soltar)
	if err := <-hecho; err != nil {
		t.Fatalf("Freeze: %v", err)
	}

	// El VMM no murió (la señal era de mentira): queda apuntado, y el
	// volcado sellado y la máquina warm, como cuando iba en serie.
	pid, err := os.ReadFile(filepath.Join(dir, ficheroVMMCongelado))
	if err != nil {
		t.Fatalf("no se apuntó el VMM que sobrevivió: %v", err)
	}
	if string(pid) == "" {
		t.Fatal("marca del VMM vacía")
	}
	if _, err := os.Stat(filepath.Join(dir, marcaOK)); err != nil {
		t.Fatalf("sin sello tras el freeze: %v", err)
	}
	if viva := vivaDe(t, m, id); viva.State != api.StateWarm {
		t.Fatalf("estado = %s, quería warm", viva.State)
	}
}

// Un pánico al matar el VMM sale por Freeze, y el VMM queda apuntado.
func TestFreezePanicoAlMatarSalePorFreeze(t *testing.T) {
	m := newTestManager(t)
	m.bus = events.New()
	t.Setenv("KLING_MIN_FREE_DISK_MIB", "0")
	id := newID()
	dir := m.dir(id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	vmm := exec.Command("sleep", "60")
	if err := vmm.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vmm.Process.Kill(); _ = vmm.Wait() })
	falso := nuevoFcFalso(t)
	mc := m.addForTest(id)
	m.mu.Lock()
	mc.MemMiB = 1
	mc.PID = vmm.Process.Pid
	m.socket[id] = falso.Sock
	m.mu.Unlock()
	falso.enGancho(func(metodo, ruta string) {
		if metodo == http.MethodPut && ruta == "/snapshot/create" {
			_ = os.WriteFile(filepath.Join(dir, "snap.file"), []byte("snap"), 0o644)
			escribirPaginas(t, filepath.Join(dir, "mem.file"), paginaDe('A'))
		}
	})
	prevSenal := senalMatar
	senalMatar = func(int) { panic("señal rota") }
	t.Cleanup(func() { senalMatar = prevSenal })

	defer func() {
		if r := recover(); r != "señal rota" {
			t.Fatalf("recover = %v, quería el pánico de la señal", r)
		}
		// Su volcado ya está sellado: un reinicio no puede readoptarlo.
		if _, err := os.Stat(filepath.Join(dir, ficheroVMMCongelado)); err != nil {
			t.Errorf("el VMM que no se llegó a matar no quedó apuntado: %v", err)
		}
	}()
	_, _ = m.Freeze(context.Background(), id)
	t.Fatal("Freeze no propagó el pánico")
}
