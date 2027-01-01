//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd && !dragonfly

package librarysync

import (
	"fmt"
	"os"
)

func tryLock(*os.File) (bool, error) {
	return false, fmt.Errorf("library file locking is unavailable on this operating system")
}

func openScanLock(string) (*os.File, error) {
	return nil, fmt.Errorf("library file locking is unavailable on this operating system")
}

func unlinkFile(string) error {
	return fmt.Errorf("library file deletion is unavailable on this operating system")
}

func multipleLinks(os.FileInfo) bool { return true }

func fileInode(os.FileInfo) uint64 { return 0 }
