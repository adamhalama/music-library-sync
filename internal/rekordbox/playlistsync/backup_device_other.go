//go:build !unix

package playlistsync

import "io/fs"

func backupDeviceID(fs.FileInfo) (uint64, bool) {
	return 0, false
}
