package config

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadLibrarySyncAndResolvePaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	payload := []byte(fmt.Sprintf(`version: 1
defaults:
  state_dir: %q
library_sync:
  root: ~/library
  peer:
    ssh_host: server
    root: /srv/music
  syncthing:
    api_url: http://127.0.0.1:8384
    folder_id: music
    api_key_file: ~/.secrets/key
  navidrome:
    url: http://127.0.0.1:4533
    username: music
    password_file: ~/.secrets/password
    scan_lock: ~/scan.lock
    settle_seconds: 45
    scan_after_sync: true
`, t.TempDir()))
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(LoadOptions{ExplicitPath: file, Env: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := ResolveLibrarySync(cfg)
	if err != nil || resolved.Root != filepath.Join(home, "library") || resolved.Peer.Root != "/srv/music" ||
		resolved.Navidrome.ScanLock != filepath.Join(home, "scan.lock") || resolved.Syncthing.APIKeyFile != filepath.Join(home, ".secrets/key") ||
		resolved.Navidrome.PasswordFile != filepath.Join(home, ".secrets/password") ||
		resolved.Navidrome.SettleSeconds != 45 || !resolved.Navidrome.ScanAfterSync {
		t.Fatalf("resolved config = %+v, %v", resolved, err)
	}
	body, err := MarshalCanonical(cfg)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip, err := ParseSingleFile("in-memory", body)
	if err != nil || *roundTrip.LibrarySync != *cfg.LibrarySync {
		t.Fatalf("round trip config = %+v, %v", roundTrip.LibrarySync, err)
	}
}

func TestLibrarySyncRejectsInlineSecrets(t *testing.T) {
	for _, block := range []string{"syncthing: {api_key: inline-secret-value}", "navidrome: {password: inline-secret-value}"} {
		_, err := ParseSingleFile("test", []byte("library_sync:\n  "+block+"\n"))
		if err == nil || strings.Contains(err.Error(), "inline-secret-value") {
			t.Fatalf("expected redacted config error, got %v", err)
		}
	}
	_, err := ParseSingleFile("test", []byte("credentials: &credentials {password: inline-secret-value}\nlibrary_sync:\n  navidrome: *credentials\n"))
	if err == nil || strings.Contains(err.Error(), "inline-secret-value") {
		t.Fatalf("expected redacted aliased config error, got %v", err)
	}
}

func TestLibrarySyncValidatesPathsAndSecretPermissions(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "library")
	state := filepath.Join(tmp, "state")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(tmp, "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(tmp, "key")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, want string
		modify     func(library *LibrarySyncConfig, defaults *Defaults)
	}{
		{"relative root", "root must resolve to an absolute path", func(l *LibrarySyncConfig, _ *Defaults) { l.Root = "relative" }},
		{"relative peer", "peer.root must resolve to an absolute path", func(l *LibrarySyncConfig, _ *Defaults) { l.Peer.Root = "relative" }},
		{"state below root", "state_dir must not overlap", func(_ *LibrarySyncConfig, d *Defaults) { d.StateDir = filepath.Join(root, "state") }},
		{"root below state", "state_dir must not overlap", func(_ *LibrarySyncConfig, d *Defaults) { d.StateDir = tmp }},
		{"same root and state", "state_dir must not overlap", func(_ *LibrarySyncConfig, d *Defaults) { d.StateDir = root }},
		{"symlinked state", "state_dir must not overlap", func(_ *LibrarySyncConfig, d *Defaults) { d.StateDir = filepath.Join(alias, "state") }},
		{"symlinked lock", "must be outside", func(l *LibrarySyncConfig, _ *Defaults) { l.Navidrome.ScanLock = filepath.Join(alias, "lock") }},
		{"peer overlaps state", "state_dir must not overlap", func(l *LibrarySyncConfig, _ *Defaults) { l.Peer.Root = state }},
		{"key has world access", "use chmod 600", func(l *LibrarySyncConfig, _ *Defaults) { l.Syncthing.APIKeyFile = secret }},
		{"password has world access", "use chmod 600", func(l *LibrarySyncConfig, _ *Defaults) { l.Navidrome.PasswordFile = secret }},
		{"URL contains credentials", "without credentials", func(l *LibrarySyncConfig, _ *Defaults) { l.Navidrome.URL = "http://user:inline-secret@localhost" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Defaults.StateDir = state
			cfg.LibrarySync = &LibrarySyncConfig{Root: root}
			tc.modify(cfg.LibrarySync, &cfg.Defaults)
			_, err := ResolveLibrarySync(cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "inline-secret") {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
			if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("normal validate did not report %q: %v", tc.want, err)
			}
		})
	}
}

