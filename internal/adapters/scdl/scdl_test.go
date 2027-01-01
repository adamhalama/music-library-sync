package scdl

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
)

func setupSCDLTest(t *testing.T) (config.Source, config.Defaults) {
	t.Helper()
	resetRuntimeDetectionForTests()
	t.Cleanup(resetRuntimeDetectionForTests)

	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}
	if err := writeFakeSCDL(filepath.Join(binDir, "scdl"), true); err != nil {
		t.Fatalf("write fake scdl: %v", err)
	}
	t.Setenv("PATH", binDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))

	source := config.Source{
		ID:        "soundcloud-a",
		Type:      config.SourceTypeSoundCloud,
		TargetDir: targetDir,
		URL:       "https://soundcloud.com/user",
		StateFile: "soundcloud-a.sync.scdl",
		Adapter:   config.AdapterSpec{Kind: "scdl"},
		Sync:      config.SyncPolicy{BreakOnExisting: boolPtr(true)},
	}
	defaults := config.Defaults{
		StateDir:    stateDir,
		ArchiveFile: "archive.txt",
	}
	return source, defaults
}

func TestBuildExecSpecDetectsConfiguredAuthWithoutExposingIt(t *testing.T) {
	source, defaults := setupSCDLTest(t)
	secret := "fixture-auth-token"
	const ytdlpArgs = `--pa'ss'word='fixture-auth-token\extra' --add-header="Cookie: session=fixture-session"`
	source.Adapter.ExtraArgs = []string{"--yt-dlp-args", ytdlpArgs}
	configDir := os.Getenv("XDG_CONFIG_HOME")
	if err := os.MkdirAll(filepath.Join(configDir, "scdl"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "scdl", "scdl.cfg"), []byte("[scdl]\nauth_token = "+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec, err := New().BuildExecSpec(source, defaults, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(spec.DisplayCommand, secret) || strings.Contains(spec.DisplayCommand, "fixture-session") || spec.RedactOutput == nil {
		t.Fatal("auth values exposed or redactor missing")
	}
	if !strings.Contains(strings.Join(spec.Args, " "), ytdlpArgs) {
		t.Fatal("yt-dlp credentials were removed from subprocess arguments")
	}
	if got := spec.RedactOutput(`['--password=fixture-auth-token\\extra', 'Cookie: session=fixture-session']`); got != `['--password=***', 'Cookie: ***']` {
		t.Fatal("expected redaction in yt-dlp debug output")
	}
	spec.Bin = "/bin/sh"
	spec.Args = []string{"-c", "printf 'auth=fixture-' >&2; printf 'auth-token\n' >&2"}
	var stderr bytes.Buffer
	result := engine.NewSubprocessRunner(nil, nil, &stderr).Run(context.Background(), spec)
	if result.ExitCode != 0 || stderr.String() != "auth=***\n" || result.StderrTail != stderr.String() {
		t.Fatal("expected redaction in streamed output and the failure tail")
	}
}

func TestBuildExecSpecRedactsAuthWithConfigLineEndings(t *testing.T) {
	for _, tc := range []struct{ name, newline string }{{"CR", "\r"}, {"CRLF", "\r\n"}} {
		t.Run(tc.name, func(t *testing.T) {
			source, defaults := setupSCDLTest(t)
			const token = "fixture-auth-token"
			dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "scdl")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			cfg := "[scdl]" + tc.newline + "auth_token = " + token + tc.newline
			if err := os.WriteFile(filepath.Join(dir, "scdl.cfg"), []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			spec, err := New().BuildExecSpec(source, defaults, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if spec.RedactOutput == nil || spec.RedactOutput("--password="+token) != "--password=***" {
				t.Fatal("expected the configured token to be redacted")
			}
		})
	}
}

func TestBuildExecSpecKeepsClientIDOutOfArgv(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	adapter := New()
	spec, err := adapter.BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}

	for _, command := range []string{strings.Join(spec.Args, " "), spec.DisplayCommand} {
		if strings.Contains(command, "secret-client-id") || strings.Contains(command, "--client-id") {
			t.Fatal("client ID exposed in scdl command")
		}
	}
	for _, extra := range [][]string{{"--client-id", "secret-client-id"}, {"--client-id=secret-client-id"}, {"--cl=secret-client-id"}} {
		source.Adapter.ExtraArgs = extra
		if _, err := adapter.BuildExecSpec(source, defaults, time.Minute); err == nil || strings.Contains(err.Error(), "secret-client-id") {
			t.Fatal("client ID argument was accepted or included in the error")
		}
	}
}

func TestSCDLNameOverrides(t *testing.T) {
	source, defaults := setupSCDLTest(t)
	t.Setenv("SCDL_CLIENT_ID", "fixture")
	track, playlist, override := "{title}", "{playlist[title]}_{title}", "{title} [{id}]"
	defaults.SCDL = config.SCDLNames{NameFormat: &track, PlaylistNameFormat: &playlist}
	source.Adapter.NameFormat = &override
	source.Adapter.ExtraArgs = []string{"--yt-dlp-args", "--no-overwrites"}
	spec, err := New().BuildExecSpec(source, defaults, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(spec.Args, " ")
	if !strings.Contains(args, "--name-format "+override) || !strings.Contains(args, "--playlist-name-format "+playlist) || strings.Count(args, "--name-format") != 1 || strings.Contains(args, "--embed-thumbnail") || !strings.Contains(args, "--no-overwrites") {
		t.Fatal(args)
	}
	source.Adapter = config.AdapterSpec{Kind: "scdl"}
	source.Sync.AppendOnly = true
	source.AppendOnlyStaging = true
	spec, err = New().BuildExecSpec(source, defaults, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	args = strings.Join(spec.Args, " ")
	if strings.Contains(args, "{title}") || strings.Count(args, "%(title).180B [%(id)s]") != 2 {
		t.Fatal(args)
	}
}

func TestBuildExecSpecIncludesSyncFile(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}

	syncFilePath, resolveErr := config.ResolveStateFile(defaults.StateDir, source.StateFile)
	if resolveErr != nil {
		t.Fatalf("resolve state file: %v", resolveErr)
	}

	joined := strings.Join(spec.Args, " ")
	if !strings.Contains(joined, "--sync") || !strings.Contains(joined, syncFilePath) {
		t.Fatalf("expected --sync with resolved state file path, got %v", spec.Args)
	}
}

func TestBuildExecSpecAppendOnlyRequiresStagingAndManagedPaths(t *testing.T) {
	source, defaults := setupSCDLTest(t)
	source.Sync.AppendOnly = true
	if _, err := New().BuildExecSpec(source, defaults, time.Minute); err == nil {
		t.Fatal("append-only direct execution must fail")
	}
	source.AppendOnlyStaging = true
	spec, err := New().BuildExecSpec(source, defaults, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(spec.Args, " ")
	for _, value := range []string{"--path " + source.TargetDir, "--name-format %(title).180B [%(id)s]", "--playlist-name-format %(title).180B [%(id)s]", "--no-playlist-folder"} {
		if !strings.Contains(joined, value) {
			t.Fatalf("missing isolation argument %q in %v", value, spec.Args)
		}
	}
	if containsArg(spec.Args, "-f") {
		t.Fatal("single-track staging appended likes mode")
	}
}

func TestBuildExecSpecPreservesExplicitSoundCloudResourceURLs(t *testing.T) {
	for _, path := range []string{"/example/likes", "/example/sets/sample", "/example/track"} {
		t.Run(path, func(t *testing.T) {
			source, defaults := setupSCDLTest(t)
			source.URL = "https://soundcloud.com" + path
			source.Adapter.ExtraArgs = []string{"-f"}
			spec, err := New().BuildExecSpec(source, defaults, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if containsSCDLMode(spec.Args) {
				t.Fatalf("explicit URL received a user-list mode: %v", spec.Args)
			}
		})
	}
}

func TestBuildExecSpecDoesNotAddLikesToOtherUserModes(t *testing.T) {
	source, defaults := setupSCDLTest(t)
	source.Adapter.ExtraArgs = []string{"-r"}
	spec, err := New().BuildExecSpec(source, defaults, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if containsArg(spec.Args, "-f") || !containsArg(spec.Args, "-r") {
		t.Fatalf("user mode changed: %v", spec.Args)
	}
}

func TestBuildExecSpecDoesNotDuplicateForceFlag(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	source.Adapter.ExtraArgs = []string{"-f"}
	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}

	count := 0
	for _, arg := range spec.Args {
		if arg == "-f" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly one -f flag, got %d in %v", count, spec.Args)
	}
}

func TestBuildExecSpecAddsDefaultYTDLPArgs(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	source.Adapter.ExtraArgs = []string{"-f"}
	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}

	joined := strings.Join(spec.Args, " ")
	if !strings.Contains(joined, "--yt-dlp-args") {
		t.Fatalf("expected --yt-dlp-args in args, got %v", spec.Args)
	}
	if !strings.Contains(joined, "--embed-thumbnail") {
		t.Fatalf("expected default thumbnail embedding args, got %v", spec.Args)
	}
	if !strings.Contains(joined, "--download-archive") {
		t.Fatalf("expected default download archive arg, got %v", spec.Args)
	}
	if !strings.Contains(joined, "--break-on-existing") {
		t.Fatalf("expected break-on-existing default, got %v", spec.Args)
	}
}

func TestBuildExecSpecRespectsCustomYTDLPArgs(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	source.Adapter.ExtraArgs = []string{
		"-f",
		"--yt-dlp-args",
		"--embed-thumbnail --embed-metadata --download-archive scdl-archive.txt",
	}
	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}

	count := 0
	for _, arg := range spec.Args {
		if arg == "--yt-dlp-args" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected one --yt-dlp-args occurrence, got %d in %v", count, spec.Args)
	}
	joined := strings.Join(spec.Args, " ")
	if !strings.Contains(joined, "--download-archive scdl-archive.txt") {
		t.Fatalf("expected custom ytdlp args to be preserved, got %v", spec.Args)
	}
}

func TestBuildExecSpecAddsArchiveWhenCustomYTDLPArgsMissingIt(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	source.Adapter.ExtraArgs = []string{
		"-f",
		"--yt-dlp-args",
		"--embed-thumbnail --embed-metadata",
	}

	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}

	joined := strings.Join(spec.Args, " ")
	if !strings.Contains(joined, "--download-archive") {
		t.Fatalf("expected download archive to be injected for custom ytdlp args, got %v", spec.Args)
	}
}

func TestBuildExecSpecScanModeUsesNoBreakFlag(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	source.Sync.BreakOnExisting = boolPtr(false)

	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}

	joined := strings.Join(spec.Args, " ")
	if !strings.Contains(joined, "--no-break-on-existing") {
		t.Fatalf("expected no-break-on-existing in scan mode, got %v", spec.Args)
	}
}

func TestBuildExecSpecInjectsManagedPlaylistItems(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	source.SelectedPlaylistIDs = []int{8, 2, 2, 5}

	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}

	joined := strings.Join(spec.Args, " ")
	if !strings.Contains(joined, "--playlist-items 8,2,5") {
		t.Fatalf("expected managed playlist items in ytdlp args, got %v", spec.Args)
	}
}

func TestBuildExecSpecPreservesManagedPlaylistItemOrder(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	source.SelectedPlaylistIDs = []int{8, 2, 5, 2}

	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}

	joined := strings.Join(spec.Args, " ")
	if !strings.Contains(joined, "--playlist-items 8,2,5") {
		t.Fatalf("expected managed playlist items to preserve caller order, got %v", spec.Args)
	}
}

