package librarysync

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jaa/update-downloads/internal/fileops"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

func validRelative(path string) bool {
	if path == "." {
		return true
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsRune(part, 0) {
			return false
		}
	}
	return !filepath.IsAbs(filepath.FromSlash(path))
}

// RelativePath resolves existing parents, preserving the last component so
// operations can refuse a symlink at the file itself.
func RelativePath(root, path string) (string, error) {
	if !filepath.IsAbs(root) || !filepath.IsAbs(path) {
		return "", fmt.Errorf("library root and file path must be absolute")
	}
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".." {
			return "", fmt.Errorf("parent traversal is not allowed in %q", path)
		}
		if strings.ContainsRune(part, 0) {
			return "", fmt.Errorf("invalid file path %q", path)
		}
	}
	configuredRoot := filepath.Clean(root)
	root, err := fileops.ResolveSymlinks(configuredRoot)
	if err != nil {
		return "", err
	}
	path = filepath.Clean(path)
	lexical := func(base string) bool {
		rel, err := filepath.Rel(base, path)
		return err == nil && validRelative(filepath.ToSlash(rel))
	}
	if !lexical(configuredRoot) && !lexical(root) {
		return "", fmt.Errorf("path %q is outside library root %q", path, configuredRoot)
	}
	if path == configuredRoot || path == root {
		return ".", nil
	}
	parent, err := fileops.ResolveSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, filepath.Join(parent, filepath.Base(path)))
	if err != nil || !validRelative(filepath.ToSlash(relative)) {
		return "", fmt.Errorf("path %q is outside library root %q", path, root)
	}
	return filepath.ToSlash(relative), nil
}

func PeerPath(root, relative string) (string, error) {
	if !filepath.IsAbs(root) || !validRelative(relative) {
		return "", fmt.Errorf("invalid library-relative path %q", relative)
	}
	return filepath.Join(root, filepath.FromSlash(relative)), nil
}

func comparisonKey(path string) string {
	return norm.NFC.String(cases.Fold().String(norm.NFC.String(path)))
}

// sourceRelativePath checks resolved paths, including root aliases on
// case- or normalization-insensitive filesystems. The target may be missing.
func sourceRelativePath(root, target string) (string, error) {
	if rel, err := filepath.Rel(root, target); err == nil && validRelative(filepath.ToSlash(rel)) {
		return filepath.ToSlash(rel), nil
	}
	rootInfo, err := os.Stat(root)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for ancestor := target; ; ancestor = filepath.Dir(ancestor) {
		info, err := os.Stat(ancestor)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if err == nil && os.SameFile(rootInfo, info) {
			rel, err := filepath.Rel(ancestor, target)
			return filepath.ToSlash(rel), err
		}
		if ancestor == filepath.Dir(ancestor) {
			return "", nil
		}
	}
}

func appendPathSpelling(root, relative string) (string, error) {
	parts := strings.Split(relative, "/")
	parent := root
	for i, name := range parts {
		entries, err := os.ReadDir(parent)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return "", err
		}
		requested := filepath.Join(parent, name)
		if slices.ContainsFunc(entries, func(entry os.DirEntry) bool { return entry.Name() == name }) {
			parent = requested
			continue
		}
		var match os.DirEntry
		key := comparisonKey(name)
		for _, entry := range entries {
			if comparisonKey(entry.Name()) == key {
				if match != nil {
					return "", fmt.Errorf("ambiguous on-disk spelling for %q", requested)
				}
				match = entry
			}
		}
		info, err := os.Lstat(requested)
		if errors.Is(err, os.ErrNotExist) {
			// Keep the configured spelling for folders yet to be created.
			break
		}
		if err != nil {
			return "", err
		}
		if match == nil {
			return "", fmt.Errorf("cannot map %q to its on-disk spelling", requested)
		}
		candidate, err := match.Info()
		if err != nil {
			return "", err
		}
		if !os.SameFile(info, candidate) {
			return "", fmt.Errorf("cannot map %q to its on-disk spelling", requested)
		}
		parts[i] = match.Name()
		parent = filepath.Join(parent, parts[i])
	}
	return strings.Join(parts, "/"), nil
}

func containsPath(folder, path string) bool {
	folder, path = comparisonKey(folder), comparisonKey(path)
	return folder == "." || path == folder || strings.HasPrefix(path, folder+"/")
}

func hiddenPath(path string) bool {
	for _, part := range strings.Split(comparisonKey(path), "/") {
		if strings.HasPrefix(part, ".udl-") || part == ".stversions" || part == ".stfolder" || part == ".stignore" {
			return true
		}
	}
	return false
}

func ignoredPath(path string) bool {
	if hiddenPath(path) {
		return true
	}
	for _, part := range strings.Split(comparisonKey(path), "/") {
		if part == ".ds_store" || strings.HasPrefix(part, "._") {
			return true
		}
		for _, suffix := range []string{".part", ".partial", ".tmp", ".ytdl"} {
			if strings.HasSuffix(part, suffix) {
				return true
			}
		}
	}
	return false
}
