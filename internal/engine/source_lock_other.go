//go:build !darwin && !linux && !windows

package engine

import (
	"errors"
	"os"
)

func trySourceLock(path string) (lock sourceLock, busy bool, err error) {
	marker := path + ".exclusive"
	file, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return sourceLock{}, errors.Is(err, os.ErrExist), err
	}
	return sourceLock{release: func() {
		_ = file.Close()
		_ = os.Remove(marker)
	}}, false, nil
}