func TestLibrarySyncRejectsCredentialsInsideRoot(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	localKey := filepath.Join(root, "key")
	outerKey := filepath.Join(outside, "key")
	for _, path := range []string{localKey, outerKey} {
		if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	aliasToInside := filepath.Join(outside, "alias")
	aliasToOutside := filepath.Join(root, "alias")
	if err := os.Symlink(localKey, aliasToInside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outerKey, aliasToOutside); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{localKey, aliasToInside, aliasToOutside} {
		cfg := DefaultConfig()
		cfg.Defaults.StateDir = outside
		cfg.LibrarySync = &LibrarySyncConfig{Root: root}
		cfg.LibrarySync.Syncthing.APIKeyFile = path
		cfg.LibrarySync.Navidrome.PasswordFile = path
		_, err := ResolveLibrarySync(cfg)
		if err == nil || !strings.Contains(err.Error(), "syncthing.api_key_file must be outside") ||
			!strings.Contains(err.Error(), "navidrome.password_file must be outside") {
			t.Errorf("%q: expected both credential paths to be rejected, got %v", path, err)
		}
	}
}

func TestLibraryPeerUDLPaths(t *testing.T) {
	for _, field := range []string{"udl_path", "udl_config"} {
		for _, value := range []string{"relative", "~/tool", "/bin/tool\n--flag", "/path with 'quotes' and $variables"} {
			cfg, err := ParseSingleFile("fixture", []byte(fmt.Sprintf("library_sync:\n  peer:\n    %s: %q\n", field, value)))
			if err != nil {
				t.Fatal(err)
			}
			settings, err := ResolveLibrarySync(cfg)
			if strings.HasPrefix(value, "/path") {
				if err != nil || settings.Peer.UDLPath+settings.Peer.UDLConfig != value {
					t.Fatalf("literal path: %+v %v", settings.Peer, err)
				}
			} else if err == nil {
				t.Errorf("accepted %s %q", field, value)
			}
		}
	}
}

func TestConfigMigrationKeepsLibrarySync(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	block := `library_sync:
  # sync settings stay as written
  root: ` + filepath.Join(dir, "music") + `
  peer:
    ssh_host: server
    root: /srv/music
    udl_path: /usr/local/bin/udl
    udl_config: /srv/udl/config.yaml
`
	raw := "version: 1\ndefaults:\n  state_dir: " + filepath.Join(dir, "state") + "\n  archive_file: archive.txt\n  threads: 1\n  continue_on_error: true\n  command_timeout_seconds: 900\nsources:\n  - id: likes\n    type: soundcloud\n    enabled: true\n    target_dir: " + filepath.Join(dir, "music", "likes") + "\n    url: https://soundcloud.com/example/likes\n    state_file: likes.sync.scdl\n    adapter:\n      kind: scdl\n" + block
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MigrateV2(path, false, io.Discard, func() (bool, error) { return true, nil }); err != nil {
		t.Fatal(err)
	}
	migrated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(migrated), block) || !strings.Contains(string(migrated), "version: 2") {
		t.Fatalf("library_sync not preserved:\n%s", migrated)
	}
	cfg, err := LoadSingleFile(path)
	if err != nil || cfg.LibrarySync == nil || cfg.LibrarySync.Peer.UDLPath != "/usr/local/bin/udl" {
		t.Fatalf("reload: %+v %v", cfg.LibrarySync, err)
	}
}

func TestFileEditKeepsLibrarySyncOnUnrelatedEdit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	block := "library_sync:\n  # sync settings stay as written\n  root: " + filepath.Join(dir, "music") + "\n  peer:\n    ssh_host: server\n    root: /srv/music\n"
	raw := "version: 1\ndefaults:\n  state_dir: " + filepath.Join(dir, "state") + "\n  archive_file: archive.txt\n  threads: 1\n  continue_on_error: true\n  command_timeout_seconds: 900\nsources:\n  - id: likes\n    type: soundcloud\n    enabled: true\n    target_dir: " + filepath.Join(dir, "music", "likes") + "\n    url: https://soundcloud.com/example/likes\n    state_file: likes.sync.scdl\n    adapter:\n      kind: scdl\n" + block
	cfg, err := ParseSingleFile(path, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Defaults.Threads = 2
	updated, err := FileEdit{Original: []byte(raw), SourcePositions: []int{1}}.YAML(path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), block) || !strings.Contains(string(updated), "threads: 2") {
		t.Fatalf("library_sync not preserved:\n%s", updated)
	}
}
