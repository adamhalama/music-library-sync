//go:build !windows

package recentlikes

import (
	"os"
	"syscall"
)

// private reports whether only the current user can access the entry.
func private(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid() && info.Mode().Perm()&0o077 == 0
}
