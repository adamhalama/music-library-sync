package engine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/auth"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/output"
)

type fakeAdapter struct{}

func (a fakeAdapter) Kind() string                              { return "fake" }
func (a fakeAdapter) Binary() string                            { return "fakebin" }
func (a fakeAdapter) MinVersion() string                        { return "1.0.0" }
func (a fakeAdapter) RequiredEnv(source config.Source) []string { return nil }
func (a fakeAdapter) Validate(source config.Source) error       { return nil }
func (a fakeAdapter) BuildExecSpec(source config.Source, defaults config.Defaults, timeout time.Duration) (ExecSpec, error) {
	args := []string{"run", source.ID}
	if source.DownloadStageDir != "" {
		args = append(args, source.DownloadStageDir)
	}
	return ExecSpec{
		Bin:            "fakebin",
		Args:           args,
		Dir:            source.TargetDir,
		Timeout:        timeout,
		DisplayCommand: "fakebin run " + source.ID,
	}, nil
}

type noOpRunner struct{}

func (noOpRunner) Run(ctx context.Context, spec ExecSpec) ExecResult {
	return ExecResult{ExitCode: 0}
}

type execResultRunner struct {
	result ExecResult
	specs  []ExecSpec
}

func (r *execResultRunner) Run(ctx context.Context, spec ExecSpec) ExecResult {
	r.specs = append(r.specs, spec)
	return r.result
}

type captureEventEmitter struct {
	events []output.Event
}

func (e *captureEventEmitter) Emit(event output.Event) error {
	e.events = append(e.events, event)
	return nil
}

type interruptedRunnerWithArtifacts struct{}

func (interruptedRunnerWithArtifacts) Run(ctx context.Context, spec ExecSpec) ExecResult {
	_ = os.WriteFile(filepath.Join(spec.Args[2], "track.m4a.part"), []byte("partial"), 0o644)
	_ = os.WriteFile(filepath.Join(spec.Args[2], "track.m4a.ytdl"), []byte("state"), 0o644)
	_ = os.WriteFile(filepath.Join(spec.Args[2], "123456.scdl.lock"), []byte("lock"), 0o644)
	_ = os.WriteFile(filepath.Join(spec.Args[2], "track.jpg"), []byte("thumb"), 0o644)
	return ExecResult{ExitCode: 130, Interrupted: true}
}

type sequenceRunner struct {
	results []ExecResult
	specs   []ExecSpec
}

func (r *sequenceRunner) Run(ctx context.Context, spec ExecSpec) ExecResult {
	r.specs = append(r.specs, spec)
	var result ExecResult
	if len(r.results) > 0 {
		result = r.results[0]
		r.results = r.results[1:]
	}
	return fakeDeemixDownload(spec, result)
}

type freeDownloadRunner struct {
	specs      []ExecSpec
	filesByURL map[string]string
	exitByURL  map[string]int
}

func (r *freeDownloadRunner) Run(ctx context.Context, spec ExecSpec) ExecResult {
	r.specs = append(r.specs, spec)
	if len(spec.Args) == 0 {
		return ExecResult{ExitCode: 1, StderrTail: "missing url"}
	}
	sourceURL := spec.Args[len(spec.Args)-1]
	if code, ok := r.exitByURL[sourceURL]; ok && code != 0 {
		return ExecResult{ExitCode: code, StderrTail: "forced failure"}
	}
	filename := r.filesByURL[sourceURL]
	if strings.TrimSpace(filename) == "" {
		filename = "downloaded.m4a"
	}
	path := filepath.Join(spec.Dir, filename)
	if err := os.WriteFile(path, []byte("audio"), 0o644); err != nil {
		return ExecResult{ExitCode: 1, StderrTail: err.Error()}
	}
	return ExecResult{ExitCode: 0, StdoutTail: path}
}

type cacheInspectRunner struct {
	t             *testing.T
	expectSnippet string
	specs         []ExecSpec
}

func (r *cacheInspectRunner) Run(ctx context.Context, spec ExecSpec) ExecResult {
	r.specs = append(r.specs, spec)
	cachePath := filepath.Join(spec.Dir, "config", "spotify", "cache.json")
	payload, err := os.ReadFile(cachePath)
	if err != nil {
		r.t.Fatalf("read primed cache %s: %v", cachePath, err)
	}
	if !strings.Contains(string(payload), r.expectSnippet) {
		r.t.Fatalf("expected cache %s to include %q, got %q", cachePath, r.expectSnippet, string(payload))
	}
	return fakeDeemixDownload(spec, ExecResult{})
}

type observerLineRunner struct {
	stdoutLines []string
	stderrLines []string
}

func (r observerLineRunner) Run(ctx context.Context, spec ExecSpec) ExecResult {
	for _, line := range r.stdoutLines {
		for _, observer := range spec.StdoutObservers {
			observer(line)
		}
	}
	for _, line := range r.stderrLines {
		for _, observer := range spec.StderrObservers {
			observer(line)
		}
	}
	return ExecResult{ExitCode: 0}
}

type fakeSpotifyAdapter struct{}

func (a fakeSpotifyAdapter) Kind() string                              { return "spotdl" }
func (a fakeSpotifyAdapter) Binary() string                            { return "spotdl" }
func (a fakeSpotifyAdapter) MinVersion() string                        { return "4.0.0" }
func (a fakeSpotifyAdapter) RequiredEnv(source config.Source) []string { return nil }
func (a fakeSpotifyAdapter) Validate(source config.Source) error       { return nil }
func (a fakeSpotifyAdapter) BuildExecSpec(source config.Source, defaults config.Defaults, timeout time.Duration) (ExecSpec, error) {
	args := []string{"sync", source.URL}
	args = append(args, source.Adapter.ExtraArgs...)
	return ExecSpec{
		Bin:            "spotdl",
		Args:           args,
		Dir:            source.TargetDir,
		Timeout:        timeout,
		DisplayCommand: "spotdl " + strings.Join(args, " "),
	}, nil
}

type fakeDeemixAdapter struct{}

func TestSpotifyDeemixARLRejectionPreservesPublishedTrackState(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test is POSIX-specific")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := `#!/bin/sh
set -eu
state="$(dirname "$3")/state"
case "$1" in
  */1abc234def)
    grep -q '^4abc234def' "$state"
    printf 'complete' > "$3/published.mp3"
    ;;
  */2abc234def)
    grep -q '^1abc234def' "$state"
    printf 'partial' > "$3/rejected.mp3"
    printf 'Enter your ARL: ' >&2
    exec sleep 15
    ;;
  *) touch "$(dirname "$3")/unexpected"
     exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "deemix"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, "state")
	if err := os.WriteFile(statePath, []byte("9abc234def\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stageTestWrite(t, filepath.Join(dir, "local.mp3"), "existing")
	runtimeDir := filepath.Join(dir, "runtime")
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	source := config.Source{
		ID: "spotify", Type: config.SourceTypeSpotify, TargetDir: dir,
		Adapter: config.AdapterSpec{Kind: "deemix"}, DeemixRuntimeDir: runtimeDir,
	}
	plan := spotifyDeemixExecutionPlan{
		Source: source, StateWritePath: statePath,
		PlannedTrackIDs: []string{"1abc234def", "2abc234def", "3abc234def"},
		BackfillEntries: []spotifyStateBackfillEntry{{ID: "4abc234def", DisplayName: "Local track", LocalPath: "local.mp3"}},
		TrackMetadata: map[string]spotifyTrackMetadata{
			"1abc234def": {Title: "First track", Artist: "Artist"},
			"2abc234def": {Title: "Second track", Artist: "Artist"},
			"3abc234def": {Title: "Third track", Artist: "Artist"},
		},
	}
	var messages bytes.Buffer
	syncer := NewSyncer(nil, NewSubprocessRunner(nil, nil, nil), output.NewHumanEmitter(&messages, &messages, false, true))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	outcome := syncer.runSpotifyDeemix(ctx, config.Config{}, source, fakeDeemixAdapter{}, source, nil, &plan, SyncOptions{})
	if outcome.Failed != 1 || outcome.Succeeded != 0 || outcome.Interrupted ||
		!strings.Contains(messages.String(), "needs attention: Deezer ARL invalid or expired") || ctx.Err() != nil {
		t.Fatalf("expected prompt to fail the source immediately, got %+v and %s", outcome, messages.String())
	}
	wantState := "9abc234def\n\n4abc234def\ttitle=Local+track\tpath=local.mp3\n\n1abc234def\ttitle=Artist+-+First+track\tpath=published.mp3\n"
	if payload, err := os.ReadFile(statePath); err != nil || string(payload) != wantState {
		t.Fatalf("expected state for existing and published tracks only, got %q, %v", payload, err)
	}
	if payload, err := os.ReadFile(filepath.Join(dir, "published.mp3")); err != nil || string(payload) != "complete" {
		t.Fatalf("earlier publication lost: %q, %v", payload, err)
	}
	for _, name := range []string{"rejected.mp3", "unexpected", "runtime"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be absent, got %v", name, err)
		}
	}
	if stages, err := filepath.Glob(filepath.Join(dir, stagePrefix(source.ID)+"*")); err != nil || len(stages) > 0 {
		t.Fatalf("unexpected stages after ARL failure: %v, %v", stages, err)
	}
}

func (a fakeDeemixAdapter) Kind() string                              { return "deemix" }
func (a fakeDeemixAdapter) Binary() string                            { return "deemix" }
func (a fakeDeemixAdapter) MinVersion() string                        { return "0.1.0" }
func (a fakeDeemixAdapter) RequiredEnv(source config.Source) []string { return nil }
func (a fakeDeemixAdapter) Validate(source config.Source) error       { return nil }
func (a fakeDeemixAdapter) BuildExecSpec(source config.Source, defaults config.Defaults, timeout time.Duration) (ExecSpec, error) {
	args := []string{source.URL, "--path", source.DownloadStageDir}
	return ExecSpec{
		Bin:            "deemix",
		Args:           args,
		Dir:            source.TargetDir,
		Timeout:        timeout,
		DisplayCommand: "deemix " + strings.Join(args, " "),
	}, nil
}

func fakeDeemixDownload(spec ExecSpec, result ExecResult) ExecResult {
	if spec.Bin != "deemix" || result.ExitCode != 0 || result.Interrupted {
		return result
	}
	if err := os.WriteFile(filepath.Join(spec.Args[2], filepath.Base(spec.Args[0])+".flac"), []byte("complete audio"), 0o644); err != nil {
		return ExecResult{ExitCode: 1, Err: err}
	}
	return result
}

func TestNewSyncerRegistersBuiltInPlanProviders(t *testing.T) {
	syncer := NewSyncer(nil, noOpRunner{}, nil)
	for _, adapterKind := range []string{"scdl", "scdl-freedl", "deemix"} {
		if provider := syncer.PlanRegistry.ProviderFor(adapterKind); provider == nil {
			t.Errorf("expected plan provider for %q", adapterKind)
		}
	}
}

