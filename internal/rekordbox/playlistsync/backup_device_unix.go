//go:build unix

package playlistsync

import (
	"io/fs"
	"syscall"
)

func backupFileIdentity(info fs.FileInfo) ([2]uint64, bool) {
	if info == nil {
		return [2]uint64{}, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return [2]uint64{}, false
	}
	return [2]uint64{uint64(stat.Dev), uint64(stat.Ino)}, true
}
