//go:build darwin || linux

package engine

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func trySourceLock(path string) (lock sourceLock, busy bool, err error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return sourceLock{}, false, err
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		return sourceLock{}, errors.Is(err, unix.EWOULDBLOCK), err
	}
	return sourceLock{release: func() { _ = file.Close() }, inherited: file}, false, nil
}
