//go:build !darwin

package fileops

import "os"

func storedPath(path string) (string, error) {
	_, err := os.Lstat(path)
	return path, err
}
