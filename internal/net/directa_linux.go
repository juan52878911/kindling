package net

import (
	"encoding/binary"
	"errors"
	"fmt"
	stdnet "net"
	"os"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

// LA RED DE UNA MÁQUINA SIN PROCESOS.
//
// Montar y desmontar un netns lanzaba ocho procesos (cinco `ip`, un `sysctl`
// y dos `conntrack`): unos 25 ms de CPU por máquina, casi todo en arrancar
// cada uno y en los volcados que hacen. Aquí se piden las mismas cosas al
// kernel por netlink, ioctl y /proc/sys. Si algo falla, quien llama repite el
// paso con los comandos de siempre (ver redDirecta).

var operacionesDelSistema = operacionesRed{
	montarEnlace:    montarEnlaceDirecto,
	sysctls:         sysctlsDirecto,
	borrarNetns:     borrarNetnsDirecto,
	borrarEnlace:    borrarEnlaceDirecto,
	borrarConntrack: borrarConntrackDirecto,
	generacionNft:   generacionNftDirecta,
}

const (
	iflaAddress  = 1
	iflaIfname   = 3
	iflaLinkinfo = 18
	iflaNetNsFd  = 28
	iflaExtMask  = 29
	iflaInfoKind = 1
	iflaInfoData = 2
	vethInfoPeer = 1

	rtextSinEstadisticas = 8 // RTEXT_FILTER_SKIP_STATS

	tunSetIff     = 0x400454ca
	tunSetPersist = 0x400454cb
	tunSetOwner   = 0x400454cc
	iffTapSinPI   = 0x0002 | 0x1000 // IFF_TAP | IFF_NO_PI
)

const crear = syscall.NLM_F_CREATE | syscall.NLM_F_EXCL

func cstr(s string) []byte { return append([]byte(s), 0) }

func u32(v uint32) []byte { return binary.NativeEndian.AppendUint32(nil, v) }

// ifinfo es un ifinfomsg: índice, flags y qué flags cambian.
func ifinfo(indice int32, flags uint32) []byte {
	b := make([]byte, 16)
	binary.NativeEndian.PutUint32(b[4:], uint32(indice))
	binary.NativeEndian.PutUint32(b[8:], flags)
	binary.NativeEndian.PutUint32(b[12:], flags)
	return b
}

func (s *socketNL) indice(ifname string) (int32, error) {
	var idx int32
	cuerpo := append(ifinfo(0, 0), atributo(iflaIfname, cstr(ifname))...)
	cuerpo = append(cuerpo, atributo(iflaExtMask, u32(rtextSinEstadisticas))...)
	err := s.pedir(syscall.RTM_GETLINK, 0, cuerpo, func(m *syscall.NetlinkMessage) error {
		if m.Header.Type == syscall.RTM_NEWLINK && len(m.Data) >= 16 {
			idx = int32(binary.NativeEndian.Uint32(m.Data[4:]))
		}
		return nil
	})
	if err == nil && idx == 0 {
		err = errors.New("no such interface")
	}
	return idx, errPaso("looking up "+ifname, err)
}

// direccion30 es `ip addr add ip/30 dev indice`.
func (s *socketNL) direccion30(indice int32, ip string) error {
	v4 := stdnet.ParseIP(ip).To4()
	if v4 == nil {
		return fmt.Errorf("%q is not IPv4", ip)
	}
	cuerpo := []byte{syscall.AF_INET, 30, 0, 0}
	cuerpo = append(cuerpo, u32(uint32(indice))...)
	cuerpo = append(cuerpo, atributo(syscall.IFA_LOCAL, v4)...)
	cuerpo = append(cuerpo, atributo(syscall.IFA_ADDRESS, v4)...)
	return errPaso("adding "+ip+"/30", s.pedir(syscall.RTM_NEWADDR, crear, cuerpo, nil))
}

// arriba es `ip link set indice [address mac] up`.
func (s *socketNL) arriba(indice int32, mac stdnet.HardwareAddr) error {
	if mac != nil {
		cuerpo := append(ifinfo(indice, 0), atributo(iflaAddress, mac)...)
		if err := s.pedir(syscall.RTM_NEWLINK, 0, cuerpo, nil); err != nil {
			return errPaso("setting the MAC", err)
		}
	}
	return errPaso("bringing the link up", s.pedir(syscall.RTM_NEWLINK, 0, ifinfo(indice, syscall.IFF_UP), nil))
}

func (s *socketNL) rutaDefecto(via string) error {
	gw := stdnet.ParseIP(via).To4()
	if gw == nil {
		return fmt.Errorf("%q is not IPv4", via)
	}
	cuerpo := []byte{syscall.AF_INET, 0, 0, 0, syscall.RT_TABLE_MAIN, syscall.RTPROT_BOOT,
		syscall.RT_SCOPE_UNIVERSE, syscall.RTN_UNICAST, 0, 0, 0, 0}
	cuerpo = append(cuerpo, atributo(syscall.RTA_GATEWAY, gw)...)
	return errPaso("adding the default route", s.pedir(syscall.RTM_NEWROUTE, crear, cuerpo, nil))
}

// crearVeth crea host en el netns del socket y su par ns ya dentro del netns
// nsfd: crearlo fuera y moverlo espera un periodo de gracia de RCU.
func (s *socketNL) crearVeth(host, ns string, nsfd int) error {
	par := atributo(vethInfoPeer, ifinfo(0, 0), atributo(iflaIfname, cstr(ns)), atributo(iflaNetNsFd, u32(uint32(nsfd))))
	cuerpo := append(ifinfo(0, 0), atributo(iflaIfname, cstr(host))...)
	cuerpo = append(cuerpo, atributo(iflaLinkinfo,
		atributo(iflaInfoKind, cstr("veth")), atributo(iflaInfoData, par))...)
	return errPaso("creating the veth pair", s.pedir(syscall.RTM_NEWLINK, crear, cuerpo, nil))
}

// crearTap crea un tap persistente en el netns del hilo, a nombre de owner.
func crearTap(nombre string, owner int) error {
	fd, err := syscall.Open("/dev/net/tun", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	var ifr [40]byte // struct ifreq: nombre (16) y flags
	copy(ifr[:15], nombre)
	binary.NativeEndian.PutUint16(ifr[16:], iffTapSinPI)
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), tunSetIff, uintptr(unsafe.Pointer(&ifr))); e != 0 {
		return fmt.Errorf("TUNSETIFF: %w", e)
	}
	if owner > 0 {
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), tunSetOwner, uintptr(owner)); e != 0 {
			return fmt.Errorf("TUNSETOWNER: %w", e)
		}
	}
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), tunSetPersist, 1); e != 0 {
		return fmt.Errorf("TUNSETPERSIST: %w", e)
	}
	return nil
}

