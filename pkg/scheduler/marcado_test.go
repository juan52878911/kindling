package scheduler

import (
	"errors"
	"net"
	"syscall"
	"testing"
	"time"
)

// La comprobación de vida cierra con RST: con un cierre normal, cada petición
// de sesión deja un TIME_WAIT y se acaban los puertos efímeros del host.
func TestAliveAddrNoDejaTimeWait(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	fin := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			fin <- err
			return
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, err = c.Read(make([]byte, 1))
		fin <- err
	}()
	if !AliveAddr(ln.Addr().String()) {
		t.Fatal("el servidor escucha y se dio por muerto")
	}
	// ECONNABORTED: el RST llegó antes que el Accept.
	if err := <-fin; !errors.Is(err, syscall.ECONNRESET) && !errors.Is(err, syscall.ECONNABORTED) {
		t.Fatalf("la conexión acabó con %v; se quería un RST", err)
	}
}
