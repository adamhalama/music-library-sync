package spotdl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
)

func TestBuildExecSpecWithExistingStateFile(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	stateFile := filepath.Join(stateDir, "playlist.sync.spotdl")
	if err := os.WriteFile(stateFile, []byte("data"), 0o644); err != nil {
		t.Fatalf("write state file: %v", err)
	}

	adapter := New()
	spec, err := adapter.BuildExecSpec(config.Source{
		ID:        "spotify-a",
		Type:      config.SourceTypeSpotify,
		TargetDir: targetDir,
		URL:       "https://open.spotify.com/playlist/a",
		StateFile: "playlist.sync.spotdl",
		Adapter:   config.AdapterSpec{Kind: "spotdl", ExtraArgs: []string{"--headless"}},
	}, config.Defaults{StateDir: stateDir, ArchiveFile: "archive.txt", Threads: 1}, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}

	if len(spec.Args) < 2 || spec.Args[0] != "sync" || spec.Args[1] != stateFile {
		t.Fatalf("expected sync command with state file, got %v", spec.Args)
	}
	if strings.Contains(strings.Join(spec.Args, " "), "--save-file") {
		t.Fatalf("did not expect --save-file when state exists")
	}
}

func TestBuildExecSpecWithMissingStateFile(t *testing.T) {
	const raw = "https://fixture-user:fixture-pass@open.spotify.com/playlist/b?fixture-query#fixture-fragment"
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	adapter := New()
	spec, err := adapter.BuildExecSpec(config.Source{
		ID:        "spotify-b",
		Type:      config.SourceTypeSpotify,
		TargetDir: targetDir,
		URL:       raw,
		StateFile: "playlist.sync.spotdl",
		Adapter:   config.AdapterSpec{Kind: "spotdl"},
	}, config.Defaults{StateDir: stateDir, ArchiveFile: "archive.txt", Threads: 1}, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}

	joined := strings.Join(spec.Args, " ")
	if spec.Args[1] != raw || strings.Contains(spec.DisplayCommand, "fixture-") || !strings.Contains(spec.DisplayCommand, "https://open.spotify.com/playlist/b") {
		t.Fatalf("unexpected execution or display URL: %v / %s", spec.Args, spec.DisplayCommand)
	}
	if !strings.Contains(joined, "--save-file") {
		t.Fatalf("expected --save-file when state is missing, got %v", spec.Args)
	}
}

func TestResolveSpotDLBinaryPrefersOverrideEnv(t *testing.T) {
	t.Setenv("UDL_SPOTDL_BIN", "/custom/spotdl")
	if got := resolveSpotDLBinary(); got != "/custom/spotdl" {
		t.Fatalf("expected override binary, got %q", got)
	}
}

func TestResolveSpotDLBinaryPrefersManagedVenvWhenPresent(t *testing.T) {
	t.Setenv("UDL_SPOTDL_BIN", "")
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	managed := filepath.Join(tmpHome, ".venvs", "udl-spotdl", "bin", "spotdl")
	if err := os.MkdirAll(filepath.Dir(managed), 0o755); err != nil {
		t.Fatalf("mkdir managed bin dir: %v", err)
	}
	if err := os.WriteFile(managed, []byte("#!/bin/sh\necho test\n"), 0o755); err != nil {
		t.Fatalf("write managed spotdl: %v", err)
	}

	if got := resolveSpotDLBinary(); got != managed {
		t.Fatalf("expected managed venv binary %q, got %q", managed, got)
	}
}

func TestResolveSpotDLBinaryFallsBackToPATHBinary(t *testing.T) {
	t.Setenv("UDL_SPOTDL_BIN", "")
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	if got := resolveSpotDLBinary(); got != "spotdl" {
		t.Fatalf("expected fallback binary 'spotdl', got %q", got)
	}
}

func TestBuildExecSpecGuardsSpotDLConfigAndNestedOptions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// Linux uses this legacy directory when the XDG-style directory is absent.
	dir := filepath.Join(home, ".spotdl")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	adapter := New()
	for _, tc := range []struct {
		name, settings, rejected string
		extra                    []string
	}{
		{name: "stock settings", settings: `{"load_config":true,"overwrite":"skip","sync_without_deleting":false,"ffmpeg":"ffmpeg","ffmpeg_args":null,"yt_dlp_args":null}`},
		{name: "unsafe nested CLI yt-dlp", settings: `{}`, extra: []string{"--yt-dlp-args=--exec true"}, rejected: "--exec"},
		{name: "unsafe nested CLI ffmpeg", settings: `{}`, extra: []string{"--ffmpeg-args=-y"}, rejected: "--ffmpeg-args"},
		{name: "safe nested CLI yt-dlp", settings: `{}`, extra: []string{"--yt-dlp-args=--no-overwrites"}},
		{name: "config yt-dlp", settings: `{"load_config":true,"yt_dlp_args":"--print-to-file title track.mp3"}`, rejected: "yt_dlp_args"},
		{name: "config ffmpeg", settings: `{"load_config":true,"ffmpeg":"another-executable"}`, rejected: "ffmpeg executable"},
		{name: "config ffmpeg args", settings: `{"load_config":true,"ffmpeg_args":"-y another-output.mp3"}`, rejected: "ffmpeg_args"},
		{name: "config disabled", settings: `{"load_config":false,"ffmpeg_args":"-y"}`},
		{name: "managed flags override config", settings: `{"load_config":true,"overwrite":"force","sync_without_deleting":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.settings), 0o600); err != nil {
				t.Fatal(err)
			}
			source := config.Source{ID: "spotify", Type: config.SourceTypeSpotify, TargetDir: home, StateFile: "sync.spotdl",
				Adapter: config.AdapterSpec{Kind: "spotdl", ExtraArgs: append([]string{"--headless", "--print-errors"}, tc.extra...)}}
			spec, err := adapter.BuildExecSpec(source, config.Defaults{StateDir: home}, time.Second)
			if tc.rejected != "" {
				if err == nil || !strings.Contains(err.Error(), tc.rejected) {
					t.Fatalf("expected refusal for %q, got %v", tc.rejected, err)
				}
				return
			}
			if err != nil || !strings.Contains(strings.Join(spec.Args, " "), "--headless --print-errors") ||
				!strings.HasSuffix(strings.Join(spec.Args, " "), "--sync-without-deleting --overwrite skip") {
				t.Fatalf("safe settings did not build a protected command: %v, %v", spec.Args, err)
			}
		})
	}
}