// enNetnsNuevo ejecuta f en un hilo que estrena netns, con nombre ns como lo
// deja `ip netns add`. Como en enHiloDeNetns, un hilo que no puede volver al
// netns del host no se devuelve a Go.
func enNetnsNuevo(ns string, f func(nsfd int) error) error {
	c := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		c <- func() (err error) {
			orig, err := opsNetns.abrir("/proc/thread-self/ns/net")
			if err != nil {
				runtime.UnlockOSThread()
				return err
			}
			defer opsNetns.cerrar(orig)
			if err := syscall.Unshare(syscall.CLONE_NEWNET); err != nil {
				runtime.UnlockOSThread()
				return errPaso("unshare", err)
			}
			defer func() {
				if e := opsNetns.setns(orig); e != nil {
					hilosPerdidos.Add(1)
					err = errors.Join(err, fmt.Errorf("returning the thread from the new netns %s: %w", ns, e))
					return
				}
				runtime.UnlockOSThread()
			}()
			return nombrarNetns(ns, f)
		}()
	}()
	return <-c
}

// nombrarNetns deja el netns del hilo en dirNetns/ns y llama a f.
func nombrarNetns(ns string, f func(nsfd int) error) error {
	ruta := dirNetns + ns
	fd, err := syscall.Open(ruta, syscall.O_RDONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_CLOEXEC, 0)
	if err != nil {
		return errPaso("creating "+ruta, err)
	}
	_ = syscall.Close(fd)
	if err := syscall.Mount("/proc/thread-self/ns/net", ruta, "none", syscall.MS_BIND, ""); err != nil {
		_ = os.Remove(ruta)
		return errPaso("mounting "+ruta, err)
	}
	nsfd, err := opsNetns.abrir(ruta)
	if err != nil {
		return err
	}
	defer opsNetns.cerrar(nsfd)
	return f(nsfd)
}