func TestBuildExecSpecDoesNotInjectPlaylistReverseForManagedSubsetOrder(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	source.SelectedPlaylistIDs = []int{3, 2, 1}

	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}

	joined := strings.Join(spec.Args, " ")
	if strings.Contains(joined, "--playlist-reverse") {
		t.Fatalf("did not expect --playlist-reverse when explicit managed order is present, got %v", spec.Args)
	}
	if !strings.Contains(joined, "--playlist-items 3,2,1") {
		t.Fatalf("expected explicit playlist order to be preserved, got %v", spec.Args)
	}
}

func TestBuildExecSpecOmitsSyncInManagedSubsetMode(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	source.SelectedPlaylistIDs = []int{2, 5, 8}
	source.DisableSyncMode = true

	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}

	joined := strings.Join(spec.Args, " ")
	if strings.Contains(joined, "--sync ") {
		t.Fatalf("expected --sync to be omitted in managed subset mode, got %v", spec.Args)
	}
	if !strings.Contains(joined, "--playlist-items 2,5,8") {
		t.Fatalf("expected managed playlist items in ytdlp args, got %v", spec.Args)
	}
}

func TestBuildExecSpecOverridesCustomPlaylistItemsWhenManagedSelectionSet(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	source.Adapter.ExtraArgs = []string{
		"--yt-dlp-args",
		"--embed-thumbnail --playlist-items 10-20 --download-archive scdl-archive.txt",
	}
	source.SelectedPlaylistIDs = []int{1, 3}

	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}

	joined := strings.Join(spec.Args, " ")
	if strings.Contains(joined, "--playlist-items 10-20") {
		t.Fatalf("expected custom playlist-items to be removed when managed selection is present, got %v", spec.Args)
	}
	if !strings.Contains(joined, "--playlist-items 1,3") {
		t.Fatalf("expected managed playlist-items in ytdlp args, got %v", spec.Args)
	}
}

