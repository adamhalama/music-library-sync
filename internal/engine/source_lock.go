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

// InheritSourceLock passes a lock carried by ctx to a writing subprocess.
func InheritSourceLock(ctx context.Context, cmd *exec.Cmd) {
	if file, ok := ctx.Value(sourceLockContextKey{}).(*os.File); ok {
		// If udl is killed, the subprocess can still be writing. Keep the
		// flock until it also closes its descriptor.
		cmd.ExtraFiles = append(cmd.ExtraFiles, file)
	}
}

// TryLockSourceState shares the downloader's nonblocking source lock with
// receiver-local record updates. Call release only on success.
func TryLockSourceState(statePath string) (release func(), busy bool, err error) {
	_, release, busy, err = LockSourceState(context.Background(), statePath)
	return release, busy, err
}

// LockSourceState is TryLockSourceState for a caller whose subprocess writes.
// Pass the returned context only to that subprocess's launcher.
func LockSourceState(ctx context.Context, statePath string) (locked context.Context, release func(), busy bool, err error) {
	resolved, err := fileops.ResolveRecordPath(statePath)
	if err != nil {
		return ctx, nil, false, err
	}
	lock, busy, err := trySourceLock(resolved + ".lock")
	if lock.inherited != nil {
		ctx = context.WithValue(ctx, sourceLockContextKey{}, lock.inherited)
	}
	return ctx, lock.release, busy, err
}
