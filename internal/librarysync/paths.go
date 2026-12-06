package librarysync

import (
	"fmt"
	"path/filepath"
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

func containsPath(folder, path string) bool {
	folder, path = comparisonKey(folder), comparisonKey(path)
	return folder == "." || path == folder || strings.HasPrefix(path, folder+"/")
}

func hiddenPath(path string) bool {
	for _, part := range strings.Split(comparisonKey(path), "/") {
		if strings.HasPrefix(part, ".udl-") || part == ".stversions" {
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
		if part == ".stfolder" || part == ".stignore" || part == ".ds_store" || strings.HasPrefix(part, "._") {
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
