package fileops

import (
	"errors"
	"io/fs"
	"path/filepath"
)

// CanonicalDir returns one absolute name for a directory, whichever relative
// path, symlink or letter case was used to reach it. Missing trailing
// components keep their given spelling.
func CanonicalDir(path string) (string, error) {
	resolved, err := ResolveRecordPath(path)
	if err != nil {
		return "", err
	}
	rest := ""
	for dir := resolved; ; dir = filepath.Dir(dir) {
		stored, err := storedPath(dir)
		if err == nil {
			return filepath.Join(stored, rest), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || dir == filepath.Dir(dir) {
			return "", err
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}
