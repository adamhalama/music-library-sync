package fileops

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ResolveSymlinks also resolves the existing parents of a missing path.
func ResolveSymlinks(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return resolved, err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path, nil
	}
	resolvedParent, err := ResolveSymlinks(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolvedParent, filepath.Base(path)), nil
}

// ResolveRecordPath follows dangling links too. The downloader lock and the
// library guard must agree on the destination before the first append.
func ResolveRecordPath(name string) (string, error) {
	name, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	for i := 0; i < 255; i++ {
		resolved, err := ResolveSymlinks(name)
		if err != nil {
			return "", err
		}
		// A missing component can be below a dangling directory symlink.
		part := resolved
		for {
			info, err := os.Lstat(part)
			if os.IsNotExist(err) && filepath.Dir(part) != part {
				part = filepath.Dir(part)
				continue
			}
			if err != nil {
				return "", err
			}
			if info.Mode()&os.ModeSymlink == 0 {
				return resolved, nil
			}
			target, err := os.Readlink(part)
			if err != nil {
				return "", err
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(part), target)
			}
			suffix, err := filepath.Rel(part, resolved)
			if err != nil {
				return "", err
			}
			name = filepath.Join(target, suffix)
			break
		}
	}
	return "", fmt.Errorf("too many symlinks in record path %q", name)
}
