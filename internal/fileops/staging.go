package fileops

import (
	"path/filepath"
	"strings"
)

// IsStagingDirName identifies private udl directories that library scans skip.
func IsStagingDirName(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), ".udl-")
}

func IsInStagingDir(path string) bool {
	for dir := filepath.Dir(filepath.Clean(path)); ; dir = filepath.Dir(dir) {
		if IsStagingDirName(filepath.Base(dir)) {
			return true
		}
		if dir == filepath.Dir(dir) {
			return false
		}
	}
}
