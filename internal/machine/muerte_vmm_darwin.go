package machine

// esperarSinMemoria espera a que el VMM de id muera: en macOS, su memoria se va
// con el proceso.
func (m *Manager) esperarSinMemoria(_ string, _ int, muerto <-chan struct{}) { <-muerto }
