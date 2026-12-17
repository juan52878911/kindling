package net

import (
	"encoding/binary"
	"errors"
	"fmt"
	"syscall"
	"time"
)

// socketNL es un socket netlink de pregunta y respuesta. Se queda en el netns
// del hilo que lo abre.
type socketNL struct {
	fd  int
	seq uint32
}

func abrirNL(proto int) (*socketNL, error) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, proto)
	if err != nil {
		return nil, err
	}
	// Un plazo: el kernel contesta en microsegundos, pero un montaje no puede
	// quedarse colgado aquí.
	tv := syscall.NsecToTimeval(int64(2 * time.Second))
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &tv)
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		_ = syscall.Close(fd)
		return nil, err
	}
	return &socketNL{fd: fd}, nil
}

func (s *socketNL) cerrar() { _ = syscall.Close(s.fd) }

// pedir manda un mensaje y lee hasta su ACK (o el final de un volcado). cada
// recibe los mensajes de datos, si los hay; sus bytes no valen después.
func (s *socketNL) pedir(tipo, flags uint16, cuerpo []byte, cada func(m *syscall.NetlinkMessage) error) error {
	s.seq++
	m := make([]byte, nlmsgHdrLen, nlmsgHdrLen+len(cuerpo))
	binary.NativeEndian.PutUint32(m[0:], uint32(nlmsgHdrLen+len(cuerpo)))
	binary.NativeEndian.PutUint16(m[4:], tipo)
	binary.NativeEndian.PutUint16(m[6:], nlmFRequest|nlmFAck|flags)
	binary.NativeEndian.PutUint32(m[8:], s.seq)
	if err := syscall.Sendto(s.fd, append(m, cuerpo...), 0, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return err
	}
	tam := 8 << 10
	if flags&syscall.NLM_F_DUMP == syscall.NLM_F_DUMP {
		tam = 32 << 10
	}
	buf := make([]byte, tam)
	var aMedias error
	for {
		n, _, err := syscall.Recvfrom(s.fd, buf, 0)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("netlink: empty answer")
		}
		msgs, err := syscall.ParseNetlinkMessage(buf[:n])
		if err != nil {
			return err
		}
		for i := range msgs {
			r := &msgs[i]
			if r.Header.Seq != s.seq {
				continue // la respuesta tardía de una petición anterior
			}
			if r.Header.Flags&nlmFDumpIntr != 0 {
				aMedias = errVolcadoIntr
			}
			switch r.Header.Type {
			case syscall.NLMSG_DONE:
				// Un volcado que el kernel dejó a medias lo dice aquí.
				if err := errnoNL(r.Data); err != nil && len(r.Data) >= 4 {
					return err
				}
				return aMedias
			case syscall.NLMSG_ERROR:
				return errnoNL(r.Data)
			}
			if cada != nil {
				if err := cada(r); err != nil {
					return err
				}
			}
		}
	}
}

var errVolcadoIntr = errors.New("netlink: the table changed during the dump")

// errnoNL es el error de un NLMSG_ERROR o un NLMSG_DONE.
func errnoNL(b []byte) error {
	if len(b) < 4 {
		return errors.New("netlink: short error message")
	}
	if e := -int32(binary.NativeEndian.Uint32(b)); e != 0 {
		return syscall.Errno(e)
	}
	return nil
}

// atributo es un atributo netlink con su relleno a 4 bytes.
func atributo(tipo uint16, partes ...[]byte) []byte {
	b := make([]byte, 4, 32)
	for _, p := range partes {
		b = append(b, p...)
	}
	binary.NativeEndian.PutUint16(b[0:], uint16(len(b)))
	binary.NativeEndian.PutUint16(b[2:], tipo)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

// buscarAtributo devuelve el atributo tipo de una lista: entero (con su
// cabecera y su relleno, para copiarlo tal cual en otro mensaje) y su valor.
func buscarAtributo(b []byte, tipo uint16) (entero, valor []byte) {
	for len(b) >= 4 {
		l := int(binary.NativeEndian.Uint16(b))
		if l < 4 || l > len(b) {
			return nil, nil
		}
		fin := min((l+3)&^3, len(b))
		if binary.NativeEndian.Uint16(b[2:])&^uint16(nlaFNested|nlaFNetByteorder) == tipo {
			return b[:fin], b[4:l]
		}
		b = b[fin:]
	}
	return nil, nil
}

func errPaso(paso string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", paso, err)
}
