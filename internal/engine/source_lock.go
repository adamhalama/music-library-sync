package engine

import (
	"context"
	"os"
	"os/exec"

	"github.com/jaa/update-downloads/internal/fileops"
)

type sourceLock struct {
	release   func()
	inherited *os.File
}

type sourceLockContextKey struct{}

func inheritSourceLock(ctx context.Context, cmd *exec.Cmd) {
	if file, ok := ctx.Value(sourceLockContextKey{}).(*os.File); ok {
		// If udl is killed, scdl can still be writing the live sync state.
		// Keep the flock until the subprocess also closes its descriptor.
		cmd.ExtraFiles = append(cmd.ExtraFiles, file)
	}
}

// TryLockSourceState shares the downloader's nonblocking source lock with
// receiver-local record updates. Call release only on success.
func TryLockSourceState(statePath string) (release func(), busy bool, err error) {
	resolved, err := fileops.ResolveRecordPath(statePath)
	if err != nil {
		return nil, false, err
	}
	lock, busy, err := trySourceLock(resolved + ".lock")
	return lock.release, busy, err
}
