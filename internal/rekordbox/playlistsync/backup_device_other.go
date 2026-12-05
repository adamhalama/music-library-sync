//go:build !unix

package playlistsync

import "io/fs"

func backupFileIdentity(fs.FileInfo) ([2]uint64, bool) {
	return [2]uint64{}, false
}
