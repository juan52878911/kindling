//go:build linux

package machine

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

// Las tres operaciones de Btrfs que hace cada instancia (crear su subvolumen,
// ponerle límite y borrarlo) van por ioctl y no por el programa btrfs: lanzar
// un proceso costaba 1,2 ms cada vez, en el camino de run y de thaw.
const (
	btrfsIocSubvolCreate = 0x5000940e // _IOW(0x94, 14, struct btrfs_ioctl_vol_args)
	btrfsIocSnapDestroy  = 0x5000940f // _IOW(0x94, 15, struct btrfs_ioctl_vol_args)
	btrfsIocQgroupLimit  = 0x8030942b // _IOR(0x94, 43, struct btrfs_ioctl_qgroup_limit_args)

	btrfsQgroupMaxRfer = 1 << 0
)

// btrfsVolArgs es struct btrfs_ioctl_vol_args: el nombre del subvolumen dentro
// del directorio sobre el que se llama.
type btrfsVolArgs struct {
	_    int64
	Name [4088]byte
}

// btrfsQgroupLimitArgs es struct btrfs_ioctl_qgroup_limit_args. Con Qgroupid 0
// es el qgroup del subvolumen sobre el que se llama.
type btrfsQgroupLimitArgs struct {
	Qgroupid, Flags, MaxRfer, MaxExcl, RsvRfer, RsvExcl uint64
}

func ioctlEnDir(dir string, req uintptr, arg unsafe.Pointer) error {
	fd, err := syscall.Open(dir, oDirSinEnlaces, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(arg)); e != 0 {
		return e
	}
	return nil
}

func subvolumenBtrfs(d, que string, req uintptr) error {
	var a btrfsVolArgs
	nombre := filepath.Base(d)
	if len(nombre) >= len(a.Name) {
		return fmt.Errorf("btrfs subvolume %s %s: %w", que, d, syscall.ENAMETOOLONG)
	}
	copy(a.Name[:], nombre)
	if err := ioctlEnDir(filepath.Dir(d), req, unsafe.Pointer(&a)); err != nil {
		return fmt.Errorf("btrfs subvolume %s %s: %w", que, d, err)
	}
	return nil
}

func crearSubvolumen(d string) error {
	if err := subvolumenBtrfs(d, "create", btrfsIocSubvolCreate); err != nil {
		return err
	}
	return os.Chmod(d, 0o700)
}

func borrarSubvolumen(d string) error {
	return subvolumenBtrfs(d, "delete", btrfsIocSnapDestroy)
}

// limitarSubvolumen fija cuánto puede referenciar el subvolumen d.
func limitarSubvolumen(d string, bytes int64) error {
	a := btrfsQgroupLimitArgs{Flags: btrfsQgroupMaxRfer, MaxRfer: uint64(bytes)}
	if err := ioctlEnDir(d, btrfsIocQgroupLimit, unsafe.Pointer(&a)); err != nil {
		return fmt.Errorf("btrfs qgroup limit %d %s: %w", bytes, d, err)
	}
	return nil
}
