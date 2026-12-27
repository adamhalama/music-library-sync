package fileops

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCanonicalDirGivesEveryAliasOneName(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if root, err = CanonicalDir(root); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(root, "Library")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"link": real, "dangling": filepath.Join(real, "later")} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(real); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(cwd)
	names := map[string]string{
		".": real, "../Library/": real, real: real, filepath.Join(root, "link"): real,
		filepath.Join(root, "link", "New", "Folder"): filepath.Join(real, "New", "Folder"),
		filepath.Join(root, "dangling"):              filepath.Join(real, "later"),
	}
	if _, err := os.Stat(filepath.Join(root, "LIBRARY")); err == nil {
		names[filepath.Join(root, "LIBRARY")] = real
		names[filepath.Join(root, "LINK", "New")] = filepath.Join(real, "New")
	}
	for name, want := range names {
		if got, err := CanonicalDir(name); err != nil || got != want {
			t.Errorf("%s: got %q, want %q (%v)", name, got, want, err)
		}
	}
}
