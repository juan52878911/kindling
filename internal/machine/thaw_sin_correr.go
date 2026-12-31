package machine

import (
	"bytes"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"runtime"
)

// Un thaw retira el sello del volcado antes de dejar correr al invitado. Si el
// daemon y el VMM mueren entre las dos cosas, en disco no se distingue de uno
// que sí corrió, y se perdía la memoria de un freeze confirmado. Esta marca lo
// distingue: se pone antes de retirar el sello y se quita justo antes de pedir
// al VMM que corra. Si sigue ahí, el invitado no corrió y el sello puede volver.
//
// Vive en RAM y vale solo para este arranque del host. Tras un corte de luz no se
// sabría si lo que falta es quitarla: ahí el volcado sin sello sigue sin valer.
// Donde no se pueda poner (macOS, un daemon sin root) todo queda como sin ella.

// dirSinCorrer guarda las marcas; vacío, no las hay. Es de root: a un daemon sin
// root, las de otro le darían un error de permisos que no dice nada de sus
// volcados. Variable para los tests.
var dirSinCorrer = func() string {
	if os.Geteuid() != 0 {
		return ""
	}
	return "/run/kindling/thaws"
}()

// cargaEnPausa dice si un thaw puede cargar en pausa y reanudar aparte. En macOS
// se carga siempre con el sello ya retirado.
const cargaEnPausa = runtime.GOOS == "linux"

var errSelloPorDevolver = errors.New("its memory dump is intact")

func rutaSinCorrer(dir string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(dir))
	return filepath.Join(dirSinCorrer, fmt.Sprintf("%s-%x", filepath.Base(dir), h.Sum64()))
}

// marcaSinCorrerDe es lo que dice la marca de un volcado con ese sello.
func marcaSinCorrerDe(sello []byte) ([]byte, error) {
	arranque, err := os.ReadFile(rutaArranque)
	if err != nil {
		return nil, err
	}
	return append(append(bytes.TrimSpace(arranque), '\n'), sello...), nil
}

// retirarSelloSinCorrer es retirarSello con la marca puesta antes. Que no se
// pueda poner no impide el thaw.
func retirarSelloSinCorrer(dir string) error {
	if sello, err := os.ReadFile(filepath.Join(dir, marcaOK)); err == nil && dirSinCorrer != "" {
		if b, err := marcaSinCorrerDe(sello); err == nil && os.MkdirAll(dirSinCorrer, 0o700) == nil {
			_ = os.WriteFile(rutaSinCorrer(dir), b, 0o600)
		}
	}
	return retirarSello(dir)
}

// quitarSinCorrer va justo antes de que el invitado pueda correr: si no se puede
// quitar, no corre.
func quitarSinCorrer(dir string) error {
	if dirSinCorrer == "" {
		return nil
	}
	if err := os.Remove(rutaSinCorrer(dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// selloSinCorrer dice si el volcado de dir perdió su sello en un thaw cuyo
// invitado no llegó a correr.
func selloSinCorrer(dir string) (bool, error) {
	if dirSinCorrer == "" {
		return false, nil
	}
	marca, err := os.ReadFile(rutaSinCorrer(dir))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	sello, err := os.ReadFile(filepath.Join(dir, marcaEnCurso))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	quiero, err := marcaSinCorrerDe(sello)
	return err == nil && bytes.Equal(marca, quiero), err
}

// devolverSinCorrer deja como estaba el volcado de un thaw cortado antes de
// que su invitado corriera, y dice si era el caso.
func devolverSinCorrer(dir string) (bool, error) {
	if dirSinCorrer == "" {
		return false, nil
	}
	if _, err := os.Lstat(rutaSinCorrer(dir)); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	hay := false
	if _, err := os.Lstat(filepath.Join(dir, marcaOK)); errors.Is(err, os.ErrNotExist) {
		if hay, err = selloSinCorrer(dir); err != nil {
			return false, err
		}
		if hay {
			if err := restaurarSello(dir); err != nil {
				return false, err
			}
		}
	}
	return hay, quitarSinCorrer(dir)
}
