//go:build unix

package playlistsync

import (
	"io/fs"
	"syscall"
)

func backupDeviceID(info fs.FileInfo) (uint64, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return 0, false
	}
	return uint64(stat.Dev), true
}