func TestSyncerSpotifyDeemixBackfillsLocalTrackWithoutRunningCommand(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "Maddix - 90s Bitch.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write local media: %v", err)
	}
	legacyStatePath := filepath.Join(stateDir, "spotify-deemix.sync.spotdl")
	if err := os.WriteFile(legacyStatePath, []byte(`{"type":"sync","songs":[]}`), 0o644); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-deemix",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/a",
				StateFile: "spotify-deemix.sync.spotdl",
				Adapter:   config.AdapterSpec{Kind: "deemix"},
			},
		},
	}

	origResolveCreds := resolveSpotifyCredentialsFn
	origResolveARL := resolveDeemixARLFn
	origSaveARL := saveDeemixARLFn
	origEnumerate := enumerateSpotifyTracksFn
	t.Cleanup(func() {
		resolveSpotifyCredentialsFn = origResolveCreds
		resolveDeemixARLFn = origResolveARL
		saveDeemixARLFn = origSaveARL
		enumerateSpotifyTracksFn = origEnumerate
	})
	resolveSpotifyCredentialsFn = func() (auth.SpotifyCredentials, error) {
		return auth.SpotifyCredentials{ClientID: "id", ClientSecret: "secret"}, nil
	}
	resolveDeemixARLFn = func() (string, error) { return "arl", nil }
	saveDeemixARLFn = func(string) error { return nil }
	enumerateSpotifyTracksFn = func(ctx context.Context, source config.Source, creds auth.SpotifyCredentials) ([]spotifyRemoteTrack, error) {
		return []spotifyRemoteTrack{
			{ID: "2GcncPaqXotQIPokzRM5pP", Title: "90s Bitch", Artist: "Maddix"},
		}, nil
	}

	runner := &sequenceRunner{}
	syncer := NewSyncer(
		map[string]Adapter{"deemix": fakeDeemixAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected successful backfill-only sync, got %+v", result)
	}
	if len(runner.specs) != 0 {
		t.Fatalf("expected no deemix executions for local backfill, got %d", len(runner.specs))
	}
	statePath := filepath.Join(stateDir, "spotify-deemix.sync.spotify")
	state, err := parseSpotifySyncState(statePath)
	if err != nil {
		t.Fatalf("parse backfilled state: %v", err)
	}
	if _, ok := state.KnownIDs["2GcncPaqXotQIPokzRM5pP"]; !ok {
		t.Fatalf("expected backfilled spotify id, got %+v", state.KnownIDs)
	}
	legacyPayload, err := os.ReadFile(legacyStatePath)
	if err != nil {
		t.Fatalf("read legacy state: %v", err)
	}
	if string(legacyPayload) != `{"type":"sync","songs":[]}` {
		t.Fatalf("legacy spotDL state was mutated: %q", string(legacyPayload))
	}
}

func TestSyncerDryRunDeterministicJSON(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "fake-source",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://example.com",
				StateFile: "fake.sync.spotdl",
				Adapter:   config.AdapterSpec{Kind: "fake"},
			},
		},
	}

	buf := &bytes.Buffer{}
	emitter := output.NewJSONEmitter(buf)
	syncer := NewSyncer(map[string]Adapter{"fake": fakeAdapter{}}, noOpRunner{}, emitter)
	fixedTime := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	syncer.Now = func() time.Time { return fixedTime }

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{DryRun: true})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("unexpected sync result: %+v", result)
	}

	if !bytes.Contains(buf.Bytes(), []byte(`"event":"sync_started"`)) {
		t.Fatalf("expected sync_started event, got %s", buf.String())
	}
	if !bytes.Contains(buf.Bytes(), []byte(`"event":"sync_finished"`)) {
		t.Fatalf("expected sync_finished event, got %s", buf.String())
	}
}

func TestSyncerEmitsNormalizedTrackEventsFromAdapterParser(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "sc-source",
				Type:      config.SourceTypeSoundCloud,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://soundcloud.com/user",
				StateFile: "sc-source.sync.scdl",
				Adapter:   config.AdapterSpec{Kind: "scdl"},
			},
		},
	}

	buf := &bytes.Buffer{}
	syncer := NewSyncer(
		map[string]Adapter{"scdl": fakeAdapter{}},
		observerLineRunner{
			stdoutLines: []string{
				"[download] Downloading item 1 of 1",
				"[download] Destination: /tmp/Track One.m4a",
				"[download] 25.0% of ~ 2.00MiB at 1.00MiB/s ETA 00:02 (frag 5/10)",
				"[download] 100% of 2.00MiB in 00:02",
			},
		},
		output.NewJSONEmitter(buf),
	)

	if _, err := syncer.Sync(context.Background(), cfg, SyncOptions{NoPreflight: true}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	out := buf.String()
	for _, token := range []string{
		`"event":"track_started"`,
		`"event":"track_progress"`,
		`"event":"track_done"`,
		`"track_name":"Track One"`,
		`"adapter_kind":"scdl"`,
	} {
		if !strings.Contains(out, token) {
			t.Fatalf("expected token %q in output, got: %s", token, out)
		}
	}
}

func TestSyncerInterruptedCleansNewPartialArtifacts(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	preexistingPart := filepath.Join(targetDir, "preexisting.part")
	if err := os.WriteFile(preexistingPart, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write preexisting part: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "sc-source",
				Type:      config.SourceTypeSoundCloud,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://soundcloud.com/user",
				StateFile: "sc-source.sync.scdl",
				Adapter:   config.AdapterSpec{Kind: "scdl"},
			},
		},
	}

	buf := &bytes.Buffer{}
	syncer := NewSyncer(
		map[string]Adapter{"scdl": fakeAdapter{}},
		interruptedRunnerWithArtifacts{},
		output.NewHumanEmitter(buf, buf, false, true),
	)
	_, err := syncer.Sync(context.Background(), cfg, SyncOptions{NoPreflight: true})
	if err == nil || err != ErrInterrupted {
		t.Fatalf("expected ErrInterrupted, got %v", err)
	}

	if _, statErr := os.Stat(filepath.Join(targetDir, "track.m4a.part")); !os.IsNotExist(statErr) {
		t.Fatalf("expected track.m4a.part to be removed, stat err=%v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(targetDir, "track.m4a.ytdl")); !os.IsNotExist(statErr) {
		t.Fatalf("expected track.m4a.ytdl to be removed, stat err=%v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(targetDir, "123456.scdl.lock")); !os.IsNotExist(statErr) {
		t.Fatalf("expected .scdl.lock to be removed, stat err=%v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(targetDir, "track.jpg")); !os.IsNotExist(statErr) {
		t.Fatalf("expected track.jpg to be removed, stat err=%v", statErr)
	}
	if _, statErr := os.Stat(preexistingPart); statErr != nil {
		t.Fatalf("expected preexisting artifact to be preserved, stat err=%v", statErr)
	}
	assertNoDownloadStages(t, targetDir)
}

func TestResolveAskOnExisting_UsesConfigWhenFlagUnset(t *testing.T) {
	source := config.Source{
		Sync: config.SyncPolicy{
			AskOnExisting: boolPtrSyncer(true),
		},
	}
	got := resolveAskOnExisting(source, SyncOptions{})
	if !got {
		t.Fatalf("expected config ask_on_existing to be respected when flag is unset")
	}
}

func TestResolveAskOnExisting_FlagOverridesConfig(t *testing.T) {
	source := config.Source{
		Sync: config.SyncPolicy{
			AskOnExisting: boolPtrSyncer(true),
		},
	}
	got := resolveAskOnExisting(source, SyncOptions{
		AskOnExisting:    false,
		AskOnExistingSet: true,
	})
	if got {
		t.Fatalf("expected explicit --ask-on-existing=false to override config true")
	}
}

func boolPtrSyncer(v bool) *bool {
	return &v
}

func TestIsGracefulBreakOnExistingStopRecognizesKnownMarker(t *testing.T) {
	source := config.Source{
		Type: config.SourceTypeSoundCloud,
		Sync: config.SyncPolicy{
			BreakOnExisting: boolPtrSyncer(true),
		},
	}
	execResult := ExecResult{
		ExitCode:   1,
		StderrTail: "yt_dlp.utils.ExistingVideoReached: Encountered a video that is already in the archive, stopping due to --break-on-existing",
	}

	if !isGracefulBreakOnExistingStop(source, nil, execResult) {
		t.Fatalf("expected graceful break-on-existing detection")
	}
}

func TestIsGracefulBreakOnExistingStopFalseWhenDisabled(t *testing.T) {
	source := config.Source{
		Type: config.SourceTypeSoundCloud,
		Sync: config.SyncPolicy{
			BreakOnExisting: boolPtrSyncer(false),
		},
	}
	execResult := ExecResult{
		ExitCode:   1,
		StderrTail: "yt_dlp.utils.ExistingVideoReached: ...",
	}

	if isGracefulBreakOnExistingStop(source, nil, execResult) {
		t.Fatalf("expected no graceful break detection when break mode is disabled")
	}
}

func TestSyncerRetriesSpotifyWithUserAuthWhenRequired(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-source",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/a",
				StateFile: "spotify-source.sync.spotdl",
				Adapter:   config.AdapterSpec{Kind: "spotdl", ExtraArgs: []string{"--headless"}},
			},
		},
	}

	runner := &sequenceRunner{
		results: []ExecResult{
			{
				ExitCode:   1,
				StderrTail: "HTTP Error ... returned 401 due to Valid user authentication required",
			},
			{
				ExitCode: 0,
			},
		},
	}
	syncer := NewSyncer(map[string]Adapter{"spotdl": fakeSpotifyAdapter{}}, runner, output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true))

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{AllowPrompt: true})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected successful retry result, got %+v", result)
	}
	if len(runner.specs) != 2 {
		t.Fatalf("expected two runner calls, got %d", len(runner.specs))
	}
	if strings.Contains(strings.Join(runner.specs[0].Args, " "), "--user-auth") {
		t.Fatalf("did not expect first run to include --user-auth")
	}
	if !strings.Contains(strings.Join(runner.specs[1].Args, " "), "--user-auth") {
		t.Fatalf("expected retry run to include --user-auth, got %v", runner.specs[1].Args)
	}
}

func TestSyncerDoesNotRetrySpotifyAuthWithoutPrompt(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-source",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/a",
				StateFile: "spotify-source.sync.spotdl",
				Adapter:   config.AdapterSpec{Kind: "spotdl", ExtraArgs: []string{"--headless"}},
			},
		},
	}

	runner := &sequenceRunner{
		results: []ExecResult{
			{
				ExitCode:   1,
				StderrTail: "HTTP Error ... returned 401 due to Valid user authentication required",
			},
		},
	}
	syncer := NewSyncer(map[string]Adapter{"spotdl": fakeSpotifyAdapter{}}, runner, output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true))

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{AllowPrompt: false})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Failed != 1 || result.Succeeded != 0 {
		t.Fatalf("expected failed source without retry, got %+v", result)
	}
	if len(runner.specs) != 1 {
		t.Fatalf("expected one runner call, got %d", len(runner.specs))
	}
}

func TestSyncerSpotifyRetryDropsHeadlessWhenBrowserChosen(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-source",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/a",
				StateFile: "spotify-source.sync.spotdl",
				Adapter:   config.AdapterSpec{Kind: "spotdl", ExtraArgs: []string{"--headless", "--print-errors"}},
			},
		},
	}

	runner := &sequenceRunner{
		results: []ExecResult{
			{
				ExitCode:   1,
				StderrTail: "HTTP Error ... returned 401 due to Valid user authentication required",
			},
			{
				ExitCode: 0,
			},
		},
	}
	syncer := NewSyncer(map[string]Adapter{"spotdl": fakeSpotifyAdapter{}}, runner, output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true))

	prompted := false
	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{
		AllowPrompt: true,
		PromptOnSpotifyAuth: func(sourceID string) (bool, error) {
			prompted = true
			return true, nil
		},
	})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected successful retry result, got %+v", result)
	}
	if !prompted {
		t.Fatalf("expected spotify auth callback to be called")
	}
	if len(runner.specs) != 2 {
		t.Fatalf("expected two runner calls, got %d", len(runner.specs))
	}
	retryArgs := runner.specs[1].Args
	retryJoined := strings.Join(retryArgs, " ")
	if !strings.Contains(retryJoined, "--user-auth") {
		t.Fatalf("expected --user-auth in retry args, got %v", retryArgs)
	}
	if strings.Contains(retryJoined, "--headless") {
		t.Fatalf("expected --headless to be removed when browser auth is chosen, got %v", retryArgs)
	}
}