func TestBuildExecSpecPrefersCompatibleBinaryFromPATH(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	tmp := t.TempDir()
	legacyDir := filepath.Join(tmp, "legacy")
	compatibleDir := filepath.Join(tmp, "compatible")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatalf("mkdir legacy: %v", err)
	}
	if err := os.MkdirAll(compatibleDir, 0o755); err != nil {
		t.Fatalf("mkdir compatible: %v", err)
	}
	legacyBin := filepath.Join(legacyDir, "scdl")
	compatibleBin := filepath.Join(compatibleDir, "scdl")
	if err := writeFakeSCDL(legacyBin, false); err != nil {
		t.Fatalf("write legacy scdl: %v", err)
	}
	if err := writeFakeSCDL(compatibleBin, true); err != nil {
		t.Fatalf("write compatible scdl: %v", err)
	}
	t.Setenv("PATH", legacyDir+string(os.PathListSeparator)+compatibleDir)
	resetRuntimeDetectionForTests()

	spec, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err != nil {
		t.Fatalf("build exec spec: %v", err)
	}
	if spec.Bin != compatibleBin {
		t.Fatalf("expected compatible binary %q, got %q", compatibleBin, spec.Bin)
	}
}

func TestBuildExecSpecFailsWhenOnlyLegacyBinaryAvailable(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	tmp := t.TempDir()
	legacyDir := filepath.Join(tmp, "legacy")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatalf("mkdir legacy: %v", err)
	}
	legacyBin := filepath.Join(legacyDir, "scdl")
	if err := writeFakeSCDL(legacyBin, false); err != nil {
		t.Fatalf("write legacy scdl: %v", err)
	}
	t.Setenv("PATH", legacyDir)
	resetRuntimeDetectionForTests()

	_, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err == nil {
		t.Fatalf("expected error for legacy scdl without --yt-dlp-args")
	}
	if !strings.Contains(err.Error(), "supports_yt_dlp_args=false") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestBuildExecSpecFailsWhenSCDLVersionIsTooOld(t *testing.T) {
	t.Setenv("SCDL_CLIENT_ID", "secret-client-id")

	source, defaults := setupSCDLTest(t)
	tmp := t.TempDir()
	legacyDir := filepath.Join(tmp, "legacy")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatalf("mkdir legacy: %v", err)
	}
	legacyBin := filepath.Join(legacyDir, "scdl")
	if err := writeFakeSCDLVersion(legacyBin, true, "2.12.4"); err != nil {
		t.Fatalf("write legacy scdl: %v", err)
	}
	t.Setenv("PATH", legacyDir)
	resetRuntimeDetectionForTests()

	_, err := New().BuildExecSpec(source, defaults, 2*time.Minute)
	if err == nil {
		t.Fatalf("expected error for legacy scdl version")
	}
	if !strings.Contains(err.Error(), legacyBin) || !strings.Contains(err.Error(), "version=2.12.4") || !strings.Contains(err.Error(), "supports_yt_dlp_args=true") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func writeFakeSCDL(path string, includeYTDLP bool) error {
	return writeFakeSCDLVersion(path, includeYTDLP, "3.0.1")
}

