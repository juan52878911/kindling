package machine

import knet "github.com/juan52878911/kindling/internal/net"

// En macOS no hay jailer ni fondo de ranuras: cada máquina lanza su VMM.

type vmmEspera struct {
	pid  int
	sock string
	enCg bool
}

type vmmsEspera struct{}

func (m *Manager) reponerVMMEspera()                           { _ = m.vmmEspera }
func (m *Manager) tomarVMMEspera(string, *knet.Net) *vmmEspera { return nil }
func (m *Manager) descartarVMMEspera(string)                   {}

func (m *Manager) barrerJails() {}
