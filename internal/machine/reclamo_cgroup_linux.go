package machine

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"
)

// plazoReclamo acota cada escritura en memory.reclaim.
//
// El kernel no vuelve hasta sacar lo pedido o dar varias pasadas sin sacar
// NADA. Con el invitado vivo puede no pasar ni lo uno ni lo otro: trae de
// vuelta lo mismo que sale, y cada pasada avanza un poco. Medido: node, con 14
// MiB en RAM, más de dos minutos dentro de esa escritura, con el cerrojo de la
// máquina cogido y un rm esperándolo. Lo que sale sale en 30 ms; si a los 250
// no ha acabado, lo que queda lo está usando.
const plazoReclamo = 250 * time.Millisecond

// reclamarCgroup escribe en memory.reclaim (Linux 5.19; en uno anterior no
// existe). EINTR: pasó plazoReclamo.
func reclamarCgroup(dir string, bytes int64) error {
	f, err := os.OpenFile(filepath.Join(dir, "memory.reclaim"), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	b := []byte(strconv.FormatInt(bytes, 10))
	// f.Fd() y syscall.Write, no f.Write: os.File repite la llamada al ver el
	// EINTR que aquí es la salida.
	fd := int(f.Fd())
	return conPlazoDeSenal(plazoReclamo, func() error {
		_, err := syscall.Write(fd, b)
		return err
	})
}

// conPlazoDeSenal hace una llamada al sistema que solo una señal corta: pasado
// el plazo, se las manda a su hilo hasta que vuelva. SIGURG es la que el runtime
// de Go usa para lo mismo, y una que llega tarde no le hace nada a nadie.
func conPlazoDeSenal(plazo time.Duration, llamada func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hilo := syscall.Gettid()
	fin, visto := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(visto)
		espera := plazo
		for {
			select {
			case <-fin:
				return
			case <-time.After(espera):
				if err := syscall.Tgkill(os.Getpid(), hilo, syscall.SIGURG); errors.Is(err, syscall.ESRCH) {
					return
				}
				espera = 10 * time.Millisecond
			}
		}
	}()
	err := llamada()
	close(fin)
	<-visto
	return err
}