func TestSyncerSpotifyRetryKeepsHeadlessWhenBrowserDeclined(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-source",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/a",
				StateFile: "spotify-source.sync.spotdl",
				Adapter:   config.AdapterSpec{Kind: "spotdl", ExtraArgs: []string{"--headless", "--print-errors"}},
			},
		},
	}

	runner := &sequenceRunner{
		results: []ExecResult{
			{
				ExitCode:   1,
				StderrTail: "HTTP Error ... returned 401 due to Valid user authentication required",
			},
			{
				ExitCode: 0,
			},
		},
	}
	syncer := NewSyncer(map[string]Adapter{"spotdl": fakeSpotifyAdapter{}}, runner, output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true))

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{
		AllowPrompt: true,
		PromptOnSpotifyAuth: func(sourceID string) (bool, error) {
			return false, nil
		},
	})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected successful retry result, got %+v", result)
	}
	if len(runner.specs) != 2 {
		t.Fatalf("expected two runner calls, got %d", len(runner.specs))
	}
	retryArgs := runner.specs[1].Args
	retryJoined := strings.Join(retryArgs, " ")
	if !strings.Contains(retryJoined, "--user-auth") {
		t.Fatalf("expected --user-auth in retry args, got %v", retryArgs)
	}
	if !strings.Contains(retryJoined, "--headless") {
		t.Fatalf("expected --headless to remain for manual auth flow, got %v", retryArgs)
	}
}

func TestIsSpotifyRateLimited(t *testing.T) {
	source := config.Source{
		Type:    config.SourceTypeSpotify,
		Adapter: config.AdapterSpec{Kind: "spotdl"},
	}
	execResult := ExecResult{
		ExitCode:   1,
		StderrTail: "Your application has reached a rate/request limit. Retry will occur after: 71747 s",
	}

	if !isSpotifyRateLimited(source, execResult) {
		t.Fatalf("expected spotify rate-limit detection to return true")
	}
}

func TestResolveSpotDLOAuthCachePath(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	cachePath := filepath.Join(tmpHome, ".spotdl", ".spotipy")
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatalf("mkdir cache dir: %v", err)
	}
	if err := os.WriteFile(cachePath, []byte("token"), 0o600); err != nil {
		t.Fatalf("write cache file: %v", err)
	}

	got, ok := resolveSpotDLOAuthCachePath()
	if !ok {
		t.Fatalf("expected cache path to be detected")
	}
	if got != "~/.spotdl/.spotipy" {
		t.Fatalf("expected normalized cache path, got %q", got)
	}
}

func TestSyncerSpotifyDeemixScanGapsExecutesPlannedTracksDeterministically(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-deemix",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/a",
				StateFile: "spotify-deemix.sync.spotify",
				Adapter:   config.AdapterSpec{Kind: "deemix"},
			},
		},
	}
	statePath := filepath.Join(stateDir, "spotify-deemix.sync.spotify")
	if err := os.WriteFile(statePath, []byte("2abc234def\n"), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "artist-2 - track-2.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write local known file: %v", err)
	}

	origResolveCreds := resolveSpotifyCredentialsFn
	origResolveARL := resolveDeemixARLFn
	origSaveARL := saveDeemixARLFn
	origEnumerate := enumerateSpotifyTracksFn
	t.Cleanup(func() {
		resolveSpotifyCredentialsFn = origResolveCreds
		resolveDeemixARLFn = origResolveARL
		saveDeemixARLFn = origSaveARL
		enumerateSpotifyTracksFn = origEnumerate
	})

	resolveSpotifyCredentialsFn = func() (auth.SpotifyCredentials, error) {
		return auth.SpotifyCredentials{ClientID: "id", ClientSecret: "secret"}, nil
	}
	resolveDeemixARLFn = func() (string, error) { return "arl", nil }
	saveDeemixARLFn = func(string) error { return nil }
	enumerateSpotifyTracksFn = func(ctx context.Context, source config.Source, creds auth.SpotifyCredentials) ([]spotifyRemoteTrack, error) {
		return []spotifyRemoteTrack{
			{ID: "1abc234def", Title: "track-1", Artist: "artist-1", Album: "album-1"},
			{ID: "2abc234def", Title: "track-2", Artist: "artist-2", Album: "album-2"},
			{ID: "3abc234def", Title: "track-3", Artist: "artist-3", Album: "album-3"},
		}, nil
	}

	runner := &sequenceRunner{results: []ExecResult{{ExitCode: 0}, {ExitCode: 0}}}
	syncer := NewSyncer(
		map[string]Adapter{"deemix": fakeDeemixAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{ScanGaps: true})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected successful deemix source run, got %+v", result)
	}
	if len(runner.specs) != 2 {
		t.Fatalf("expected two track executions, got %d", len(runner.specs))
	}
	if got := runner.specs[0].Args[0]; got != "https://open.spotify.com/track/1abc234def" {
		t.Fatalf("expected first planned track URL, got %q", got)
	}
	if got := runner.specs[1].Args[0]; got != "https://open.spotify.com/track/3abc234def" {
		t.Fatalf("expected second planned track URL, got %q", got)
	}

	payload, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	lines := spotifyStateIDsFromPayload(string(payload))
	if len(lines) < 3 || lines[len(lines)-2] != "1abc234def" || lines[len(lines)-1] != "3abc234def" {
		t.Fatalf("expected appended spotify track ids in deterministic order, got %q", string(payload))
	}
}

func TestSyncerSpotifyDeemixOldestFirstReversesPlannedTrackExecution(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-deemix",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/a",
				StateFile: "spotify-deemix.sync.spotify",
				Adapter:   config.AdapterSpec{Kind: "deemix"},
			},
		},
	}
	statePath := filepath.Join(stateDir, "spotify-deemix.sync.spotify")
	if err := os.WriteFile(statePath, []byte("2abc234def\n"), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "artist-2 - track-2.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write local known file: %v", err)
	}

	origResolveCreds := resolveSpotifyCredentialsFn
	origResolveARL := resolveDeemixARLFn
	origSaveARL := saveDeemixARLFn
	origEnumerate := enumerateSpotifyTracksFn
	t.Cleanup(func() {
		resolveSpotifyCredentialsFn = origResolveCreds
		resolveDeemixARLFn = origResolveARL
		saveDeemixARLFn = origSaveARL
		enumerateSpotifyTracksFn = origEnumerate
	})

	resolveSpotifyCredentialsFn = func() (auth.SpotifyCredentials, error) {
		return auth.SpotifyCredentials{ClientID: "id", ClientSecret: "secret"}, nil
	}
	resolveDeemixARLFn = func() (string, error) { return "arl", nil }
	saveDeemixARLFn = func(string) error { return nil }
	enumerateSpotifyTracksFn = func(ctx context.Context, source config.Source, creds auth.SpotifyCredentials) ([]spotifyRemoteTrack, error) {
		return []spotifyRemoteTrack{
			{ID: "1abc234def", Title: "track-1", Artist: "artist-1", Album: "album-1"},
			{ID: "2abc234def", Title: "track-2", Artist: "artist-2", Album: "album-2"},
			{ID: "3abc234def", Title: "track-3", Artist: "artist-3", Album: "album-3"},
		}, nil
	}

	runner := &sequenceRunner{results: []ExecResult{{ExitCode: 0}, {ExitCode: 0}}}
	syncer := NewSyncer(
		map[string]Adapter{"deemix": fakeDeemixAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{ScanGaps: true})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected successful deemix source run, got %+v", result)
	}
	if len(runner.specs) != 2 {
		t.Fatalf("expected two track executions, got %d", len(runner.specs))
	}
	if got := runner.specs[0].Args[0]; got != "https://open.spotify.com/track/1abc234def" {
		t.Fatalf("expected first planned track URL in default newest_first order, got %q", got)
	}
	if got := runner.specs[1].Args[0]; got != "https://open.spotify.com/track/3abc234def" {
		t.Fatalf("expected second planned track URL in default newest_first order, got %q", got)
	}

	payload, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	lines := spotifyStateIDsFromPayload(string(payload))
	if len(lines) < 3 || lines[len(lines)-2] != "1abc234def" || lines[len(lines)-1] != "3abc234def" {
		t.Fatalf("expected appended spotify track ids in newest_first order, got %q", string(payload))
	}
}

func TestSyncerSpotifyDeemixFailureDoesNotAppendFailedTrack(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-deemix",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/a",
				StateFile: "spotify-deemix.sync.spotify",
				Adapter:   config.AdapterSpec{Kind: "deemix"},
			},
		},
	}
	statePath := filepath.Join(stateDir, "spotify-deemix.sync.spotify")

	origResolveCreds := resolveSpotifyCredentialsFn
	origResolveARL := resolveDeemixARLFn
	origSaveARL := saveDeemixARLFn
	origEnumerate := enumerateSpotifyTracksFn
	t.Cleanup(func() {
		resolveSpotifyCredentialsFn = origResolveCreds
		resolveDeemixARLFn = origResolveARL
		saveDeemixARLFn = origSaveARL
		enumerateSpotifyTracksFn = origEnumerate
	})

	resolveSpotifyCredentialsFn = func() (auth.SpotifyCredentials, error) {
		return auth.SpotifyCredentials{ClientID: "id", ClientSecret: "secret"}, nil
	}
	resolveDeemixARLFn = func() (string, error) { return "arl", nil }
	saveDeemixARLFn = func(string) error { return nil }
	enumerateSpotifyTracksFn = func(ctx context.Context, source config.Source, creds auth.SpotifyCredentials) ([]spotifyRemoteTrack, error) {
		return []spotifyRemoteTrack{
			{ID: "1abc234def", Title: "track-1", Artist: "artist-1", Album: "album-1"},
			{ID: "2abc234def", Title: "track-2", Artist: "artist-2", Album: "album-2"},
		}, nil
	}

	runner := &sequenceRunner{results: []ExecResult{{ExitCode: 0}, {ExitCode: 1}}}
	syncer := NewSyncer(
		map[string]Adapter{"deemix": fakeDeemixAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{ScanGaps: true})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Failed != 1 || result.Succeeded != 0 {
		t.Fatalf("expected failed deemix source when one track fails, got %+v", result)
	}
	if len(runner.specs) != 2 {
		t.Fatalf("expected two track executions before source failure, got %d", len(runner.specs))
	}

	state, err := parseSpotifySyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if len(state.KnownIDs) != 1 {
		t.Fatalf("expected only successful track to be appended, got %+v", state.KnownIDs)
	}
	if _, ok := state.KnownIDs["1abc234def"]; !ok {
		t.Fatalf("expected successful track id to be present in state")
	}
	if _, ok := state.KnownIDs["2abc234def"]; ok {
		t.Fatalf("did not expect failed track id to be appended")
	}
}

