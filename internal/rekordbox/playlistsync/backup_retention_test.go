package playlistsync

import (
	"errors"
	"html"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
)

func backupDir(t *testing.T, root, stamp string) string {
	t.Helper()
	path := filepath.Join(root, backupPrefix+stamp)
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPruneBackupsKeepsNewestFiveByName(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	var paths []string
	for i := 1; i <= 7; i++ {
		path := backupDir(t, root, time.Date(2026, 1, i, 0, 0, 0, 0, time.UTC).Format(backupLayout))
		paths = append(paths, path)
		if err := os.WriteFile(filepath.Join(path, "data"), []byte("tiny"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, time.Unix(int64(100-i), 0), time.Unix(int64(100-i), 0)); err != nil {
			t.Fatal(err)
		}
	}
	result := PruneBackups(root, t.TempDir(), paths[6])
	if len(result.Deleted) != 2 || result.Kept != 5 || len(result.Warnings) != 0 {
		t.Fatalf("unexpected result %+v", result)
	}
	for _, path := range paths[:2] {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("old backup still exists: %s", path)
		}
	}
	for _, path := range paths[2:] {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("kept backup missing: %s: %v", path, err)
		}
	}
	if result.Deleted[0].BytesFreed == nil || *result.Deleted[0].BytesFreed != 4 {
		t.Fatalf("expected measured size, got %+v", result.Deleted[0])
	}
}

func TestPruneBackupsDoesNothingWithFiveOrFewer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	var newest string
	for i := 1; i <= 5; i++ {
		newest = backupDir(t, root, time.Date(2026, 1, i, 0, 0, 0, 0, time.UTC).Format(backupLayout))
		result := PruneBackups(root, t.TempDir(), newest)
		if result.Kept != i || len(result.Deleted) != 0 || len(result.Warnings) != 0 {
			t.Fatalf("unexpected result %+v", result)
		}
	}
}

func TestPruneBackupsKeepsNewBackupDespiteFutureDatedFolders(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	for i := 1; i <= 5; i++ {
		backupDir(t, root, time.Date(2026, 1, i, 0, 0, 0, 0, time.UTC).Format(backupLayout))
	}
	newBackup := backupDir(t, root, "20250101-000000")
	backupDir(t, root, "20270101-000000")
	result := PruneBackups(root, t.TempDir(), newBackup)
	if result.Kept != 7 || len(result.Deleted) != 0 || len(result.Warnings) == 0 {
		t.Fatalf("expected warning and no deletions: %+v", result)
	}
	if _, err := os.Stat(newBackup); err != nil {
		t.Fatal(err)
	}
}

