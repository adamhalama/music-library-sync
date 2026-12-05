package playlistsync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSnapshotOutputPathRefusesLibraryAndAliases(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	live := filepath.Join(root, "home", "Library", "Pioneer", "rekordbox")
	selected := filepath.Join(root, "selected")
	for _, dir := range []string{live, selected} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(selected, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	for _, dir := range []string{live, selected, alias} {
		if _, err := SnapshotOutputPath(filepath.Join(dir, "new", "snapshot.json"), selected); err == nil ||
			!strings.Contains(err.Error(), "must be outside the Rekordbox library") {
			t.Errorf("%s: %v", dir, err)
		}
	}
	if _, err := SnapshotOutputPath(filepath.Join(root, "state", "snapshot.json"), selected); err != nil {
		t.Fatal(err)
	}
}
