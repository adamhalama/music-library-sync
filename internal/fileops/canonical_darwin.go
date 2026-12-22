//go:build darwin

package fileops

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// storedPath asks the volume for an existing path's own spelling. The usual Mac
// volume also opens it under names that differ in case or normalization.
func storedPath(path string) (string, error) {
	fd, err := unix.Open(path, unix.O_EVTONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer unix.Close(fd)
	buf := make([]byte, 1024) // MAXPATHLEN, required by F_GETPATH.
	if _, _, errno := unix.Syscall(unix.SYS_FCNTL, uintptr(fd), unix.F_GETPATH, uintptr(unsafe.Pointer(&buf[0]))); errno != 0 {
		return "", &os.PathError{Op: "read stored name", Path: path, Err: errno}
	}
	return unix.ByteSliceToString(buf), nil
}
