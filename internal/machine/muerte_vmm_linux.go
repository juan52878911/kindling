package machine

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// memoriaMuertaMax es lo que puede decir memory.stat de un VMM que ya no tiene
// memoria: el kernel no pone al día sus contadores por menos de ~1 MiB.
const memoriaMuertaMax = 2 << 20

// esperarSinMemoria espera a que el VMM de id, recién matado, haya devuelto su
// RAM al host. No espera a que desaparezca el proceso, que es muerto: con la
// memoria ya libre, a KVM aún le quedan varios períodos de gracia de RCU. Sin
// un cgroup que lo diga, sí lo espera.
func (m *Manager) esperarSinMemoria(id string, pid int, muerto <-chan struct{}) {
	tic := time.NewTicker(time.Millisecond)
	defer tic.Stop()
	for {
		select {
		case <-muerto:
			return
		case <-tic.C:
			if m.cgroupMemoria && sinMemoria(filepath.Join(procRaiz, strconv.Itoa(pid)), m.dirCgroup(id)) {
				return
			}
		}
	}
}

// sinMemoria dice si ningún hilo del proceso proc tiene ya espacio de
// direcciones y su cgroup no cuenta memoria anónima. Ante la duda, no.
func sinMemoria(proc, cgroup string) bool {
	hilos, err := os.ReadDir(filepath.Join(proc, "task"))
	if err != nil {
		return false
	}
	for _, h := range hilos {
		b, err := os.ReadFile(filepath.Join(proc, "task", h.Name(), "status"))
		if err != nil {
			continue // ese hilo ya no está
		}
		// Un hilo que aún no ha soltado la memoria lista su tamaño.
		if strings.Contains(string(b), "\nVmSize:") {
			return false
		}
	}
	b, err := os.ReadFile(filepath.Join(cgroup, "memory.stat"))
	if err != nil {
		return false
	}
	campo, _, _ := strings.Cut(string(b), "\n")
	n, err := strconv.ParseInt(strings.TrimPrefix(campo, "anon "), 10, 64)
	return err == nil && n <= memoriaMuertaMax
}
