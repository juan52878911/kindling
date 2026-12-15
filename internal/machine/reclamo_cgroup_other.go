//go:build !linux

package machine

import "os"

// reclamarCgroup: aquí no hay cgroups.
func reclamarCgroup(string, int64) error { return os.ErrNotExist }