// montarEnlaceDirecto deja lo mismo que `ip netns add` y los dos `ip -batch`
// de montarBase. Si falla a medias, lo que haya lo quita quien llama.
func montarEnlaceDirecto(n *Net, owner int) error {
	mac, err := stdnet.ParseMAC(TapMAC)
	if err != nil {
		return err
	}
	host, err := abrirNL(syscall.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer host.cerrar()
	return enNetnsNuevo(n.NS, func(nsfd int) error {
		dentro, err := abrirNL(syscall.NETLINK_ROUTE)
		if err != nil {
			return err
		}
		defer dentro.cerrar()
		if err := host.crearVeth(n.HostIf, n.NSIf, nsfd); err != nil {
			return err
		}
		if err := crearTap(TapName, owner); err != nil {
			return errPaso("creating "+TapName, err)
		}
		for _, l := range []struct {
			s          *socketNL
			nombre, ip string
			mac        stdnet.HardwareAddr
		}{
			{host, n.HostIf, n.HostIP, nil},
			{dentro, n.NSIf, n.NSIP, nil},
			{dentro, "lo", "", nil},
			{dentro, TapName, GuestGW, mac},
		} {
			idx, err := l.s.indice(l.nombre)
			if err != nil {
				return err
			}
			if l.ip != "" {
				if err := l.s.direccion30(idx, l.ip); err != nil {
					return errPaso(l.nombre, err)
				}
			}
			if err := l.s.arriba(idx, l.mac); err != nil {
				return errPaso(l.nombre, err)
			}
		}
		return dentro.rutaDefecto(n.HostIP)
	})
}

// sysctlsDirecto escribe cada "clave=valor" en el /proc/sys del netns ns.
// /proc/sys/net es el del netns del hilo que lo abre.
func sysctlsDirecto(ns string, claves []string) error {
	_, err := enHiloDeNetns(ns, func() error {
		for _, kv := range claves {
			k, v, _ := strings.Cut(kv, "=")
			if err := escribirSysctl("/proc/sys/"+strings.ReplaceAll(k, ".", "/"), v); err != nil {
				return err
			}
		}
		return nil
	})
	return err
}

func escribirSysctl(ruta, valor string) error {
	f, err := os.OpenFile(ruta, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(valor)
	return errors.Join(err, f.Close())
}

// borrarNetnsDirecto es `ip netns del`.
func borrarNetnsDirecto(ns string) error {
	ruta := dirNetns + ns
	// EINVAL: el fichero está pero no es un montaje (una creación a medias).
	if err := syscall.Unmount(ruta, syscall.MNT_DETACH); err != nil && !errors.Is(err, syscall.EINVAL) {
		return errPaso("unmounting "+ruta, err)
	}
	return os.Remove(ruta)
}

// borrarEnlaceDirecto es `ip link del`. Que ya no esté no es un fallo.
func borrarEnlaceDirecto(ifname string) error {
	s, err := abrirNL(syscall.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer s.cerrar()
	cuerpo := append(ifinfo(0, 0), atributo(iflaIfname, cstr(ifname))...)
	if err := s.pedir(syscall.RTM_DELLINK, 0, cuerpo, nil); err != nil && !errors.Is(err, syscall.ENODEV) {
		return errPaso("deleting "+ifname, err)
	}
	return nil
}

const (
	ctNuevo = 1 << 8 // NFNL_SUBSYS_CTNETLINK
	ctGet   = ctNuevo | 1
	ctDel   = ctNuevo | 2

	ctaTupleOrig = 1
	ctaTupleIP   = 1
	ctaIPv4Src   = 1
	ctaIPv4Dst   = 2
	ctaID        = 12
	ctaZone      = 18

	nftGetGen = 10<<8 | 16
	nftaGenID = 1
)

// borrarConntrackDirecto borra del conntrack del host los flujos del rango de
// los enlaces cuyo origen o destino (del sentido original) elija cae. Un solo
// volcado para todos: en el kernel recorrer la tabla cuesta lo mismo esté
// vacía o llena (unos 5 ms con el tamaño por defecto), y `conntrack -D` lo
// hacía dos veces por máquina. cae se consulta con el volcado ya acabado.
func borrarConntrackDirecto(cae func(ip [4]byte) bool) error {
	s, err := abrirNL(syscall.NETLINK_NETFILTER)
	if err != nil {
		return err
	}
	defer s.cerrar()
	nfgen := []byte{syscall.AF_INET, 0, 0, 0}
	type flujo struct {
		src, dst [4]byte
		cuerpo   []byte
	}
	var flujos []flujo
	err = s.pedir(ctGet, syscall.NLM_F_DUMP, nfgen, func(m *syscall.NetlinkMessage) error {
		if len(m.Data) < 4 {
			return nil
		}
		tupla, valor := buscarAtributo(m.Data[4:], ctaTupleOrig)
		_, ips := buscarAtributo(valor, ctaTupleIP)
		_, src := buscarAtributo(ips, ctaIPv4Src)
		_, dst := buscarAtributo(ips, ctaIPv4Dst)
		if len(src) != 4 || len(dst) != 4 || IndiceDe(src) == 0 && IndiceDe(dst) == 0 {
			return nil
		}
		zona, _ := buscarAtributo(m.Data[4:], ctaZone)
		id, _ := buscarAtributo(m.Data[4:], ctaID)
		cuerpo := append([]byte(nil), nfgen...)
		cuerpo = append(cuerpo, tupla...)
		cuerpo = append(cuerpo, zona...)
		flujos = append(flujos, flujo{[4]byte(src), [4]byte(dst), append(cuerpo, id...)})
		return nil
	})
	if err != nil {
		return errPaso("dumping conntrack", err)
	}
	for _, f := range flujos {
		if !cae(f.src) && !cae(f.dst) {
			continue
		}
		// ENOENT: el flujo caducó entre el volcado y el borrado.
		if err := s.pedir(ctDel, 0, f.cuerpo, nil); err != nil && !errors.Is(err, syscall.ENOENT) {
			return errPaso("deleting a conntrack entry", err)
		}
	}
	return nil
}

// generacionNftDirecta es el número de generación de nftables en el netns del
// host: el kernel lo sube en cada cambio de cualquier regla.
func generacionNftDirecta() (uint32, error) {
	s, err := abrirNL(syscall.NETLINK_NETFILTER)
	if err != nil {
		return 0, err
	}
	defer s.cerrar()
	var gen uint32
	err = s.pedir(nftGetGen, 0, []byte{syscall.AF_UNSPEC, 0, 0, 0}, func(m *syscall.NetlinkMessage) error {
		if len(m.Data) >= 4 {
			if _, v := buscarAtributo(m.Data[4:], nftaGenID); len(v) == 4 {
				gen = binary.BigEndian.Uint32(v)
			}
		}
		return nil
	})
	if err == nil && gen == 0 {
		err = errors.New("nftables gave no generation number")
	}
	return gen, err
}