func TestSyncerSpotifyDeemixUnavailableTrackIsSkippedAndNotAppended(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-deemix",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/a",
				StateFile: "spotify-deemix.sync.spotify",
				Adapter:   config.AdapterSpec{Kind: "deemix"},
			},
		},
	}
	statePath := filepath.Join(stateDir, "spotify-deemix.sync.spotify")

	origResolveCreds := resolveSpotifyCredentialsFn
	origResolveARL := resolveDeemixARLFn
	origSaveARL := saveDeemixARLFn
	origEnumerate := enumerateSpotifyTracksFn
	t.Cleanup(func() {
		resolveSpotifyCredentialsFn = origResolveCreds
		resolveDeemixARLFn = origResolveARL
		saveDeemixARLFn = origSaveARL
		enumerateSpotifyTracksFn = origEnumerate
	})

	resolveSpotifyCredentialsFn = func() (auth.SpotifyCredentials, error) {
		return auth.SpotifyCredentials{ClientID: "id", ClientSecret: "secret"}, nil
	}
	resolveDeemixARLFn = func() (string, error) { return "arl", nil }
	saveDeemixARLFn = func(string) error { return nil }
	enumerateSpotifyTracksFn = func(ctx context.Context, source config.Source, creds auth.SpotifyCredentials) ([]spotifyRemoteTrack, error) {
		return []spotifyRemoteTrack{
			{ID: "1abc234def", Title: "Missing Song", Artist: "Regent", Album: "album-1"},
			{ID: "2abc234def", Title: "Available Song", Artist: "Regent", Album: "album-2"},
		}, nil
	}

	runner := &sequenceRunner{results: []ExecResult{
		{
			ExitCode:   0,
			StderrTail: "GWAPIError: Track unavailable on Deezer\nat GW.api_call (/snapshot/cli/dist/main.cjs)",
		},
		{ExitCode: 0},
	}}
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	syncer := NewSyncer(
		map[string]Adapter{"deemix": fakeDeemixAdapter{}},
		runner,
		output.NewHumanEmitter(stdout, stderr, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{ScanGaps: true})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected source to succeed with skipped unavailable track, got %+v", result)
	}
	if len(runner.specs) != 2 {
		t.Fatalf("expected both planned tracks to execute, got %d", len(runner.specs))
	}
	if !strings.Contains(stdout.String(), "[spotify-deemix] [skip] 1abc234def (Regent - Missing Song) (unavailable-on-deezer)") {
		t.Fatalf("expected normalized unavailable skip event, got stdout=%s stderr=%s", stdout.String(), stderr.String())
	}

	state, err := parseSpotifySyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if _, ok := state.KnownIDs["1abc234def"]; ok {
		t.Fatalf("did not expect unavailable track id in state")
	}
	if _, ok := state.KnownIDs["2abc234def"]; !ok {
		t.Fatalf("expected available track id in state, got %+v", state.KnownIDs)
	}
}

func TestSCDLClientIDFailureMessageInvalidConfiguredClientID(t *testing.T) {
	message, ok := scdlClientIDFailureMessage(
		config.Source{
			ID:      "soundcloud-likes",
			Type:    config.SourceTypeSoundCloud,
			Adapter: config.AdapterSpec{Kind: "scdl"},
		},
		ExecResult{
			ExitCode: 1,
			StderrTail: strings.Join([]string{
				"[scdl] Invalid client_id specified by --client-id argument. Using a dynamically generated client_id",
				"soundcloud.exceptions.ClientIDGenerationError: Could not find client_id in script 'https://a-v2.sndcdn.com/assets/0-0d70f4c9.js'",
			}, "\n"),
		},
	)
	if !ok {
		t.Fatalf("expected client-id failure to be detected")
	}
	if !strings.Contains(message, "rejected the configured SCDL_CLIENT_ID") {
		t.Fatalf("unexpected message: %q", message)
	}
}

func TestSCDLClientIDFailureMessageAutomaticGenerationOnly(t *testing.T) {
	message, ok := scdlClientIDFailureMessage(
		config.Source{
			ID:      "soundcloud-likes",
			Type:    config.SourceTypeSoundCloud,
			Adapter: config.AdapterSpec{Kind: "scdl"},
		},
		ExecResult{
			ExitCode:   1,
			StderrTail: "soundcloud.exceptions.ClientIDGenerationError: Could not find client_id in script 'https://a-v2.sndcdn.com/assets/0-0d70f4c9.js'",
		},
	)
	if !ok {
		t.Fatalf("expected automatic client-id generation failure to be detected")
	}
	if !strings.Contains(message, "could not generate a SoundCloud client_id automatically") {
		t.Fatalf("unexpected message: %q", message)
	}
}

func TestSyncerSpotifyDeemixSkipsSubprocessWhenNoDownloadsPlanned(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-deemix",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/a",
				StateFile: "spotify-deemix.sync.spotify",
				Adapter:   config.AdapterSpec{Kind: "deemix"},
			},
		},
	}
	statePath := filepath.Join(stateDir, "spotify-deemix.sync.spotify")
	if err := os.WriteFile(statePath, []byte("1abc234def\n"), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(targetDir, "artist-1 - track-1.mp3"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write local known file: %v", err)
	}

	origResolveCreds := resolveSpotifyCredentialsFn
	origResolveARL := resolveDeemixARLFn
	origSaveARL := saveDeemixARLFn
	origEnumerate := enumerateSpotifyTracksFn
	t.Cleanup(func() {
		resolveSpotifyCredentialsFn = origResolveCreds
		resolveDeemixARLFn = origResolveARL
		saveDeemixARLFn = origSaveARL
		enumerateSpotifyTracksFn = origEnumerate
	})

	resolveSpotifyCredentialsFn = func() (auth.SpotifyCredentials, error) {
		return auth.SpotifyCredentials{ClientID: "id", ClientSecret: "secret"}, nil
	}
	resolveDeemixARLFn = func() (string, error) { return "arl", nil }
	saveDeemixARLFn = func(string) error { return nil }
	enumerateSpotifyTracksFn = func(ctx context.Context, source config.Source, creds auth.SpotifyCredentials) ([]spotifyRemoteTrack, error) {
		// The downloaded track is the newest one, so break mode plans nothing.
		return []spotifyRemoteTrack{
			{ID: "2abc234def", Title: "track-2", Artist: "artist-2", Album: "album-2", Position: 1},
			{ID: "1abc234def", Title: "track-1", Artist: "artist-1", Album: "album-1", Position: 2},
		}, nil
	}

	runner := &sequenceRunner{}
	syncer := NewSyncer(
		map[string]Adapter{"deemix": fakeDeemixAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected source to be marked up-to-date, got %+v", result)
	}
	if len(runner.specs) != 0 {
		t.Fatalf("expected no subprocess calls when planned_download_count=0, got %d", len(runner.specs))
	}
}

func TestSyncerSpotifyDeemixTreatsZeroExitTypeErrorAsFailure(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-deemix",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/a",
				StateFile: "spotify-deemix.sync.spotify",
				Adapter:   config.AdapterSpec{Kind: "deemix"},
			},
		},
	}
	statePath := filepath.Join(stateDir, "spotify-deemix.sync.spotify")

	origResolveCreds := resolveSpotifyCredentialsFn
	origResolveARL := resolveDeemixARLFn
	origSaveARL := saveDeemixARLFn
	origEnumerate := enumerateSpotifyTracksFn
	t.Cleanup(func() {
		resolveSpotifyCredentialsFn = origResolveCreds
		resolveDeemixARLFn = origResolveARL
		saveDeemixARLFn = origSaveARL
		enumerateSpotifyTracksFn = origEnumerate
	})

	resolveSpotifyCredentialsFn = func() (auth.SpotifyCredentials, error) {
		return auth.SpotifyCredentials{ClientID: "id", ClientSecret: "secret"}, nil
	}
	resolveDeemixARLFn = func() (string, error) { return "arl", nil }
	saveDeemixARLFn = func(string) error { return nil }
	enumerateSpotifyTracksFn = func(ctx context.Context, source config.Source, creds auth.SpotifyCredentials) ([]spotifyRemoteTrack, error) {
		return []spotifyRemoteTrack{
			{ID: "1abc234def", Title: "track-1", Artist: "artist-1", Album: "album-1"},
		}, nil
	}

	runner := &sequenceRunner{results: []ExecResult{{
		ExitCode:   0,
		StderrTail: "TypeError: Cannot read properties of undefined (reading 'error')\n    at SpotifyPlugin.getTrack (/snapshot/cli/dist/main.cjs)",
	}}}
	syncer := NewSyncer(
		map[string]Adapter{"deemix": fakeDeemixAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{ScanGaps: true})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Failed != 1 || result.Succeeded != 0 {
		t.Fatalf("expected deemix source failure on spotify plugin exception, got %+v", result)
	}

	if _, statErr := os.Stat(statePath); !os.IsNotExist(statErr) {
		t.Fatalf("expected state file to remain untouched on upstream exception, stat=%v", statErr)
	}
}

func TestSyncerSpotifyDeemixTrackURLNoPreflightPrimesCacheAndAppendsState(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	const trackID = "3n3Ppam7vgaVa1iaRUc9Lp"
	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-deemix-track",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/track/" + trackID,
				StateFile: "spotify-deemix-track.sync.spotify",
				Adapter:   config.AdapterSpec{Kind: "deemix"},
			},
		},
	}
	statePath := filepath.Join(stateDir, "spotify-deemix-track.sync.spotify")

	origResolveCreds := resolveSpotifyCredentialsFn
	origResolveARL := resolveDeemixARLFn
	origSaveARL := saveDeemixARLFn
	origEnumerate := enumerateSpotifyTracksFn
	origFetchTrackMetadata := fetchSpotifyTrackMetadataFn
	t.Cleanup(func() {
		resolveSpotifyCredentialsFn = origResolveCreds
		resolveDeemixARLFn = origResolveARL
		saveDeemixARLFn = origSaveARL
		enumerateSpotifyTracksFn = origEnumerate
		fetchSpotifyTrackMetadataFn = origFetchTrackMetadata
	})

	resolveSpotifyCredentialsFn = func() (auth.SpotifyCredentials, error) {
		return auth.SpotifyCredentials{ClientID: "id", ClientSecret: "secret"}, nil
	}
	resolveDeemixARLFn = func() (string, error) { return "arl", nil }
	saveDeemixARLFn = func(string) error { return nil }
	enumerateSpotifyTracksFn = func(ctx context.Context, source config.Source, creds auth.SpotifyCredentials) ([]spotifyRemoteTrack, error) {
		t.Fatalf("did not expect preflight enumeration for --no-preflight track run")
		return nil, nil
	}
	fetchSpotifyTrackMetadataFn = func(ctx context.Context, id string) (spotifyTrackMetadata, error) {
		if id != trackID {
			t.Fatalf("unexpected metadata lookup id: %q", id)
		}
		return spotifyTrackMetadata{
			Title:  "Mr. Brightside",
			Artist: "The Killers",
			Album:  "Hot Fuss",
		}, nil
	}

	runner := &cacheInspectRunner{t: t, expectSnippet: "Mr. Brightside"}
	syncer := NewSyncer(
		map[string]Adapter{"deemix": fakeDeemixAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{NoPreflight: true})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected successful source run, got %+v", result)
	}
	if len(runner.specs) != 1 {
		t.Fatalf("expected one deemix execution, got %d", len(runner.specs))
	}
	if got := runner.specs[0].Args[0]; got != "https://open.spotify.com/track/"+trackID {
		t.Fatalf("unexpected track execution arg: %q", got)
	}

	state, err := parseSpotifySyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if _, ok := state.KnownIDs[trackID]; !ok {
		t.Fatalf("expected track id to be appended to state, got %+v", state.KnownIDs)
	}
	if got := state.Entries[trackID].DisplayName; got != "The Killers - Mr. Brightside" {
		t.Fatalf("expected state title from the per-track lookup, got %q", got)
	}
}

