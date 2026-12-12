package engine

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func trySourceLock(path string) (lock sourceLock, busy bool, err error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return sourceLock{}, false, err
	}
	var offset windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &offset); err != nil {
		_ = file.Close()
		return sourceLock{}, errors.Is(err, windows.ERROR_LOCK_VIOLATION), err
	}
	return sourceLock{release: func() { _ = file.Close() }}, false, nil
}
