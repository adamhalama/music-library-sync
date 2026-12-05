package playlistsync

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const maxLiveSymlinkHops = 40

type liveLibraryWalk struct {
	root        string
	rootInfo    fs.FileInfo
	visited     map[[2]uint64]bool
	otherVisits []fs.FileInfo
}

func checkLiveLibrary(dbDir, root string, rootInfo fs.FileInfo, walkEntries bool) error {
	walk := liveLibraryWalk{root: root, rootInfo: rootInfo, visited: make(map[[2]uint64]bool)}
	hops := 0
	path, info, err := walk.resolve(dbDir, &hops, false)
	if err != nil {
		return fmt.Errorf("resolve live Rekordbox directory: %w", err)
	}
	if info == nil || !info.IsDir() {
		return fmt.Errorf("live Rekordbox directory %q is missing or is not a directory", dbDir)
	}
	if resolvedPathsOverlap(root, rootInfo, path, info) {
		return fmt.Errorf("backup root %q overlaps the live Rekordbox directory %q", root, dbDir)
	}
	if walkEntries {
		return walk.readDirectory(path, info)
	}
	return nil
}

func (w *liveLibraryWalk) checkHop(link, path string, info fs.FileInfo, checkRootAncestors bool) error {
	if pathWithin(path, w.root) || hasAncestor(path, w.rootInfo) ||
		(checkRootAncestors && (pathWithin(w.root, path) || hasAncestor(w.root, info))) {
		return fmt.Errorf("backup root %q overlaps the target of live Rekordbox symlink %q at %q", w.root, link, path)
	}
	return nil
}

// resolve preserves .. until the preceding component has been resolved. Each
// Readlink target is checked on its own before any remaining suffix is applied.
// Only links reached from the library walk check for ancestors of the backup root.
func (w *liveLibraryWalk) resolve(path string, hops *int, checkRootAncestors bool) (string, fs.FileInfo, error) {
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", nil, err
		}
		path = cwd + string(filepath.Separator) + path
	}
	volume := filepath.VolumeName(path)
	resolved := volume + string(filepath.Separator)
	parts := strings.FieldsFunc(path[len(volume):], func(r rune) bool {
		return r < 128 && os.IsPathSeparator(uint8(r))
	})
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", nil, err
	}
	for i, part := range parts {
		if !info.IsDir() {
			return "", nil, fmt.Errorf("cannot traverse %q: not a directory", resolved)
		}
		parent := resolved
		resolved = filepath.Join(parent, part)
		child, err := os.Lstat(resolved)
		if os.IsNotExist(err) {
			return filepath.Join(resolved, filepath.Join(parts[i+1:]...)), nil, nil
		}
		if err != nil {
			return "", nil, err
		}
		if child.Mode()&fs.ModeSymlink == 0 {
			info = child
			continue
		}
		resolved, info, err = w.followLink(parent, info, resolved, child, hops, checkRootAncestors)
		if err != nil {
			return "", nil, err
		}
		if info == nil {
			return filepath.Join(resolved, filepath.Join(parts[i+1:]...)), nil, nil
		}
	}
	return resolved, info, nil
}

func (w *liveLibraryWalk) followLink(parent string, parentInfo fs.FileInfo, link string, linkInfo fs.FileInfo, hops *int, checkRootAncestors bool) (string, fs.FileInfo, error) {
	if err := w.checkHop(link, parent, parentInfo, checkRootAncestors); err != nil {
		return "", nil, err
	}
	if err := w.checkHop(link, link, linkInfo, checkRootAncestors); err != nil {
		return "", nil, err
	}
	(*hops)++
	if *hops > maxLiveSymlinkHops {
		return "", nil, fmt.Errorf("too many hops resolving live Rekordbox symlink %q", link)
	}
	target, err := os.Readlink(link)
	if err != nil {
		return "", nil, err
	}
	if target == "" {
		return "", nil, fmt.Errorf("empty target for live Rekordbox symlink %q", link)
	}
	if !filepath.IsAbs(target) {
		switch {
		case filepath.VolumeName(target) != "":
			return "", nil, fmt.Errorf("cannot resolve drive-relative live Rekordbox symlink %q", link)
		case os.IsPathSeparator(target[0]):
			target = filepath.VolumeName(parent) + target
		default:
			target = parent + string(filepath.Separator) + target
		}
	}
	cleanTarget := filepath.Clean(target)
	if pathWithin(cleanTarget, w.root) || (checkRootAncestors && pathWithin(w.root, cleanTarget)) {
		return "", nil, fmt.Errorf("backup root %q overlaps the target of live Rekordbox symlink %q at %q", w.root, link, target)
	}
	path, info, err := w.resolve(target, hops, checkRootAncestors)
	if err != nil {
		return "", nil, err
	}
	if err := w.checkHop(link, path, info, checkRootAncestors); err != nil {
		return "", nil, err
	}
	return path, info, nil
}

func (w *liveLibraryWalk) readDirectory(path string, info fs.FileInfo) error {
	if id, ok := backupFileIdentity(info); ok {
		if w.visited[id] {
			return nil
		}
		w.visited[id] = true
	} else {
		for _, seen := range w.otherVisits {
			if os.SameFile(info, seen) {
				return nil
			}
		}
		w.otherVisits = append(w.otherVisits, info)
	}
	children, err := os.ReadDir(path)
	if err != nil {
		return fmt.Errorf("read live Rekordbox directory: %w", err)
	}
	for _, entry := range children {
		child := filepath.Join(path, entry.Name())
		childInfo, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect live Rekordbox entry: %w", err)
		}
		if childInfo.Mode()&fs.ModeSymlink != 0 {
			hops := 0
			child, childInfo, err = w.followLink(path, info, child, childInfo, &hops, true)
			if err != nil {
				return err
			}
		}
		if childInfo != nil && childInfo.IsDir() {
			if err := w.readDirectory(child, childInfo); err != nil {
				return err
			}
		}
	}
	return nil
}
