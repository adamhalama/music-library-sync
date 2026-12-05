//go:build !unix

package playlistsync

import "io/fs"

func backupDeviceID(fs.FileInfo) (uint64, bool) {
	return 0, false
}

func backupFileIdentity(fs.FileInfo) ([2]uint64, bool) {
	return [2]uint64{}, false
}
