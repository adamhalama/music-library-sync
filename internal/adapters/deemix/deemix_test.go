package deemix

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
)

func setupDeemixSource(t *testing.T) (config.Source, config.Defaults) {
	t.Helper()
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	runtimeDir := filepath.Join(tmp, "runtime")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target dir: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}
	if err := os.MkdirAll(runtimeDir, 0o755); err != nil {
		t.Fatalf("mkdir runtime dir: %v", err)
	}

	source := config.Source{
		ID:               "spotify-source",
		Type:             config.SourceTypeSpotify,
		TargetDir:        targetDir,
		URL:              "https://open.spotify.com/track/abc123?si=redacted",
		StateFile:        "spotify-source.sync.spotify",
		DeemixRuntimeDir: runtimeDir,
		Adapter:          config.AdapterSpec{Kind: "deemix"},
	}
	defaults := config.Defaults{
		StateDir:    stateDir,
		ArchiveFile: "archive.txt",
	}
	return source, defaults
}

func TestDeemixBitrateArguments(t *testing.T) {
	source, defaults := setupDeemixSource(t)
	global, override := 320, 128
	defaults.Deemix.BitrateKbps = &global
	for _, want := range []string{"320", "128"} {
		spec, err := New().BuildExecSpec(source, defaults, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Join(spec.Args, " ")
		if strings.Count(args, "--bitrate") != 1 || !strings.Contains(args, "--bitrate "+want) {
			t.Fatal(args)
		}
		source.Adapter.BitrateKbps = &override
	}
}

func TestBuildExecSpec(t *testing.T) {
	source, defaults := setupDeemixSource(t)
	source.URL = "https://fixture-user:fixture-pass@open.spotify.com/track/abc123?example=fixture-query#fixture-fragment"

	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}
	if spec.Bin != "deemix" {
		t.Fatalf("expected deemix binary, got %q", spec.Bin)
	}
	if spec.Dir != source.DeemixRuntimeDir {
		t.Fatalf("expected runtime dir %q, got %q", source.DeemixRuntimeDir, spec.Dir)
	}

	joined := strings.Join(spec.Args, " ")
	if spec.Args[0] != source.URL {
		t.Fatalf("expected source url in args, got %v", spec.Args)
	}
	if !strings.Contains(joined, "--path "+source.TargetDir) {
		t.Fatalf("expected --path arg, got %v", spec.Args)
	}
	if !strings.Contains(joined, "--portable") {
		t.Fatalf("expected --portable arg, got %v", spec.Args)
	}
	if strings.Contains(spec.DisplayCommand, "fixture-") || !strings.Contains(spec.DisplayCommand, "https://open.spotify.com/track/abc123") {
		t.Fatalf("expected sanitized URL in display command, got %q", spec.DisplayCommand)
	}
	if spec.Stdin == nil {
		t.Fatalf("expected deemix stdin override")
	}
}

func TestBuildExecSpecRespectsUserPathFlags(t *testing.T) {
	source, defaults := setupDeemixSource(t)
	source.Adapter.ExtraArgs = []string{"--portable", "--path", "/custom/path"}

	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}
	joined := strings.Join(spec.Args, " ")
	if strings.Count(joined, "--portable") != 1 {
		t.Fatalf("expected single --portable flag, got %v", spec.Args)
	}
	if strings.Count(joined, "--path") != 1 {
		t.Fatalf("expected single --path flag, got %v", spec.Args)
	}
}

func TestBuildExecSpecCreatesRuntimeDirWhenUnset(t *testing.T) {
	source, defaults := setupDeemixSource(t)
	source.DeemixRuntimeDir = ""
	source.DeezerARL = "arl-value"
	source.SpotifyClientID = "client-id"
	source.SpotifyClientSecret = "client-secret"

	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}
	if strings.TrimSpace(spec.Dir) == "" {
		t.Fatalf("expected auto-created runtime dir")
	}
	defer CleanupRuntimeConfig(spec.Dir)
}

func TestResolveBinaryOverride(t *testing.T) {
	t.Setenv("UDL_DEEMIX_BIN", "/custom/deemix")
	if got := New().Binary(); got != "/custom/deemix" {
		t.Fatalf("expected override binary, got %q", got)
	}
}

func TestValidate(t *testing.T) {
	source, _ := setupDeemixSource(t)
	if err := New().Validate(source); err != nil {
		t.Fatalf("validate: %v", err)
	}

	source.Type = config.SourceTypeSoundCloud
	if err := New().Validate(source); err == nil {
		t.Fatalf("expected type validation error")
	}
}

func TestPrepareRuntimeConfig(t *testing.T) {
	source, _ := setupDeemixSource(t)
	source.DeezerARL = "arl-value"
	source.SpotifyClientID = "client-id"
	source.SpotifyClientSecret = "client-secret"

	runtimeDir, err := PrepareRuntimeConfig(source)
	if err != nil {
		t.Fatalf("prepare runtime config: %v", err)
	}
	defer CleanupRuntimeConfig(runtimeDir)

	arlPath := filepath.Join(runtimeDir, "config", ".arl")
	settings, err := os.ReadFile(filepath.Join(runtimeDir, "config", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(settings) != `{"overwriteFile":"n","executeCommand":""}` {
		t.Fatalf("unexpected deemix settings: %s", settings)
	}

	arlPayload, err := os.ReadFile(arlPath)
	if err != nil {
		t.Fatalf("read .arl: %v", err)
	}
	if string(arlPayload) != "arl-value" {
		t.Fatalf("unexpected .arl payload %q", string(arlPayload))
	}
	rootARLPayload, err := os.ReadFile(filepath.Join(runtimeDir, ".arl"))
	if err != nil {
		t.Fatalf("read portable .arl: %v", err)
	}
	if string(rootARLPayload) != "arl-value" {
		t.Fatalf("unexpected portable .arl payload %q", string(rootARLPayload))
	}

	spotifyPath := filepath.Join(runtimeDir, "config", "spotify", "config.json")
	spotifyPayload, err := os.ReadFile(spotifyPath)
	if err != nil {
		t.Fatalf("read spotify config: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(spotifyPayload, &cfg); err != nil {
		t.Fatalf("decode spotify config: %v", err)
	}
	if cfg["clientId"] != "client-id" || cfg["clientSecret"] != "client-secret" {
		t.Fatalf("unexpected spotify config: %+v", cfg)
	}
}

func TestStagedDeemixRejectsOutputRedirection(t *testing.T) {
	for _, args := range [][]string{
		{"--path", "/other"}, {"--path=/other"}, {"-p", "/other"},
	} {
		if err := validateStagingArgs(args); err == nil {
			t.Errorf("accepted unsafe deemix args %v", args)
		}
	}
}
