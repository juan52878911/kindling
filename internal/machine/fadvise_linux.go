//go:build linux

package machine

import (
	"os"
	"syscall"
	"unsafe"
)

// posixFadvDontNeed le dice al kernel que ya no hace falta un fichero en caché.
const posixFadvDontNeed = 4

// dropCache saca un fichero de la caché de página.
//
// POR QUÉ. Congelar una microVM escribe un fichero de memoria del tamaño de su
// RAM, y el perforado de ceros lo vuelve a leer entero. Al terminar, esos ~150 MB
// se quedan en caché aunque nadie los vaya a tocar hasta que alguien descongele
// esa máquina concreta —que puede no pasar nunca—.
//
// Tras varias decenas de ciclos de congelar y descongelar, el invitado acumula
// gigabytes de caché de snapshots muertos. Es memoria reclamable y el kernel la
// suelta bajo presión, así que no rompe nada; pero desde fuera el hipervisor ve
// una VM "llena" y no puede aprovechar esa RAM para otra cosa.
//
// NO se aplica a los snapshots dorados: ahí la caché es justo lo que hace que N
// instancias compartan páginas, y tirarla saldría carísimo.
//
// Es una sugerencia al kernel, no una orden: si falla, no pasa nada.
func dropCache(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	// fadvise64(fd, offset=0, len=0 -> hasta el final, DONTNEED)
	_, _, _ = syscall.Syscall6(syscall.SYS_FADVISE64,
		f.Fd(), 0, 0, posixFadvDontNeed, 0, 0)
}

// posixFadvWillNeed pide que un tramo se vaya trayendo a la caché.
const posixFadvWillNeed = 3

// lecturaAsincrona: pedirLectura funciona en esta plataforma.
const lecturaAsincrona = true

// pedirLectura pide [off, off+n) de f y no espera a que llegue. n no debe pasar
// de 1 MiB: el kernel recorta lo que excede de una ventana de lectura.
func pedirLectura(f *os.File, off, n int64) {
	_, _, _ = syscall.Syscall6(syscall.SYS_FADVISE64,
		f.Fd(), uintptr(off), uintptr(n), posixFadvWillNeed, 0, 0)
}

// contarEnCache son las páginas de [ini, fin) de f que están en la caché, con
// cachestat(2): no mapea el fichero ni recorre un byte por página, y cuesta de 3
// a 40 veces menos que paginasEnCache. false si el núcleo no la tiene (es de la
// 6.5) o no la deja.
func contarEnCache(f *os.File, ini, fin int64) (int64, bool) {
	const sysCachestat = 451 // el mismo en todas las arquitecturas
	rango := [2]uint64{uint64(ini), uint64(fin - ini)}
	var cuenta struct{ enCache, sucias, escribiendo, salieron, haceNada uint64 }
	_, _, e := syscall.Syscall6(sysCachestat, f.Fd(), uintptr(unsafe.Pointer(&rango)),
		uintptr(unsafe.Pointer(&cuenta)), 0, 0, 0)
	return int64(cuenta.enCache), e == 0
}

// Los modos de fallocate(2) para perforar sin cambiar el tamaño.
const (
	fallocKeepSize  = 0x01
	fallocPunchHole = 0x02
)

// perforarRango devuelve al disco [off, off+n) de f, que lee después como
// ceros (paseUnico). Es lo que hace `fallocate --dig-holes` con cada tirada
// de ceros que encuentra.
var perforarRango = func(f *os.File, off, n int64) error {
	return syscall.Fallocate(int(f.Fd()), fallocPunchHole|fallocKeepSize, off, n)
}

// Los whence de lseek para ficheros dispersos (no están en syscall).
const (
	seekData = 3
	seekHole = 4
)