func TestSyncerSpotifyDeemixNoPreflightPlaylistUsesPageEnumeration(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-deemix-playlist",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/3yp4tiwWn1r0FE7jtvWhbb",
				StateFile: "spotify-deemix-playlist.sync.spotify",
				Adapter:   config.AdapterSpec{Kind: "deemix"},
			},
		},
	}
	statePath := filepath.Join(stateDir, "spotify-deemix-playlist.sync.spotify")

	origResolveCreds := resolveSpotifyCredentialsFn
	origResolveARL := resolveDeemixARLFn
	origSaveARL := saveDeemixARLFn
	origEnumerate := enumerateSpotifyTracksFn
	origEnumerateViaPage := enumerateSpotifyViaPageFn
	origFetchTrackMetadata := fetchSpotifyTrackMetadataFn
	t.Cleanup(func() {
		resolveSpotifyCredentialsFn = origResolveCreds
		resolveDeemixARLFn = origResolveARL
		saveDeemixARLFn = origSaveARL
		enumerateSpotifyTracksFn = origEnumerate
		enumerateSpotifyViaPageFn = origEnumerateViaPage
		fetchSpotifyTrackMetadataFn = origFetchTrackMetadata
	})

	resolveSpotifyCredentialsFn = func() (auth.SpotifyCredentials, error) {
		return auth.SpotifyCredentials{ClientID: "id", ClientSecret: "secret"}, nil
	}
	resolveDeemixARLFn = func() (string, error) { return "arl", nil }
	saveDeemixARLFn = func(string) error { return nil }
	enumerateSpotifyTracksFn = func(ctx context.Context, source config.Source, creds auth.SpotifyCredentials) ([]spotifyRemoteTrack, error) {
		t.Fatalf("did not expect spotify api preflight enumeration for --no-preflight run")
		return nil, nil
	}
	enumerateSpotifyViaPageFn = func(ctx context.Context, playlistID string) ([]spotifyRemoteTrack, error) {
		if playlistID != "3yp4tiwWn1r0FE7jtvWhbb" {
			t.Fatalf("unexpected playlist id: %q", playlistID)
		}
		return []spotifyRemoteTrack{
			{ID: "41gXFhitx4whS6PsoXREzy", Title: "Permean", Artist: "Regent", Album: "Permean"},
			{ID: "5onvWxBJehSONyspmnrvhD", Title: "Encoder", Artist: "Regent", Album: "Encoder"},
		}, nil
	}
	fetchSpotifyTrackMetadataFn = func(ctx context.Context, id string) (spotifyTrackMetadata, error) {
		t.Fatalf("did not expect network metadata fetch when page metadata is already available")
		return spotifyTrackMetadata{}, nil
	}

	runner := &sequenceRunner{results: []ExecResult{{ExitCode: 0}, {ExitCode: 0}}}
	syncer := NewSyncer(
		map[string]Adapter{"deemix": fakeDeemixAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{NoPreflight: true})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected successful source run, got %+v", result)
	}
	if len(runner.specs) != 2 {
		t.Fatalf("expected two deemix executions, got %d", len(runner.specs))
	}
	if got := runner.specs[0].Args[0]; got != "https://open.spotify.com/track/41gXFhitx4whS6PsoXREzy" {
		t.Fatalf("unexpected first track arg: %q", got)
	}
	if got := runner.specs[1].Args[0]; got != "https://open.spotify.com/track/5onvWxBJehSONyspmnrvhD" {
		t.Fatalf("unexpected second track arg: %q", got)
	}

	state, err := parseSpotifySyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if _, ok := state.KnownIDs["41gXFhitx4whS6PsoXREzy"]; !ok {
		t.Fatalf("expected first id in state, got %+v", state.KnownIDs)
	}
	if _, ok := state.KnownIDs["5onvWxBJehSONyspmnrvhD"]; !ok {
		t.Fatalf("expected second id in state, got %+v", state.KnownIDs)
	}
}

func TestSyncerSpotifyDeemixFailsClearlyWhenARLMissingAndPromptsDisabled(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-deemix",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/a",
				StateFile: "spotify-deemix.sync.spotify",
				Adapter:   config.AdapterSpec{Kind: "deemix"},
			},
		},
	}

	origResolveCreds := resolveSpotifyCredentialsFn
	origResolveARL := resolveDeemixARLFn
	origSaveARL := saveDeemixARLFn
	origEnumerate := enumerateSpotifyTracksFn
	t.Cleanup(func() {
		resolveSpotifyCredentialsFn = origResolveCreds
		resolveDeemixARLFn = origResolveARL
		saveDeemixARLFn = origSaveARL
		enumerateSpotifyTracksFn = origEnumerate
	})

	resolveSpotifyCredentialsFn = func() (auth.SpotifyCredentials, error) {
		return auth.SpotifyCredentials{ClientID: "id", ClientSecret: "secret"}, nil
	}
	resolveDeemixARLFn = func() (string, error) { return "", auth.ErrDeemixARLNotFound }
	saveDeemixARLFn = func(string) error { return nil }
	enumerateSpotifyTracksFn = func(ctx context.Context, source config.Source, creds auth.SpotifyCredentials) ([]spotifyRemoteTrack, error) {
		t.Fatalf("did not expect preflight enumeration when ARL is missing")
		return nil, nil
	}

	runner := &sequenceRunner{}
	syncer := NewSyncer(
		map[string]Adapter{"deemix": fakeDeemixAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{AllowPrompt: false})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.DependencyFailures != 1 || result.Failed != 1 || result.Succeeded != 0 {
		t.Fatalf("expected dependency failure for missing ARL, got %+v", result)
	}
	if len(runner.specs) != 0 {
		t.Fatalf("expected no runner calls when ARL is missing, got %d", len(runner.specs))
	}
}

func TestSpotifyTrackDisplayName(t *testing.T) {
	metadata := map[string]spotifyTrackMetadata{
		"41gXFhitx4whS6PsoXREzy": {Title: "Permean", Artist: "Regent"},
		"5onvWxBJehSONyspmnrvhD": {Title: "Encoder"},
	}

	if got := spotifyTrackDisplayName("41gXFhitx4whS6PsoXREzy", metadata); got != "Regent - Permean" {
		t.Fatalf("unexpected display name with artist: %q", got)
	}
	if got := spotifyTrackDisplayName("5onvWxBJehSONyspmnrvhD", metadata); got != "Encoder" {
		t.Fatalf("unexpected display name without artist: %q", got)
	}
	if got := spotifyTrackDisplayName("missing", metadata); got != "" {
		t.Fatalf("expected empty display name for missing id, got %q", got)
	}
}

func TestSyncerSpotifyDeemixPlansKnownGapsWhenKnownTracksAreMissingLocally(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-deemix-stale-state",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/a",
				StateFile: "spotify-deemix-stale-state.sync.spotify",
				Adapter:   config.AdapterSpec{Kind: "deemix"},
			},
		},
	}
	statePath := filepath.Join(stateDir, "spotify-deemix-stale-state.sync.spotify")
	if err := os.WriteFile(statePath, []byte("1abc234def\n"), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}

	origResolveCreds := resolveSpotifyCredentialsFn
	origResolveARL := resolveDeemixARLFn
	origSaveARL := saveDeemixARLFn
	origEnumerate := enumerateSpotifyTracksFn
	t.Cleanup(func() {
		resolveSpotifyCredentialsFn = origResolveCreds
		resolveDeemixARLFn = origResolveARL
		saveDeemixARLFn = origSaveARL
		enumerateSpotifyTracksFn = origEnumerate
	})

	resolveSpotifyCredentialsFn = func() (auth.SpotifyCredentials, error) {
		return auth.SpotifyCredentials{ClientID: "id", ClientSecret: "secret"}, nil
	}
	resolveDeemixARLFn = func() (string, error) { return "arl", nil }
	saveDeemixARLFn = func(string) error { return nil }
	enumerateSpotifyTracksFn = func(ctx context.Context, source config.Source, creds auth.SpotifyCredentials) ([]spotifyRemoteTrack, error) {
		return []spotifyRemoteTrack{
			{ID: "1abc234def", Title: "track-1", Artist: "artist-1", Album: "album-1"},
			{ID: "2abc234def", Title: "track-2", Artist: "artist-2", Album: "album-2"},
		}, nil
	}

	runner := &sequenceRunner{results: []ExecResult{{ExitCode: 0}, {ExitCode: 0}}}
	syncer := NewSyncer(
		map[string]Adapter{"deemix": fakeDeemixAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected successful source run, got %+v", result)
	}
	if len(runner.specs) != 2 {
		t.Fatalf("expected stale state detection to re-plan all tracks, got %d exec(s)", len(runner.specs))
	}

	state, err := parseSpotifySyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if _, ok := state.KnownIDs["1abc234def"]; !ok {
		t.Fatalf("expected first id in state, got %+v", state.KnownIDs)
	}
	if _, ok := state.KnownIDs["2abc234def"]; !ok {
		t.Fatalf("expected second id in state, got %+v", state.KnownIDs)
	}
}

func TestSyncerSoundCloudFreeDLRunsSeparateFlowAndUpdatesStateArchive(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	downloadsDir := filepath.Join(tmp, "downloads")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	if err := os.MkdirAll(downloadsDir, 0o755); err != nil {
		t.Fatalf("mkdir downloads: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "sc-free",
				Type:      config.SourceTypeSoundCloud,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://soundcloud.com/user",
				StateFile: "sc-free.sync.scdl",
				Adapter:   config.AdapterSpec{Kind: "scdl-freedl"},
			},
		},
	}

	origEnumerate := enumerateSoundCloudTracksFn
	origFetchFree := fetchSoundCloudFreeDownloadMetadataFn
	origApplyMetadata := applySoundCloudTrackMetadataFn
	origOpenBrowser := openURLInBrowserFn
	origDetectBrowserDownload := detectBrowserDownloadedFileFn
	origBrowserDownloadsDir := browserDownloadsDirFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksFn = origEnumerate
		fetchSoundCloudFreeDownloadMetadataFn = origFetchFree
		applySoundCloudTrackMetadataFn = origApplyMetadata
		openURLInBrowserFn = origOpenBrowser
		detectBrowserDownloadedFileFn = origDetectBrowserDownload
		browserDownloadsDirFn = origBrowserDownloadsDir
	})

	tracks := []soundCloudRemoteTrack{
		{ID: "111", Title: "Track One", URL: "https://soundcloud.com/a/one"},
		{ID: "222", Title: "Track Two", URL: "https://soundcloud.com/a/two"},
	}
	enumerateSoundCloudTracksFn = func(ctx context.Context, source config.Source) ([]soundCloudRemoteTrack, error) {
		return tracks, nil
	}
	fetchSoundCloudFreeDownloadMetadataFn = func(ctx context.Context, track soundCloudRemoteTrack) (soundCloudFreeDownloadMetadata, error) {
		return soundCloudFreeDownloadMetadata{
			ID:            track.ID,
			Title:         track.Title,
			Artist:        "Artist " + track.ID,
			SoundCloudURL: track.URL,
			PurchaseURL:   "https://hypeddit.com/pichi/" + track.ID,
		}, nil
	}
	applySoundCloudTrackMetadataFn = func(ctx context.Context, filePath string, metadata soundCloudFreeDownloadMetadata) error {
		return nil
	}
	browserDownloadsDirFn = func() (string, error) {
		return downloadsDir, nil
	}
	openedURLs := make([]string, 0, len(tracks))
	openURLInBrowserFn = func(ctx context.Context, rawURL string) error {
		openedURLs = append(openedURLs, rawURL)
		return nil
	}
	detectBrowserDownloadedFileFn = func(ctx context.Context, dir string, before map[string]mediaFileSnapshot, timeout time.Duration, metadata soundCloudFreeDownloadMetadata) (string, error) {
		path := filepath.Join(dir, "track-"+metadata.ID+".wav")
		if err := os.WriteFile(path, []byte("audio"), 0o644); err != nil {
			return "", err
		}
		return path, nil
	}

	runner := &freeDownloadRunner{}
	syncer := NewSyncer(
		map[string]Adapter{"scdl-freedl": fakeAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected successful source run, got %+v", result)
	}
	if len(openedURLs) != 2 {
		t.Fatalf("expected browser handoff for both tracks, got %d opens", len(openedURLs))
	}
	if len(runner.specs) != 0 {
		t.Fatalf("expected no yt-dlp subprocess runs in browser handoff flow, got %d", len(runner.specs))
	}

	statePath := filepath.Join(stateDir, "sc-free.sync.scdl")
	state, err := parseSoundCloudSyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if _, ok := state.ByID["111"]; !ok {
		t.Fatalf("expected id 111 in state, got %+v", state.ByID)
	}
	if _, ok := state.ByID["222"]; !ok {
		t.Fatalf("expected id 222 in state, got %+v", state.ByID)
	}

	archivePath, err := config.ResolveArchiveFile(stateDir, "archive.txt", "sc-free")
	if err != nil {
		t.Fatalf("resolve archive path: %v", err)
	}
	archiveKnown, err := parseSoundCloudArchive(archivePath)
	if err != nil {
		t.Fatalf("parse archive: %v", err)
	}
	if _, ok := archiveKnown["111"]; !ok {
		t.Fatalf("expected id 111 in archive, got %+v", archiveKnown)
	}
	if _, ok := archiveKnown["222"]; !ok {
		t.Fatalf("expected id 222 in archive, got %+v", archiveKnown)
	}
}

