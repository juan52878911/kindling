//go:build !linux

package machine

import "errors"

// soltarBinarioVMM: solo jailer da a cada VMM su copia del ejecutable.
func soltarBinarioVMM(int) error { return errors.ErrUnsupported }
