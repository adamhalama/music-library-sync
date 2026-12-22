package fileops

import (
	"path/filepath"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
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

// ComparisonKey detects names that collide across case and Unicode forms.
func ComparisonKey(path string) string {
	return norm.NFC.String(cases.Fold().String(norm.NFC.String(path)))
}
