package playlistsync

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jaa/update-downloads/internal/fileops"
)

// SnapshotOutputPath resolves symlinked parents and keeps writes outside the
// selected library and known live libraries, including aliases on macOS.
func SnapshotOutputPath(path, dbDir string) (string, error) {
	parent, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	parent, err = fileops.ResolveSymlinks(parent)
	if err != nil {
		return "", err
	}
	libraries, err := liveRekordboxLibraries()
	if err != nil {
		return "", err
	}
	for _, entry := range []string{dbDir, filepath.Join(dbDir, "master.db"), filepath.Join(dbDir, "share")} {
		resolved, err := filepath.EvalSymlinks(entry)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if filepath.Base(entry) == "master.db" {
			resolved = filepath.Dir(resolved)
		}
		libraries = append(libraries, liveRekordboxLibrary{dir: resolved})
	}
	for _, library := range libraries {
		root, err := filepath.Abs(library.dir)
		if err != nil {
			return "", err
		}
		rel, err := filepath.Rel(root, parent)
		if err != nil {
			return "", err
		}
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("snapshot output must be outside the Rekordbox library %s", root)
		}
		rootInfo, err := os.Stat(root)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		for ancestor := parent; ; ancestor = filepath.Dir(ancestor) {
			info, err := os.Stat(ancestor)
			if err != nil && !os.IsNotExist(err) {
				return "", err
			}
			if err == nil && os.SameFile(info, rootInfo) {
				return "", fmt.Errorf("snapshot output must be outside the Rekordbox library %s", root)
			}
			if filepath.Dir(ancestor) == ancestor {
				break
			}
		}
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}
