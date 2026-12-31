package machine

import (
	"context"
	"errors"
	"os"

	"github.com/juan52878911/kindling/pkg/api"
)

// En macOS no hay jaula: el VMM vuelca directamente a disco.

const dirVolcadoRAM = ""

type volcadoRAM struct{}

func (m *Manager) abrirVolcadoRAM(*api.Machine) *volcadoRAM {
	_ = &m.ramVolcados // el campo de Manager solo se usa en Linux
	return nil
}

func (*volcadoRAM) recuperar(context.Context, int, int, string, string, string, string) ([]tramo, error) {
	return nil, errors.New("not on macOS")
}

func (*volcadoRAM) abrir(string, int) (*os.File, error) { return nil, errors.New("not on macOS") }

func (*volcadoRAM) cerrar(bool, string) {}

type ramVolcados struct{}

func (m *Manager) retirarVolcadoRAM(string, int) {}
