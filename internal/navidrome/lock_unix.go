//go:build darwin || linux

package navidrome

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
)

func lock(dir *os.File) error {
	if unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return errors.New("cannot lock backup directory (another export may be running)")
	}
	return nil
}
