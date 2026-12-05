package engine

import (
	"context"
	"os"
	"os/exec"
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