func TestSyncerSoundCloudFreeDLOldestFirstReversesBrowserHandoffOrder(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	downloadsDir := filepath.Join(tmp, "downloads")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	if err := os.MkdirAll(downloadsDir, 0o755); err != nil {
		t.Fatalf("mkdir downloads: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "sc-free",
				Type:      config.SourceTypeSoundCloud,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://soundcloud.com/user",
				StateFile: "sc-free.sync.scdl",
				Adapter:   config.AdapterSpec{Kind: "scdl-freedl"},
			},
		},
	}

	origEnumerate := enumerateSoundCloudTracksFn
	origFetchFree := fetchSoundCloudFreeDownloadMetadataFn
	origApplyMetadata := applySoundCloudTrackMetadataFn
	origOpenBrowser := openURLInBrowserFn
	origDetectBrowserDownload := detectBrowserDownloadedFileFn
	origBrowserDownloadsDir := browserDownloadsDirFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksFn = origEnumerate
		fetchSoundCloudFreeDownloadMetadataFn = origFetchFree
		applySoundCloudTrackMetadataFn = origApplyMetadata
		openURLInBrowserFn = origOpenBrowser
		detectBrowserDownloadedFileFn = origDetectBrowserDownload
		browserDownloadsDirFn = origBrowserDownloadsDir
	})

	tracks := []soundCloudRemoteTrack{
		{ID: "111", Title: "Track One", URL: "https://soundcloud.com/a/one"},
		{ID: "222", Title: "Track Two", URL: "https://soundcloud.com/a/two"},
		{ID: "333", Title: "Track Three", URL: "https://soundcloud.com/a/three"},
	}
	enumerateSoundCloudTracksFn = func(ctx context.Context, source config.Source) ([]soundCloudRemoteTrack, error) {
		return tracks, nil
	}
	fetchSoundCloudFreeDownloadMetadataFn = func(ctx context.Context, track soundCloudRemoteTrack) (soundCloudFreeDownloadMetadata, error) {
		return soundCloudFreeDownloadMetadata{
			ID:            track.ID,
			Title:         track.Title,
			Artist:        "Artist " + track.ID,
			SoundCloudURL: track.URL,
			PurchaseURL:   "https://hypeddit.com/pichi/" + track.ID,
		}, nil
	}
	applySoundCloudTrackMetadataFn = func(ctx context.Context, filePath string, metadata soundCloudFreeDownloadMetadata) error {
		return nil
	}
	browserDownloadsDirFn = func() (string, error) {
		return downloadsDir, nil
	}
	openedURLs := make([]string, 0, len(tracks))
	openURLInBrowserFn = func(ctx context.Context, rawURL string) error {
		openedURLs = append(openedURLs, rawURL)
		return nil
	}
	detectBrowserDownloadedFileFn = func(ctx context.Context, dir string, before map[string]mediaFileSnapshot, timeout time.Duration, metadata soundCloudFreeDownloadMetadata) (string, error) {
		path := filepath.Join(dir, "track-"+metadata.ID+".wav")
		if err := os.WriteFile(path, []byte("audio"), 0o644); err != nil {
			return "", err
		}
		return path, nil
	}

	runner := &freeDownloadRunner{}
	syncer := NewSyncer(
		map[string]Adapter{"scdl-freedl": fakeAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected successful source run, got %+v", result)
	}
	wantOpened := []string{
		"https://hypeddit.com/pichi/111",
		"https://hypeddit.com/pichi/222",
		"https://hypeddit.com/pichi/333",
	}
	if !reflect.DeepEqual(openedURLs, wantOpened) {
		t.Fatalf("expected newest_first browser handoff order %v, got %v", wantOpened, openedURLs)
	}
}

func TestSyncerSoundCloudFreeDLSkipsUnsupportedFreeDownloadHost(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "sc-free",
				Type:      config.SourceTypeSoundCloud,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://soundcloud.com/user",
				StateFile: "sc-free.sync.scdl",
				Adapter:   config.AdapterSpec{Kind: "scdl-freedl"},
			},
		},
	}

	origEnumerate := enumerateSoundCloudTracksFn
	origFetchFree := fetchSoundCloudFreeDownloadMetadataFn
	origApplyMetadata := applySoundCloudTrackMetadataFn
	origOpenBrowser := openURLInBrowserFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksFn = origEnumerate
		fetchSoundCloudFreeDownloadMetadataFn = origFetchFree
		applySoundCloudTrackMetadataFn = origApplyMetadata
		openURLInBrowserFn = origOpenBrowser
	})

	enumerateSoundCloudTracksFn = func(ctx context.Context, source config.Source) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{
			{ID: "111", Title: "Track One", URL: "https://soundcloud.com/a/one"},
		}, nil
	}
	fetchSoundCloudFreeDownloadMetadataFn = func(ctx context.Context, track soundCloudRemoteTrack) (soundCloudFreeDownloadMetadata, error) {
		return soundCloudFreeDownloadMetadata{
			ID:            track.ID,
			Title:         track.Title,
			Artist:        "Artist " + track.ID,
			SoundCloudURL: track.URL,
			PurchaseURL:   "https://example.com/freedl/" + track.ID,
		}, nil
	}
	applySoundCloudTrackMetadataFn = func(ctx context.Context, filePath string, metadata soundCloudFreeDownloadMetadata) error {
		return nil
	}
	browserOpened := false
	openURLInBrowserFn = func(ctx context.Context, rawURL string) error {
		browserOpened = true
		return nil
	}

	runner := &freeDownloadRunner{}
	syncer := NewSyncer(
		map[string]Adapter{"scdl-freedl": fakeAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected successful source run with unsupported-host skip, got %+v", result)
	}
	if browserOpened {
		t.Fatalf("did not expect browser handoff for unsupported host")
	}
	if len(runner.specs) != 0 {
		t.Fatalf("expected no yt-dlp subprocess runs for unsupported host skip, got %d", len(runner.specs))
	}

	statePath := filepath.Join(stateDir, "sc-free.sync.scdl")
	state, err := parseSoundCloudSyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if len(state.ByID) != 0 {
		t.Fatalf("did not expect state entries for unsupported-host skips, got %+v", state.ByID)
	}
}

func TestSyncerSoundCloudFreeDLSkipsTracksWithoutFreeLink(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "sc-free",
				Type:      config.SourceTypeSoundCloud,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://soundcloud.com/user",
				StateFile: "sc-free.sync.scdl",
				Adapter:   config.AdapterSpec{Kind: "scdl-freedl"},
			},
		},
	}

	origEnumerate := enumerateSoundCloudTracksFn
	origFetchFree := fetchSoundCloudFreeDownloadMetadataFn
	origApplyMetadata := applySoundCloudTrackMetadataFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksFn = origEnumerate
		fetchSoundCloudFreeDownloadMetadataFn = origFetchFree
		applySoundCloudTrackMetadataFn = origApplyMetadata
	})

	enumerateSoundCloudTracksFn = func(ctx context.Context, source config.Source) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{
			{ID: "111", Title: "Track One", URL: "https://soundcloud.com/a/one"},
		}, nil
	}
	fetchSoundCloudFreeDownloadMetadataFn = func(ctx context.Context, track soundCloudRemoteTrack) (soundCloudFreeDownloadMetadata, error) {
		return soundCloudFreeDownloadMetadata{}, errSoundCloudNoFreeDownloadLink
	}
	applySoundCloudTrackMetadataFn = func(ctx context.Context, filePath string, metadata soundCloudFreeDownloadMetadata) error {
		return nil
	}

	runner := &freeDownloadRunner{}
	syncer := NewSyncer(
		map[string]Adapter{"scdl-freedl": fakeAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected successful source run with skip, got %+v", result)
	}
	if len(runner.specs) != 0 {
		t.Fatalf("expected no subprocess runs when no free link is available, got %d", len(runner.specs))
	}

	statePath := filepath.Join(stateDir, "sc-free.sync.scdl")
	state, err := parseSoundCloudSyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if len(state.ByID) != 0 {
		t.Fatalf("did not expect state entries for skipped tracks, got %+v", state.ByID)
	}
}

func TestSyncerSoundCloudSCDLDoesNotDeleteKnownGapIfAdapterDoesNotRewriteState(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "scdl-gap",
				Type:      config.SourceTypeSoundCloud,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://soundcloud.com/gap",
				StateFile: "scdl-gap.sync.scdl",
				Adapter:   config.AdapterSpec{Kind: "scdl"},
			},
		},
	}

	statePath := filepath.Join(stateDir, "scdl-gap.sync.scdl")
	if err := os.WriteFile(statePath, []byte("soundcloud gap-a missing-a.m4a\n"), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	archivePath := filepath.Join(stateDir, "scdl-gap.archive.txt")
	if err := os.WriteFile(archivePath, []byte("soundcloud gap-a\n"), 0o644); err != nil {
		t.Fatalf("write archive: %v", err)
	}

	origEnumerate := enumerateSoundCloudTracksFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksFn = origEnumerate
	})
	enumerateSoundCloudTracksFn = func(ctx context.Context, source config.Source) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{{ID: "gap-a", Title: "Gap A"}}, nil
	}

	syncer := NewSyncer(
		map[string]Adapter{"scdl": fakeAdapter{}},
		noOpRunner{},
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("unexpected sync result: %+v", result)
	}

	state, err := parseSoundCloudSyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if _, ok := state.ByID["gap-a"]; !ok {
		t.Fatalf("expected known gap to remain in state, got %+v", state.ByID)
	}
	archive, err := parseSoundCloudArchive(archivePath)
	if err != nil {
		t.Fatalf("parse archive: %v", err)
	}
	if _, ok := archive["gap-a"]; !ok {
		t.Fatalf("expected known gap to remain in archive, got %+v", archive)
	}
}

