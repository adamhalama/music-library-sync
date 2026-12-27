//go:build !windows

package recentlikes

import (
	"os"
	"syscall"
)

func fileLinkCount(info os.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Nlink), true
}