func writeFakeSCDLVersion(path string, includeYTDLP bool, version string) error {
	help := "Usage:\\nscdl --version\\n"
	if includeYTDLP {
		help = help + "--yt-dlp-args <argstring>\\n"
	}
	content := "#!/bin/sh\nif [ \"$1\" = \"-h\" ] || [ \"$1\" = \"--help\" ]; then\n  printf \"" + help + "\"\n  exit 0\nfi\nif [ \"$1\" = \"--version\" ]; then\n  echo \"v" + version + "\"\n  exit 0\nfi\nexit 0\n"
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		return err
	}
	return nil
}

func boolPtr(v bool) *bool {
	return &v
}

func TestBuildExecSpecAddsSoundCloudDurationGuard(t *testing.T) {
	for _, tc := range []struct {
		name       string
		extraArgs  []string
		appendOnly bool
		staged     bool
		want       []string
	}{
		{name: "default", want: []string{"--match-filter 'duration<=?1200'"}},
		{name: "append only", appendOnly: true, want: []string{"--match-filter 'duration<=?1200'", "--ignore-config"}},
		{name: "custom filters", extraArgs: []string{
			"--yt-dlp-args", `--match-filter 'like_count>?100' --match-filters="!is_live"`,
		}, want: []string{`--match-filter 'like_count>?100'' & duration<=?1200'`, `--match-filters="!is_live"' & duration<=?1200'`}},
		{name: "scdl no playlist", extraArgs: []string{"--no-playlist"}, want: []string{"--match-filter '!playlist_uploader & duration<=?1200'"}},
		{name: "staged default", staged: true, want: []string{"--match-filter 'duration<=?1200'"}},
		{name: "staged custom filters", staged: true, extraArgs: []string{
			"--yt-dlp-args", `--match-filter 'like_count>?100' --match-filters="!is_live"`,
		}, want: []string{`--match-filter like_count>?100' & duration<=?1200'`, `--match-filters !is_live' & duration<=?1200'`}},
		{name: "staged scdl no playlist", staged: true, extraArgs: []string{"--no-playlist"}, want: []string{"--match-filter '!playlist_uploader & duration<=?1200'"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, defaults := setupSCDLTest(t)
			source.Adapter.ExtraArgs = tc.extraArgs
			source.Sync.AppendOnly = tc.appendOnly
			source.AppendOnlyStaging = tc.appendOnly
			if tc.staged {
				source.DownloadStageDir = t.TempDir()
			}
			spec, err := New().BuildExecSpec(source, defaults, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			ytdlpArgs, found := extractYTDLPArgs(spec.Args)
			if !found {
				t.Fatalf("no yt-dlp arguments in %v", spec.Args)
			}
			for _, want := range tc.want {
				if !strings.Contains(ytdlpArgs, want) {
					t.Fatalf("yt-dlp args %q missing %q", ytdlpArgs, want)
				}
			}
		})
	}
}

func TestStagedSCDLNameFormatPrecedence(t *testing.T) {
	source, defaults := setupSCDLTest(t)
	source.DownloadStageDir = t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", "relative-xdg")

	for _, tc := range []struct {
		name, config, track, playlist string
		extra                         []string
	}{
		{
			name:     "defaults",
			track:    "[%(id)s] %(uploader)s - %(title)s.%(ext)s",
			playlist: "%(playlist_index)s. %(uploader)s - %(title)s.%(ext)s",
		},
		{
			name:     "config",
			config:   "[scdl]\n# ignored\n; ignored\nNAME_FORMAT: {title} [{id}]\n",
			track:    "{title} [{id}]",
			playlist: "%(playlist_index)s. %(uploader)s - %(title)s.%(ext)s",
		},
		{
			name:     "extra args",
			config:   "[scdl]\nname_format = /ignored\nplaylist_name_format = {playlist[title]}/{title}\n",
			extra:    []string{"--name-format", "{title}", "--playlist-name-format={playlist[title]}_{title}"},
			track:    "{title}",
			playlist: "{playlist[title]}_{title}",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.config != "" {
				writeTestSCDLConfig(t, filepath.Join(source.TargetDir, "relative-xdg"), tc.config)
			}
			source.Adapter.ExtraArgs = tc.extra
			spec, err := New().BuildExecSpec(source, defaults, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			for flag, value := range map[string]string{
				"--path":                 source.DownloadStageDir,
				"--name-format":          tc.track,
				"--playlist-name-format": tc.playlist,
			} {
				count := 0
				for i, arg := range spec.Args {
					if arg == flag {
						count++
						if i+1 == len(spec.Args) || spec.Args[i+1] != value {
							t.Fatalf("expected %s %q in %v", flag, value, spec.Args)
						}
					}
				}
				if count != 1 {
					t.Fatalf("expected exactly one %s in %v", flag, spec.Args)
				}
			}
		})
	}
}

func TestStagedSCDLRejectsUnsafeConfigFormats(t *testing.T) {
	source, defaults := setupSCDLTest(t)
	source.DownloadStageDir = t.TempDir()
	for _, key := range []string{"name_format", "playlist_name_format"} {
		for _, value := range []string{"/escape/{title}", "nested/../{title}", "", "-", "$HOME/{title}", "~/{title}", "Title\n  continuation", "title\n" + strings.ToUpper(key) + ": duplicate"} {
			path := writeTestSCDLConfig(t, os.Getenv("XDG_CONFIG_HOME"), "[scdl]\n"+key+" = "+value+"\n")
			_, err := New().BuildExecSpec(source, defaults, time.Minute)
			if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), key) {
				t.Errorf("expected error naming the config path and key for %q = %q, got %v", key, value, err)
			}
		}
	}
}

