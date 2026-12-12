package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadRejectsImplicitMergeAndHonorsExplicitPath(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))

	userConfigPath, err := UserConfigPath()
	if err != nil {
		t.Fatalf("user config path: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(userConfigPath), 0o755); err != nil {
		t.Fatalf("mkdir user config dir: %v", err)
	}

	userConfig := `version: 1
defaults:
  threads: 2
  archive_file: "user-archive.txt"
sources:
  - id: "user-source"
    type: "spotify"
    enabled: true
    target_dir: "/tmp/user-target"
    url: "https://open.spotify.com/playlist/user"
    state_file: "user.sync.spotdl"
    adapter:
      kind: "spotdl"
`
	if err := os.WriteFile(userConfigPath, []byte(userConfig), 0o644); err != nil {
		t.Fatalf("write user config: %v", err)
	}

	projectDir := filepath.Join(tmp, "project")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatalf("mkdir project dir: %v", err)
	}
	projectConfigPath := filepath.Join(projectDir, "udl.yaml")
	projectConfig := `version: 1
defaults:
  archive_file: "project-archive.txt"
sources:
  - id: "project-source"
    type: "spotify"
    enabled: true
    target_dir: "/tmp/project-target"
    url: "https://open.spotify.com/playlist/project"
    state_file: "project.sync.spotdl"
    adapter:
      kind: "spotdl"
`
	if err := os.WriteFile(projectConfigPath, []byte(projectConfig), 0o644); err != nil {
		t.Fatalf("write project config: %v", err)
	}

	_, err = Load(LoadOptions{WorkingDir: projectDir})
	if err == nil || !strings.Contains(err.Error(), userConfigPath) || !strings.Contains(err.Error(), projectConfigPath) {
		t.Fatalf("expected ambiguous paths, got %v", err)
	}
	pinned, err := Load(LoadOptions{ExplicitPath: userConfigPath, WorkingDir: projectDir, Env: map[string]string{}})
	if err != nil || pinned.Defaults.Threads != 2 || pinned.Sources[0].ID != "user-source" {
		t.Fatalf("user config not pinned: %+v %v", pinned, err)
	}
	cfg, err := Load(LoadOptions{
		ExplicitPath: projectConfigPath,
		WorkingDir:   projectDir,
		Env: map[string]string{
			"UDL_THREADS": "7",
		},
	})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}

	if cfg.Defaults.Threads != 7 {
		t.Fatalf("expected env override threads=7, got %d", cfg.Defaults.Threads)
	}
	if cfg.Defaults.ArchiveFile != "project-archive.txt" {
		t.Fatalf("expected project archive file, got %q", cfg.Defaults.ArchiveFile)
	}
	if len(cfg.Sources) != 1 || cfg.Sources[0].ID != "project-source" {
		t.Fatalf("expected project sources to override user sources, got %+v", cfg.Sources)
	}
}

func TestLoadExplicitPathRequired(t *testing.T) {
	_, err := Load(LoadOptions{ExplicitPath: "/path/does/not/exist.yaml"})
	if err == nil {
		t.Fatalf("expected error for missing explicit config path")
	}
}

