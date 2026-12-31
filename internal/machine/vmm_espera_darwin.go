package machine

import knet "github.com/juan52878911/kindling/internal/net"

// En macOS no hay jailer ni fondo de ranuras: cada máquina lanza su VMM.

type vmmEspera struct {
	pid    int
	sock   string
	enCg   bool
	deThaw bool
}

type vmmsEspera struct{}

func (m *Manager) reponerVMMEsperaLuego()                      { _ = m.vmmEspera }
func (m *Manager) tomarVMMEspera(string, *knet.Net) *vmmEspera { return nil }

func topeRepuestos() int                       { return 0 }
func (m *Manager) repuestoLuego(string)        {}
func (m *Manager) esRepuesto(string, int) bool { return false }
func (m *Manager) descartarRepuesto(string)    {}
func (m *Manager) cerrarRepuestos()            {}

func (m *Manager) barrerJails() {}