func TestSyncerSoundCloudFreeDLUsesBrowserFallbackForHypeddit(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	downloadsDir := filepath.Join(tmp, "downloads")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	if err := os.MkdirAll(downloadsDir, 0o755); err != nil {
		t.Fatalf("mkdir downloads: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "sc-free",
				Type:      config.SourceTypeSoundCloud,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://soundcloud.com/user",
				StateFile: "sc-free.sync.scdl",
				Adapter:   config.AdapterSpec{Kind: "scdl-freedl"},
			},
		},
	}

	origEnumerate := enumerateSoundCloudTracksFn
	origFetchFree := fetchSoundCloudFreeDownloadMetadataFn
	origApplyMetadata := applySoundCloudTrackMetadataFn
	origOpenBrowser := openURLInBrowserFn
	origDetectBrowserDownload := detectBrowserDownloadedFileFn
	origBrowserDownloadsDir := browserDownloadsDirFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksFn = origEnumerate
		fetchSoundCloudFreeDownloadMetadataFn = origFetchFree
		applySoundCloudTrackMetadataFn = origApplyMetadata
		openURLInBrowserFn = origOpenBrowser
		detectBrowserDownloadedFileFn = origDetectBrowserDownload
		browserDownloadsDirFn = origBrowserDownloadsDir
	})

	enumerateSoundCloudTracksFn = func(ctx context.Context, source config.Source) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{
			{ID: "111", Title: "PICHI - BO FUNK [FREE DL]", URL: "https://soundcloud.com/a/one"},
		}, nil
	}
	fetchSoundCloudFreeDownloadMetadataFn = func(ctx context.Context, track soundCloudRemoteTrack) (soundCloudFreeDownloadMetadata, error) {
		return soundCloudFreeDownloadMetadata{
			ID:            track.ID,
			Title:         track.Title,
			Artist:        "PICHI",
			SoundCloudURL: track.URL,
			PurchaseURL:   "https://hypeddit.com/pichi/pichibofunk",
		}, nil
	}
	applySoundCloudTrackMetadataFn = func(ctx context.Context, filePath string, metadata soundCloudFreeDownloadMetadata) error {
		return nil
	}
	browserDownloadsDirFn = func() (string, error) {
		return downloadsDir, nil
	}
	browserOpened := false
	openURLInBrowserFn = func(ctx context.Context, rawURL string) error {
		browserOpened = true
		return nil
	}
	downloadedPath := filepath.Join(downloadsDir, "MASTER BOFUNK.wav")
	detectBrowserDownloadedFileFn = func(ctx context.Context, dir string, before map[string]mediaFileSnapshot, timeout time.Duration, metadata soundCloudFreeDownloadMetadata) (string, error) {
		if err := os.WriteFile(downloadedPath, []byte("audio"), 0o644); err != nil {
			return "", err
		}
		return downloadedPath, nil
	}

	runner := &freeDownloadRunner{}
	syncer := NewSyncer(
		map[string]Adapter{"scdl-freedl": fakeAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected successful source run, got %+v", result)
	}
	if !browserOpened {
		t.Fatalf("expected browser handoff to be used for hypeddit URL")
	}
	if len(runner.specs) != 0 {
		t.Fatalf("expected no yt-dlp subprocess run for hypeddit URL, got %d", len(runner.specs))
	}

	statePath := filepath.Join(stateDir, "sc-free.sync.scdl")
	state, err := parseSoundCloudSyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if _, ok := state.ByID["111"]; !ok {
		t.Fatalf("expected downloaded id in state, got %+v", state.ByID)
	}
}

func TestSyncerSoundCloudFreeDLSkipsHypedditTimeoutAndContinues(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	downloadsDir := filepath.Join(tmp, "downloads")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	if err := os.MkdirAll(downloadsDir, 0o755); err != nil {
		t.Fatalf("mkdir downloads: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "sc-free",
				Type:      config.SourceTypeSoundCloud,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://soundcloud.com/user",
				StateFile: "sc-free.sync.scdl",
				Adapter:   config.AdapterSpec{Kind: "scdl-freedl"},
			},
		},
	}

	origEnumerate := enumerateSoundCloudTracksFn
	origFetchFree := fetchSoundCloudFreeDownloadMetadataFn
	origApplyMetadata := applySoundCloudTrackMetadataFn
	origOpenBrowser := openURLInBrowserFn
	origDetectBrowserDownload := detectBrowserDownloadedFileFn
	origBrowserDownloadsDir := browserDownloadsDirFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksFn = origEnumerate
		fetchSoundCloudFreeDownloadMetadataFn = origFetchFree
		applySoundCloudTrackMetadataFn = origApplyMetadata
		openURLInBrowserFn = origOpenBrowser
		detectBrowserDownloadedFileFn = origDetectBrowserDownload
		browserDownloadsDirFn = origBrowserDownloadsDir
	})

	enumerateSoundCloudTracksFn = func(ctx context.Context, source config.Source) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{
			{ID: "111", Title: "Stuck Track", URL: "https://soundcloud.com/a/stuck"},
			{ID: "222", Title: "Good Track", URL: "https://soundcloud.com/a/good"},
		}, nil
	}
	fetchSoundCloudFreeDownloadMetadataFn = func(ctx context.Context, track soundCloudRemoteTrack) (soundCloudFreeDownloadMetadata, error) {
		return soundCloudFreeDownloadMetadata{
			ID:            track.ID,
			Title:         track.Title,
			Artist:        "Artist " + track.ID,
			SoundCloudURL: track.URL,
			PurchaseURL:   "https://hypeddit.com/pichi/" + track.ID,
		}, nil
	}
	applySoundCloudTrackMetadataFn = func(ctx context.Context, filePath string, metadata soundCloudFreeDownloadMetadata) error {
		return nil
	}
	browserDownloadsDirFn = func() (string, error) {
		return downloadsDir, nil
	}
	openURLInBrowserFn = func(ctx context.Context, rawURL string) error {
		return nil
	}
	detectBrowserDownloadedFileFn = func(ctx context.Context, dir string, before map[string]mediaFileSnapshot, timeout time.Duration, metadata soundCloudFreeDownloadMetadata) (string, error) {
		if metadata.ID == "111" {
			return "", errBrowserDownloadIdleTimeout
		}
		path := filepath.Join(dir, "good-track.aif")
		if err := os.WriteFile(path, []byte("audio"), 0o644); err != nil {
			return "", err
		}
		return path, nil
	}

	runner := &freeDownloadRunner{}
	syncer := NewSyncer(
		map[string]Adapter{"scdl-freedl": fakeAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Succeeded != 1 || result.Failed != 0 {
		t.Fatalf("expected source run to continue after hypeddit timeout skip, got %+v", result)
	}
	if len(runner.specs) != 0 {
		t.Fatalf("expected no yt-dlp subprocess run for browser flow, got %d", len(runner.specs))
	}

	statePath := filepath.Join(stateDir, "sc-free.sync.scdl")
	state, err := parseSoundCloudSyncState(statePath)
	if err != nil {
		t.Fatalf("parse state: %v", err)
	}
	if _, ok := state.ByID["111"]; ok {
		t.Fatalf("did not expect timed-out id in state, got %+v", state.ByID)
	}
	if _, ok := state.ByID["222"]; !ok {
		t.Fatalf("expected successful id in state, got %+v", state.ByID)
	}

	stuckLogPath := filepath.Join(stateDir, "sc-free.freedl-stuck.jsonl")
	stuckPayload, err := os.ReadFile(stuckLogPath)
	if err != nil {
		t.Fatalf("read stuck log: %v", err)
	}
	if !strings.Contains(string(stuckPayload), `"track_id":"111"`) {
		t.Fatalf("expected stuck log to include timed-out track id, got: %s", string(stuckPayload))
	}
	if !strings.Contains(string(stuckPayload), `"stage":"browser-wait-timeout"`) {
		t.Fatalf("expected stuck log timeout stage, got: %s", string(stuckPayload))
	}
}

func TestSyncerSoundCloudFreeDLWritesStuckLogOnBrowserLaunchFailure(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "sc-free",
				Type:      config.SourceTypeSoundCloud,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://soundcloud.com/user",
				StateFile: "sc-free.sync.scdl",
				Adapter:   config.AdapterSpec{Kind: "scdl-freedl"},
			},
		},
	}

	origEnumerate := enumerateSoundCloudTracksFn
	origFetchFree := fetchSoundCloudFreeDownloadMetadataFn
	origOpenBrowser := openURLInBrowserFn
	origBrowserDownloadsDir := browserDownloadsDirFn
	t.Cleanup(func() {
		enumerateSoundCloudTracksFn = origEnumerate
		fetchSoundCloudFreeDownloadMetadataFn = origFetchFree
		openURLInBrowserFn = origOpenBrowser
		browserDownloadsDirFn = origBrowserDownloadsDir
	})

	enumerateSoundCloudTracksFn = func(ctx context.Context, source config.Source) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{
			{ID: "111", Title: "Launch Fail", URL: "https://soundcloud.com/a/launch-fail"},
		}, nil
	}
	fetchSoundCloudFreeDownloadMetadataFn = func(ctx context.Context, track soundCloudRemoteTrack) (soundCloudFreeDownloadMetadata, error) {
		return soundCloudFreeDownloadMetadata{
			ID:            track.ID,
			Title:         track.Title,
			Artist:        "Artist " + track.ID,
			SoundCloudURL: track.URL,
			PurchaseURL:   "https://hypeddit.com/pichi/" + track.ID,
		}, nil
	}
	browserDownloadsDirFn = func() (string, error) {
		return filepath.Join(tmp, "downloads"), nil
	}
	openURLInBrowserFn = func(ctx context.Context, rawURL string) error {
		return errors.New("launch failed")
	}

	runner := &freeDownloadRunner{}
	syncer := NewSyncer(
		map[string]Adapter{"scdl-freedl": fakeAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Failed != 1 {
		t.Fatalf("expected one failed source, got %+v", result)
	}

	stuckLogPath := filepath.Join(stateDir, "sc-free.freedl-stuck.jsonl")
	stuckPayload, err := os.ReadFile(stuckLogPath)
	if err != nil {
		t.Fatalf("read stuck log: %v", err)
	}
	if !strings.Contains(string(stuckPayload), `"track_id":"111"`) {
		t.Fatalf("expected stuck log to include launch-failed track id, got: %s", string(stuckPayload))
	}
	if !strings.Contains(string(stuckPayload), `"stage":"browser-launch"`) {
		t.Fatalf("expected stuck log launch stage, got: %s", string(stuckPayload))
	}
}

func TestSyncerSoundCloudFreeDLRequiresPreflight(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "sc-free",
				Type:      config.SourceTypeSoundCloud,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://soundcloud.com/user",
				StateFile: "sc-free.sync.scdl",
				Adapter:   config.AdapterSpec{Kind: "scdl-freedl"},
			},
		},
	}

	runner := &freeDownloadRunner{}
	syncer := NewSyncer(
		map[string]Adapter{"scdl-freedl": fakeAdapter{}},
		runner,
		output.NewHumanEmitter(&bytes.Buffer{}, &bytes.Buffer{}, false, true),
	)

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{NoPreflight: true})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Failed != 1 || result.Succeeded != 0 {
		t.Fatalf("expected preflight requirement failure, got %+v", result)
	}
	if len(runner.specs) != 0 {
		t.Fatalf("expected no free-download subprocess execution when preflight is disabled")
	}
}

func spotifyStateIDsFromPayload(payload string) []string {
	lines := strings.Split(payload, "\n")
	ids := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		id, _ := parseSpotifyStateLine(trimmed)
		if id == "" {
			continue
		}
		ids = append(ids, id)
	}
	return ids
}