func TestPruneBackupsIgnoresNonCandidatesAndSymlink(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	newBackup := backupDir(t, root, "20260107-000000")
	for i := 1; i <= 6; i++ {
		backupDir(t, root, time.Date(2026, 1, i, 0, 0, 0, 0, time.UTC).Format(backupLayout))
	}
	dirs := []string{
		backupPrefix + "20240106-000000-suffix",
		"other-prefix-20240105-000000",
		backupPrefix + "20241301-000000",
		backupPrefix + "20240104-0000000",
		backupPrefix + "20240104-000000.1",
		backupPrefix + "20240103-000000 ",
		"rekordbox-dir-other",
	}
	for _, name := range dirs {
		if err := os.Mkdir(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := []string{backupPrefix + "20240102-000000", backupPrefix + "20240103-000000.zip", "export.xml"}
	for _, name := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	target := t.TempDir()
	data := filepath.Join(target, "data")
	if err := os.WriteFile(data, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, backupPrefix+"20240101-000000")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	result := PruneBackups(root, t.TempDir(), newBackup)
	if len(result.Deleted) != 2 || result.Kept != 5 || len(result.Warnings) != 0 {
		t.Fatalf("unexpected result %+v", result)
	}
	for _, name := range append(append(dirs, files...), filepath.Base(link)) {
		if _, err := os.Lstat(filepath.Join(root, name)); err != nil {
			t.Fatalf("entry %q removed: %v", name, err)
		}
	}
	if contents, err := os.ReadFile(data); err != nil || string(contents) != "keep" {
		t.Fatalf("symlink target changed: %q, %v", contents, err)
	}
}

func TestPruneBackupsRootGuards(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	parent := t.TempDir()
	child := filepath.Join(parent, "child")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	link := filepath.Join(other, "alias")
	if err := os.Symlink(parent, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(other, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	newBackup := filepath.Base(backupDir(t, parent, "20260107-000000"))
	for i := 1; i <= 6; i++ {
		backupDir(t, parent, time.Date(2026, 1, i, 0, 0, 0, 0, time.UTC).Format(backupLayout))
	}
	for _, tc := range []struct{ name, root, live string }{
		{"empty", "", other},
		{"filesystem root", string(filepath.Separator), other},
		{"home", home, other},
		{"live", parent, parent},
		{"live inside root", parent, child},
		{"root inside live", child, parent},
		{"symlink root", link, other},
		{"file root", file, child},
		{"resolved overlap", parent, filepath.Join(link, "child")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := PruneBackups(tc.root, tc.live, filepath.Join(tc.root, newBackup))
			if len(result.Deleted) != 0 || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "unsafe backup root") {
				t.Fatalf("root %q was not guarded: %+v", tc.root, result)
			}
		})
	}
}

func TestPruneBackupsRefusesExpandedHome(t *testing.T) {
	home, live := filepath.Clean(t.TempDir()), t.TempDir()
	t.Setenv("HOME", home)
	var newest string
	for i := 1; i <= 6; i++ {
		newest = backupDir(t, home, time.Date(2026, 1, i, 0, 0, 0, 0, time.UTC).Format(backupLayout))
	}

	resolved, err := ResolveOptions(config.DefaultConfig(), Options{BackupDir: "~", RekordboxDBDir: live})
	if err != nil || resolved.BackupDir != home {
		t.Fatalf("resolved backup dir = %q, want %q: %v", resolved.BackupDir, home, err)
	}
	result := PruneBackups(resolved.BackupDir, live, newest)
	if len(result.Deleted) != 0 || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "unsafe backup root") {
		t.Fatalf("expected cleanup to refuse the home directory: %+v", result)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 6 {
		t.Fatalf("expected all six backups to remain: %v, %v", entries, err)
	}
}

func TestPruneBackupsProtectsConfiguredRekordboxLibrary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root, copyDir := t.TempDir(), t.TempDir()
	live := backupDir(t, root, "20260101-000000")
	var newest string
	for i := 2; i <= 6; i++ {
		newest = backupDir(t, root, time.Date(2026, 1, i, 0, 0, 0, 0, time.UTC).Format(backupLayout))
	}
	settings := filepath.Join(home, "Library", "Application Support", "Pioneer", "rekordbox6", "rekordbox3.settings")
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(live, "library-link")
	if err := os.Symlink(t.TempDir(), alias); err != nil {
		t.Fatal(err)
	}
	for _, configured := range []string{live, alias} {
		payload := `<PROPERTIES><VALUE name="masterDbDirectory" val="` + html.EscapeString(configured) + `"/></PROPERTIES>`
		if err := os.WriteFile(settings, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		result := PruneBackups(root, copyDir, newest)
		if len(result.Deleted) != 0 || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "overlaps live Rekordbox library") {
			t.Fatalf("expected cleanup to skip the live library %s: %+v", configured, result)
		}
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 6 {
			t.Fatalf("expected all six backups to remain: %v, %v", entries, err)
		}
	}
}

func TestPruneBackupsRequiresAValidNewBackup(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root, live := t.TempDir(), t.TempDir()
	for i := 1; i <= 7; i++ {
		backupDir(t, root, time.Date(2026, 1, i, 0, 0, 0, 0, time.UTC).Format(backupLayout))
	}
	outside := backupDir(t, t.TempDir(), "20260108-000000")
	link := filepath.Join(root, backupPrefix+"20260108-000000")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	bad := backupDir(t, root, "20260109-000000-old")
	nested := backupDir(t, bad, "20260109-000000")
	file := filepath.Join(root, backupPrefix+"20260110-000000")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{outside, link, bad, nested, file, filepath.Join(root, backupPrefix+"20260111-000000")} {
		result := PruneBackups(root, live, path)
		if len(result.Deleted) != 0 || len(result.Warnings) != 1 {
			t.Fatalf("invalid new backup %q: %+v", path, result)
		}
	}
}

func TestPruneBackupsDeleteErrorContinues(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	var paths []string
	for i := 1; i <= 7; i++ {
		paths = append(paths, backupDir(t, root, time.Date(2026, 1, i, 0, 0, 0, 0, time.UTC).Format(backupLayout)))
	}
	result := pruneBackups(root, t.TempDir(), paths[6], func(path string) error {
		if path == paths[1] {
			return errors.New("busy")
		}
		return os.RemoveAll(path)
	})
	if len(result.Deleted) != 1 || len(result.Warnings) != 1 || result.Kept != 6 {
		t.Fatalf("unexpected result %+v", result)
	}
	if _, err := os.Stat(paths[1]); err != nil {
		t.Fatalf("failed deletion should remain: %v", err)
	}
	if _, err := os.Stat(paths[0]); !os.IsNotExist(err) {
		t.Fatalf("other deletion did not happen: %v", err)
	}
	if !strings.Contains(result.Warnings[0], "busy") {
		t.Fatalf("missing delete warning: %+v", result.Warnings)
	}
}
