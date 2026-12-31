package machine

import "os"

// dropCache no hace nada en macOS: no hay POSIX_FADV_DONTNEED, y la caché
// unificada suelta las páginas limpias bajo presión. precargar sí corre aquí
// (precarga.go).
func dropCache(path string) {}

// perforarRango es nil en macOS: el mem.file de kling-vz/kling-hv no es un
// volcado crudo de la RAM con páginas a cero (perforarHuecos tampoco hace
// nada), y paseUnico se queda en digest.Tree.
var perforarRango func(f *os.File, off, n int64) error

// lecturaAsincrona: en macOS no se pide nada por adelantado sin esperar.
const lecturaAsincrona = false

func pedirLectura(*os.File, int64, int64) {}

// contarEnCache no existe en macOS: decide paginasEnCache.
func contarEnCache(*os.File, int64, int64) (int64, bool) { return 0, false }
