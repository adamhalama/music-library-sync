//go:build !unix

package playlistsync

import (
	"context"
	"errors"
	"io/fs"
)

type backupRemovalDir struct{}
type backupRemovalEntry struct{}

var errBackupRemovalUnsupported = errors.New("safe backup removal is unavailable on this platform")

func openBackupRemovalRoot(string, BackupRetentionPaths) (*backupRemovalDir, error) {
	return nil, errBackupRemovalUnsupported
}

func (*backupRemovalDir) close() {}

func (*backupRemovalDir) inspect(context.Context, string, fs.FileInfo) (backupRemovalEntry, error) {
	return backupRemovalEntry{}, errBackupRemovalUnsupported
}

func (*backupRemovalDir) remove(context.Context, backupRemovalEntry, *backupBytes) error {
	return errBackupRemovalUnsupported
}
