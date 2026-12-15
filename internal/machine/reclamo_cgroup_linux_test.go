package machine

import (
	"errors"
	"syscall"
	"testing"
	"time"
)

// Una llamada que no vuelve sola se corta al pasar el plazo, y una que acaba
// antes devuelve lo suyo.
func TestConPlazoDeSenal(t *testing.T) {
	t0 := time.Now()
	err := conPlazoDeSenal(50*time.Millisecond, func() error {
		// select sin descriptores: solo lo acaba su tiempo o una señal.
		_, err := syscall.Select(0, nil, nil, nil, &syscall.Timeval{Sec: 20})
		return err
	})
	if d := time.Since(t0); !errors.Is(err, syscall.EINTR) || d < 40*time.Millisecond || d > 5*time.Second {
		t.Fatalf("err %v a los %v, quería EINTR a los 50 ms", err, d)
	}
	if err := conPlazoDeSenal(time.Minute, func() error { return syscall.EAGAIN }); !errors.Is(err, syscall.EAGAIN) {
		t.Fatalf("err %v, quería EAGAIN", err)
	}
}