func TestSyncerCommandFailureEmitsNormalizedFailureDiagnostics(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
		Sources: []config.Source{
			{
				ID:        "spotify-source",
				Type:      config.SourceTypeSpotify,
				Enabled:   true,
				TargetDir: targetDir,
				URL:       "https://open.spotify.com/playlist/test",
				StateFile: "spotify-source.sync.spotdl",
				Adapter:   config.AdapterSpec{Kind: "fake"},
			},
		},
	}

	runner := &execResultRunner{result: ExecResult{
		ExitCode:   23,
		StdoutTail: strings.Repeat("o", 64),
		StderrTail: strings.Repeat("e", 64),
	}}
	emitter := &captureEventEmitter{}
	syncer := NewSyncer(map[string]Adapter{"fake": fakeAdapter{}}, runner, emitter)
	syncer.Now = func() time.Time { return time.Date(2026, 3, 19, 12, 0, 0, 0, time.UTC) }

	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if result.Failed != 1 {
		t.Fatalf("expected one failed source, got %+v", result)
	}

	var failureEvent *output.Event
	for i := range emitter.events {
		if emitter.events[i].Event == output.EventSourceFailed && emitter.events[i].Level == output.LevelError {
			failureEvent = &emitter.events[i]
		}
	}
	if failureEvent == nil {
		t.Fatalf("expected normalized source_failed event, got %+v", emitter.events)
	}

	if got := failureEvent.Details["adapter_kind"]; got != "fake" {
		t.Fatalf("expected adapter_kind=fake, got %#v", got)
	}
	if got := failureEvent.Details["command"]; got != "fakebin run spotify-source" {
		t.Fatalf("unexpected command detail %#v", got)
	}
	if got := failureEvent.Details["exit_code"]; got != 23 {
		t.Fatalf("unexpected exit code detail %#v", got)
	}
	if got := failureEvent.Details["failure_message"]; got != failureEvent.Message {
		t.Fatalf("expected failure_message mirror, got %#v", got)
	}
	if got := failureEvent.Details["source_id"]; got != "spotify-source" {
		t.Fatalf("expected source_id detail, got %#v", got)
	}
	if _, ok := failureEvent.Details["stdout_tail"]; !ok {
		t.Fatalf("expected stdout_tail detail, got %+v", failureEvent.Details)
	}
	if _, ok := failureEvent.Details["stderr_tail"]; !ok {
		t.Fatalf("expected stderr_tail detail, got %+v", failureEvent.Details)
	}
	logPath, ok := failureEvent.Details["failure_log_path"].(string)
	if !ok || logPath == "" {
		t.Fatalf("expected failure_log_path detail, got %+v", failureEvent.Details)
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("expected persisted failure log at %s: %v", logPath, err)
	}
}

func TestRunGenericAdapterBreakOnExistingEmitsStructuredStopDetails(t *testing.T) {
	tmp := t.TempDir()
	targetDir := filepath.Join(tmp, "target")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	cfg := config.Config{
		Version: 1,
		Defaults: config.Defaults{
			StateDir:              stateDir,
			ArchiveFile:           "archive.txt",
			Threads:               1,
			ContinueOnError:       true,
			CommandTimeoutSeconds: 900,
		},
	}
	source := config.Source{
		ID:        "soundcloud-likes",
		Type:      config.SourceTypeSoundCloud,
		Enabled:   true,
		TargetDir: targetDir,
		URL:       "https://soundcloud.com/user/likes",
		StateFile: "soundcloud-likes.sync.scdl",
		Adapter:   config.AdapterSpec{Kind: "fake"},
	}

	runner := &execResultRunner{result: ExecResult{
		ExitCode:   1,
		Duration:   2 * time.Second,
		StderrTail: "yt_dlp.utils.ExistingVideoReached: Encountered a video that is already in the archive, stopping due to --break-on-existing",
	}}
	emitter := &captureEventEmitter{}
	syncer := NewSyncer(map[string]Adapter{"fake": fakeAdapter{}}, runner, emitter)
	syncer.Now = func() time.Time { return time.Date(2026, 3, 19, 12, 0, 0, 0, time.UTC) }

	outcome := syncer.runGenericAdapter(context.Background(), cfg, source, fakeAdapter{}, source, nil, nil, soundCloudStateSwap{}, DownloadOrderNewestFirst, SyncOptions{})
	if outcome.Failed != 0 || outcome.Succeeded != 1 {
		t.Fatalf("expected graceful break-on-existing success, got %+v", outcome)
	}

	var finishedEvent *output.Event
	for i := range emitter.events {
		if emitter.events[i].Event == output.EventSourceFinished {
			finishedEvent = &emitter.events[i]
		}
	}
	if finishedEvent == nil {
		t.Fatalf("expected source_finished stop event, got %+v", emitter.events)
	}
	if got := finishedEvent.Details["stop_reason"]; got != "break_on_existing" {
		t.Fatalf("expected stop_reason=break_on_existing, got %#v", got)
	}
	if got := finishedEvent.Details["stopped_on_existing"]; got != true {
		t.Fatalf("expected stopped_on_existing=true, got %#v", got)
	}
	if got := finishedEvent.Details["adapter_kind"]; got != "fake" {
		t.Fatalf("expected adapter_kind=fake, got %#v", got)
	}
	if !strings.Contains(finishedEvent.Message, "stopped at first existing track (break_on_existing)") {
		t.Fatalf("unexpected stop message %q", finishedEvent.Message)
	}
}

func TestSyncerRedactsSourceURLInEventsAndFailureLog(t *testing.T) {
	const base = "https://fixture-user:fixture-pass@open.spotify.com/playlist/a"
	const raw = base + "?token=fixture-query#fixture-fragment"
	const display = "https://open.spotify.com/playlist/a"
	cfg := config.Config{
		Defaults: config.Defaults{StateDir: t.TempDir(), ArchiveFile: "archive.txt", Threads: 1},
		Sources: []config.Source{{
			ID: "spotify-test", Enabled: true, Type: config.SourceTypeSpotify, TargetDir: t.TempDir(), URL: raw,
			StateFile: "test.sync.spotdl", Adapter: config.AdapterSpec{Kind: "spotdl"},
		}},
	}
	runner := &execResultRunner{result: ExecResult{
		ExitCode: 23, Err: errors.New("failed: " + raw), StdoutTail: "fetch " + base, StderrTail: "failed: " + raw,
	}}
	var jsonOutput bytes.Buffer
	events := &captureEventEmitter{}
	syncer := NewSyncer(map[string]Adapter{"spotdl": fakeSpotifyAdapter{}}, runner, output.NewMultiEmitter(events, output.NewJSONEmitter(&jsonOutput)))
	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if err != nil || result.Failed != 1 {
		t.Fatalf("expected one command failure, got %+v, %v", result, err)
	}
	if len(runner.specs) != 1 || runner.specs[0].Args[1] != raw {
		t.Fatal("execution URL changed")
	}
	if redact := runner.specs[0].RedactOutput; redact == nil || redact("fetch "+raw) != "fetch "+display {
		t.Fatal("runner output would expose the source URL")
	}
	var started, failed bool
	for _, event := range events.events {
		switch event.Event {
		case output.EventSourceStarted:
			started = true
			if !strings.Contains(event.Message, display) || event.Details["command"] != "spotdl sync "+display {
				t.Fatalf("unexpected start event: %+v", event)
			}
		case output.EventSourceFailed:
			failed = true
			if event.Details["error"] != "failed: "+display || event.Details["stderr_tail"] != "failed: "+display || event.Details["stdout_tail"] != "fetch "+display {
				t.Fatalf("unexpected failure event: %+v", event)
			}
		}
	}
	if !started || !failed {
		t.Fatal("missing source events")
	}
	log, err := os.ReadFile(filepath.Join(cfg.Defaults.StateDir, "sync-failures.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{jsonOutput.String(), string(log)} {
		if strings.Contains(data, "fixture-") || !strings.Contains(data, display) {
			t.Fatalf("unexpected diagnostic output: %s", data)
		}
	}
}

func TestPreflightErrorsRedactSourceURLs(t *testing.T) {
	for _, raw := range []string{"https://fixture-user:fixture-pass@example.test/invalid?fixture-query#fixture-fragment", "https://fixture-user:fixture-pass@example.test/%zz"} {
		if _, err := resolveSpotifyPlaylistID(raw); err == nil || strings.Contains(err.Error(), "fixture-") {
			t.Fatalf("unexpected Spotify preflight error: %v", err)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "yt-dlp"), []byte("#!/bin/sh\necho \"$@\" >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	source := config.Source{URL: "https://fixture-user:fixture-pass@soundcloud.com/user/likes?fixture-query#fixture-fragment"}
	_, ordinary := enumerateSoundCloudTracksWithLimit(context.Background(), source, 0)
	_, streaming := StreamSoundCloudTracks(context.Background(), source, 0, nil)
	for _, err := range []error{ordinary, streaming} {
		if err == nil || strings.Contains(err.Error(), "fixture-") || strings.Count(err.Error(), "https://soundcloud.com/user/likes") != 2 {
			t.Fatalf("unexpected SoundCloud preflight error: %v", err)
		}
	}
}

func TestSyncerRedactsPrivateSoundCloudSecrets(t *testing.T) {
	const raw = "https://soundcloud.com/user/sets/name/s-SECRET"
	const display = "https://soundcloud.com/user/sets/name/s-REDACTED"
	cfg := config.Config{
		Defaults: config.Defaults{StateDir: t.TempDir(), ArchiveFile: "archive.txt", Threads: 1},
		Sources: []config.Source{{
			ID: "set", Enabled: true, Type: config.SourceTypeSoundCloud, TargetDir: t.TempDir(), URL: raw,
			StateFile: "set.sync.scdl", Adapter: config.AdapterSpec{Kind: "private-set"},
		}},
	}
	runner := &execResultRunner{result: ExecResult{
		ExitCode: 23, Err: errors.New("failed: " + raw),
		StdoutTail: "[soundcloud] user/track/s-SECRET2: Downloading info JSON",
		StderrTail: "ERROR: [soundcloud:set] user/sets/name/s-SECRET: HTTP Error 404",
	}}
	var human, jsonOutput bytes.Buffer
	syncer := NewSyncer(map[string]Adapter{"private-set": fakeSpotifyAdapter{}}, runner,
		output.NewMultiEmitter(output.NewHumanEmitter(&human, &human, false, true), output.NewJSONEmitter(&jsonOutput)))
	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{NoPreflight: true})
	if err != nil || result.Failed != 1 {
		t.Fatalf("expected one command failure, got %+v, %v", result, err)
	}
	if len(runner.specs) != 1 || !slices.Contains(runner.specs[0].Args, raw) {
		t.Fatalf("execution URL changed: %+v", runner.specs)
	}
	if redact := runner.specs[0].RedactOutput; redact == nil || redact("fetch "+raw) != "fetch "+display {
		t.Fatal("runner output would expose the private link")
	}
	log, err := os.ReadFile(filepath.Join(cfg.Defaults.StateDir, "sync-failures.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"human": human.String(), "JSON": jsonOutput.String(), "failure log": string(log)} {
		if strings.Contains(data, "SECRET") || !strings.Contains(data, display) {
			t.Errorf("unexpected %s output: %s", name, data)
		}
	}
}

func TestSoundCloudPreflightErrorsRedactPrivateSecrets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\necho \"$@\" >&2\necho 'ERROR: [soundcloud:set] user/sets/name/s-SECRET: 404' >&2\necho 'token %73-MYSECRET' >&2\necho 'form+s-MYSECRET `s-MYSECRET`' >&2\nprintf '%s\\n' 'esc \\x1b[31ms-MYSECRET' 'json \\u001b[31ms-MYSECRET' >&2\nprintf 'colon \\033[38:5:1ms-MYSECRET\\n' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "yt-dlp"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	source := config.Source{URL: "https://soundcloud.com/user/sets/name/s-SECRET"}
	_, ordinary := enumerateSoundCloudTracksWithLimit(context.Background(), source, 0)
	_, streaming := StreamSoundCloudTracks(context.Background(), source, 0, nil)
	for _, err := range []error{ordinary, streaming} {
		if err == nil || strings.Contains(err.Error(), "SECRET") || strings.Count(err.Error(), "/s-REDACTED") != 3 || !strings.Contains(err.Error(), "token s-REDACTED") || !strings.Contains(err.Error(), "form+s-REDACTED `s-REDACTED`") {
			t.Fatalf("unexpected SoundCloud preflight error: %v", err)
		}
	}
}