func TestLoadNormalizesSoundCloudDefaults(t *testing.T) {
	tmp := t.TempDir()
	configPath := filepath.Join(tmp, "config.yaml")
	payload := `version: 1
defaults:
  state_dir: "` + filepath.Join(tmp, "state") + `"
  archive_file: "archive.txt"
  threads: 1
  continue_on_error: true
  command_timeout_seconds: 900
sources:
  - id: "soundcloud-likes"
    type: "soundcloud"
    enabled: true
    target_dir: "/tmp/music"
    url: "https://soundcloud.com/user"
    adapter:
      kind: "scdl"
`
	if err := os.WriteFile(configPath, []byte(payload), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(LoadOptions{ExplicitPath: configPath})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Sources[0].StateFile != "soundcloud-likes.sync.scdl" {
		t.Fatalf("expected default soundcloud state_file, got %q", cfg.Sources[0].StateFile)
	}
	if cfg.Sources[0].Sync.BreakOnExisting == nil || !*cfg.Sources[0].Sync.BreakOnExisting {
		t.Fatalf("expected break_on_existing default true")
	}
	if cfg.Sources[0].Sync.AskOnExisting == nil || *cfg.Sources[0].Sync.AskOnExisting {
		t.Fatalf("expected ask_on_existing default false")
	}
	if cfg.Sources[0].Sync.LocalIndexCache == nil || *cfg.Sources[0].Sync.LocalIndexCache {
		t.Fatalf("expected local_index_cache default false")
	}
}

func TestLoadSpotifyDefaultsDoNotSetAdapterKind(t *testing.T) {
	tmp := t.TempDir()
	configPath := filepath.Join(tmp, "config.yaml")
	payload := `version: 1
defaults:
  state_dir: "` + filepath.Join(tmp, "state") + `"
  archive_file: "archive.txt"
  threads: 1
  continue_on_error: true
  command_timeout_seconds: 900
sources:
  - id: "spotify-list"
    type: "spotify"
    enabled: true
    target_dir: "/tmp/music"
    url: "https://open.spotify.com/playlist/abc123"
`
	if err := os.WriteFile(configPath, []byte(payload), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(LoadOptions{ExplicitPath: configPath})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Sources[0].StateFile != "spotify-list.sync.spotify" {
		t.Fatalf("expected default spotify state_file, got %q", cfg.Sources[0].StateFile)
	}
	if cfg.Sources[0].Adapter.Kind != "" {
		t.Fatalf("expected spotify adapter kind to remain explicit-only, got %q", cfg.Sources[0].Adapter.Kind)
	}
}

func TestLoadRekordboxConfigAndEnvOverrides(t *testing.T) {
	tmp := t.TempDir()
	configPath := filepath.Join(tmp, "config.yaml")
	payload := `version: 1
defaults:
  state_dir: "` + filepath.Join(tmp, "state") + `"
  archive_file: "archive.txt"
  threads: 1
  continue_on_error: true
  command_timeout_seconds: 900
rekordbox:
  db_dir: "/old/rb"
  python_bin: "/old/python"
  python_path: "/old/site-packages"
  backup_dir: "/old/backups"
  playlist_sync:
    jobs:
      - id: "apple-favourites"
        music_playlist: "Favourites"
        music_playlist_id: "70C641CA78BB0F3C"
        rekordbox_playlist: "fav_imports"
        rekordbox_playlist_id: "3150438241"
        mode: "mirror"
        create_playlist: false
`
	if err := os.WriteFile(configPath, []byte(payload), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(LoadOptions{
		ExplicitPath: configPath,
		Env: map[string]string{
			"UDL_REKORDBOX_DB_DIR":     "/new/rb",
			"UDL_REKORDBOX_PYTHON_BIN": "/new/python",
			"UDL_REKORDBOX_PYTHONPATH": "/new/site-packages",
			"UDL_REKORDBOX_BACKUP_DIR": "/new/backups",
		},
	})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if cfg.Rekordbox == nil {
		t.Fatalf("expected rekordbox config")
	}
	if cfg.Rekordbox.DBDir != "/new/rb" || cfg.Rekordbox.PythonBin != "/new/python" || cfg.Rekordbox.PythonPath != "/new/site-packages" || cfg.Rekordbox.BackupDir != "/new/backups" {
		t.Fatalf("env overrides not applied: %+v", cfg.Rekordbox)
	}
	jobs := cfg.Rekordbox.PlaylistSync.Jobs
	if len(jobs) != 1 || jobs[0].ID != "apple-favourites" || jobs[0].CreatePlaylist == nil || *jobs[0].CreatePlaylist {
		t.Fatalf("unexpected rekordbox jobs: %+v", jobs)
	}
	if err := ValidateRekordbox(cfg); err != nil {
		t.Fatalf("ValidateRekordbox: %v", err)
	}
	if err := Validate(cfg); err == nil {
		t.Fatalf("expected full Validate to still require sources")
	}
}