func TestStagedSCDLRejectsOutputRedirection(t *testing.T) {
	stage := t.TempDir()
	for _, args := range [][]string{
		{"--path", "/other"}, {"-o", "2"}, {"--name-format", "../%(title)s"},
		{"--playlist-name-format", "/other/%(title)s"},
	} {
		if _, err := stagedSCDLArgs(args, stage, stage); err == nil {
			t.Errorf("accepted unsafe scdl args %v", args)
		}
	}
	for _, args := range []string{
		"-o '/elsewhere/%(title)s'", "--paths=/elsewhere", "--output=absolute",
		"--exec 'touch /elsewhere'", "--config-locations /elsewhere/args", "--print-to-file '%(id)s' /elsewhere",
		"--write-thumbnail '--paths=/elsewhere'",
	} {
		if _, err := stagedYTDLPArgs(args, stage, "archive.txt", true, nil); err == nil {
			t.Errorf("accepted unsafe yt-dlp args %q", args)
		}
	}
}

func TestBuildExecSpecRedactsSourceURL(t *testing.T) {
	source, defaults := setupSCDLTest(t)
	source.URL = "https://fixture-user:fixture-pass@soundcloud.com/user/likes?fixture-query#fixture-fragment"
	spec, err := New().BuildExecSpec(source, defaults, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Args[1] != source.URL || strings.Contains(spec.DisplayCommand, "fixture-") || !strings.Contains(spec.DisplayCommand, "https://soundcloud.com/user/likes") {
		t.Fatalf("unexpected execution or display URL: %v / %s", spec.Args, spec.DisplayCommand)
	}
}

func TestBuildExecSpecRedactsPrivateSetSecret(t *testing.T) {
	source, defaults := setupSCDLTest(t)
	source.URL = "https://soundcloud.com/user/sets/name/s-SECRET"
	spec, err := New().BuildExecSpec(source, defaults, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Args[1] != source.URL || strings.Contains(spec.DisplayCommand, "SECRET") || !strings.Contains(spec.DisplayCommand, "/user/sets/name/s-REDACTED") {
		t.Fatalf("unexpected execution or display URL: %v / %s", spec.Args, spec.DisplayCommand)
	}
}
