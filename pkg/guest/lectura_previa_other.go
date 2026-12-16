//go:build !linux

package guest

import "os"

func tramosEnCache(*os.File, int64) []tramoFichero { return nil }

func leerPorAdelantado(*os.File, tramoFichero) {}
