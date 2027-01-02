package engine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/output"
)

func TestSoundCloudAppendOnlyRefusesUnsafeModesBeforePlanning(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		args       []string
		opts       SyncOptions
	}{
		{name: "free download", kind: "scdl-freedl"},
		{name: "no preflight", kind: "scdl", opts: SyncOptions{NoPreflight: true}},
		{name: "overwrite", kind: "scdl", args: []string{"--overwrite"}},
		{name: "custom ytdlp", kind: "scdl", args: []string{"--yt-dlp-args", "--exec arbitrary"}},
		{name: "custom path", kind: "scdl", args: []string{"--path", "/tmp/elsewhere"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.Defaults.StateDir = t.TempDir()
			cfg.Sources = []config.Source{{ID: "sample", Type: config.SourceTypeSoundCloud, Enabled: true, TargetDir: filepath.Join(t.TempDir(), "target"), URL: "https://soundcloud.com/example", StateFile: "source.scdl", Sync: config.SyncPolicy{AppendOnly: true}, Adapter: config.AdapterSpec{Kind: tc.kind, ExtraArgs: tc.args}}}
			old := enumerateSoundCloudTracksFn
			enumerateSoundCloudTracksFn = func(context.Context, config.Source) ([]soundCloudRemoteTrack, error) {
				t.Fatal("unsafe source reached enumeration")
				return nil, nil
			}
			defer func() { enumerateSoundCloudTracksFn = old }()
			runner := &execResultRunner{}
			emitter := &captureEventEmitter{}
			syncer := NewSyncer(map[string]Adapter{tc.kind: fakeAdapter{}}, runner, emitter)
			result, err := syncer.Sync(context.Background(), cfg, tc.opts)
			if err != nil || result.Failed != 1 || len(runner.specs) != 0 {
				t.Fatalf("unsafe mode did not fail closed: %+v %v", result, err)
			}
			found := false
			for _, event := range emitter.events {
				if strings.Contains(event.Message, "append_only") {
					found = true
				}
			}
			if !found {
				t.Fatal("no actionable append-only error emitted")
			}
		})
	}
}

func TestPublishAppendOnlySoundCloudTrackRefusesCollisionsAndEscapes(t *testing.T) {
	for _, mode := range []string{"existing file", "existing symlink", "staged symlink", "outside stage"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			stage, target := filepath.Join(root, "stage"), filepath.Join(root, "target")
			if err := os.Mkdir(stage, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(target, 0o755); err != nil {
				t.Fatal(err)
			}
			oldFile := filepath.Join(target, "old.m4a")
			if err := os.WriteFile(oldFile, []byte("old audio"), 0o644); err != nil {
				t.Fatal(err)
			}
			statePath, archivePath := filepath.Join(root, "state"), filepath.Join(root, "archive")
			for _, path := range []string{statePath, archivePath} {
				if err := os.WriteFile(path, []byte("original\r\n\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(stage, "new.m4a")
			if mode == "staged symlink" {
				if err := os.Symlink(oldFile, path); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(path, []byte("new audio"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "existing file":
				if err := os.WriteFile(filepath.Join(target, "new.m4a"), []byte("existing collision"), 0o644); err != nil {
					t.Fatal(err)
				}
			case "existing symlink":
				if err := os.Symlink(oldFile, filepath.Join(target, "new.m4a")); err != nil {
					t.Fatal(err)
				}
			case "outside stage":
				path = oldFile
			}
			err := publishAppendOnlySoundCloudTrack(stage, target, statePath, archivePath, soundCloudSyncEntry{ID: "301", FilePath: path})
			if err == nil {
				t.Fatal("unsafe publish succeeded")
			}
			for _, path := range []string{statePath, archivePath} {
				want := []byte("original\r\n\n")
				if path == archivePath && (mode == "existing file" || mode == "existing symlink") {
					want = append(want, []byte("soundcloud 301\n")...)
				}
				payload, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(payload, want) {
					t.Fatalf("state = %q, want %q: %v", payload, want, err)
				}
			}
			payload, err := os.ReadFile(oldFile)
			if err != nil || string(payload) != "old audio" {
				t.Fatalf("original file changed: %q %v", payload, err)
			}
			if mode == "existing file" {
				payload, err := os.ReadFile(filepath.Join(target, "new.m4a"))
				if err != nil || string(payload) != "existing collision" {
					t.Fatalf("collision overwritten: %q %v", payload, err)
				}
			}
		})
	}
}

func TestAppendSoundCloudPreservingLinesKeepsUnterminatedBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	before := []byte("# comment\r\n\n  soundcloud 101 old.m4a")
	if err := os.WriteFile(path, before, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := appendSoundCloudPreservingLines(path, "soundcloud 301 new.m4a\n"); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, append(append([]byte{}, before...), []byte("\nsoundcloud 301 new.m4a\n")...)) {
		t.Fatalf("prefix changed: %q %v", after, err)
	}
}

func TestSoundCloudPreflightPreservesExplicitResourceURL(t *testing.T) {
	for _, path := range []string{"/example/likes", "/example/sets/sample", "/example/track"} {
		source := config.Source{URL: "https://soundcloud.com" + path, Adapter: config.AdapterSpec{ExtraArgs: []string{"-f"}}}
		if got := effectiveSoundCloudListURL(source); got != source.URL {
			t.Fatalf("explicit resource rewritten: %q", got)
		}
	}
}

func TestSCDLAppendOnlyPlanCannotSelectKnownGaps(t *testing.T) {
	root := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Defaults.StateDir = root
	source := config.Source{ID: "sample", Type: config.SourceTypeSoundCloud, StateFile: "state", TargetDir: root, Sync: config.SyncPolicy{AppendOnly: true}, Adapter: config.AdapterSpec{Kind: "scdl"}}
	if err := os.WriteFile(filepath.Join(root, "state"), []byte("soundcloud 101 missing.m4a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tracks := []SoundCloudRemoteTrack{{ID: "301", Title: "New", URL: "https://soundcloud.com/example/301"}, {ID: "101", Title: "Changed", URL: "https://soundcloud.com/example/101"}}
	plan, err := NewSCDLPlanProvider().BuildWithTracks(context.Background(), cfg, source, SyncOptions{}, tracks)
	if err != nil {
		t.Fatal(err)
	}
	rows := plan.Rows()
	if rows[1].Toggleable || rows[1].Status != PlanRowAlreadyDownloaded {
		t.Fatalf("known gap can be selected: %+v", rows[1])
	}
	manifest, err := BuildExecutionManifest(source.ID, rows, []int{1}, DownloadOrderOldestFirst)
	if err != nil {
		t.Fatal(err)
	}
	execution, err := plan.ApplySelection(manifest, PlanApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if execution.SourceForExec.StateFile != filepath.Join(root, "state") || execution.StateSwap.TempSyncPath != "" || execution.StateSwap.TempArchivePath != "" {
		t.Fatalf("append-only plan entered rewriting state swap: %+v", execution)
	}
}

func TestPublishAppendOnlySoundCloudTrackRecordsAbsolutePublishedPath(t *testing.T) {
	root := t.TempDir()
	stage, target := filepath.Join(root, "stage"), filepath.Join(root, "target")
	for _, dir := range []string{stage, target} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(stage, "New Track.m4a"), []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	state, archive := filepath.Join(root, "state"), filepath.Join(root, "archive")
	before := "soundcloud 101 /music/Old Track.m4a\r\n"
	if err := os.WriteFile(state, []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := publishAppendOnlySoundCloudTrack(stage, target, state, archive, soundCloudSyncEntry{ID: "202", FilePath: "New Track.m4a"}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(state)
	want := before + "soundcloud 202 " + filepath.Join(target, "New Track.m4a") + "\n"
	if err != nil || string(got) != want {
		t.Fatalf("state = %q, want %q: %v", got, want, err)
	}
	parsed, err := parseSoundCloudSyncState(state)
	if err != nil || parsed.ByID["202"].FilePath != filepath.Join(target, "New Track.m4a") {
		t.Fatalf("published path did not round trip: %+v %v", parsed, err)
	}
}

func TestPublishAppendOnlySoundCloudTrackKeepsArchiveWhenStateAppendFails(t *testing.T) {
	root := t.TempDir()
	stage, target := filepath.Join(root, "stage"), filepath.Join(root, "target")
	state, archive := filepath.Join(root, "state"), filepath.Join(root, "archive")
	for _, dir := range []string{stage, target, state} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(stage, "New Track.m4a"), []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := publishAppendOnlySoundCloudTrack(stage, target, state, archive, soundCloudSyncEntry{ID: "202", FilePath: "New Track.m4a"}); err == nil {
		t.Fatal("expected state append to fail")
	}
	if _, err := os.Stat(filepath.Join(target, "New Track.m4a")); err != nil {
		t.Fatalf("file was not published before state append failed: %v", err)
	}
	if err := os.Remove(state); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.Defaults.StateDir = root
	cfg.Defaults.ArchiveFile = archive
	source := config.Source{ID: "sample", Type: config.SourceTypeSoundCloud, StateFile: "state", TargetDir: target, Sync: config.SyncPolicy{AppendOnly: true}, Adapter: config.AdapterSpec{Kind: "scdl"}}
	tracks := []SoundCloudRemoteTrack{{ID: "202", Title: "Changed Title", URL: "https://soundcloud.com/example/202"}}
	plan, err := NewSCDLPlanProvider().BuildWithTracks(context.Background(), cfg, source, SyncOptions{}, tracks)
	if err != nil {
		t.Fatal(err)
	}
	row := plan.Rows()[0]
	if row.Toggleable || row.SelectedByDefault || row.Status != PlanRowAlreadyDownloaded {
		t.Fatalf("published ID can be downloaded again: %+v", row)
	}
}

func TestAppendOnlyOutputRedactsTrackAndPlaylistSecrets(t *testing.T) {
	t.Run("readable link", func(t *testing.T) {
		testAppendOnlyRedaction(t, "https://soundcloud.com/user/track/s-TRACK", "token s-REDACTED, s-REDACTED",
			"rejected s-REDACTED", "token s-REDACTED", "token s-REDACTED from s-REDACTED")
	})
	// The token cannot be read from this link, so no output is safe to show.
	t.Run("excessively encoded link", func(t *testing.T) {
		testAppendOnlyRedaction(t, "https://soundcloud.com/user/track?secret_token=%"+strings.Repeat("25", 8)+"73-TRACK", output.HiddenText,
			output.HiddenText, output.HiddenText, output.HiddenText)
	})
}

func testAppendOnlyRedaction(t *testing.T, trackURL, wantLine, wantError, wantStdout, wantStderr string) {
	t.Helper()
	const playlistURL = "https://soundcloud.com/user/sets/name/s-PLAYLIST"
	original := enumerateSoundCloudTracksFn
	t.Cleanup(func() { enumerateSoundCloudTracksFn = original })
	enumerateSoundCloudTracksFn = func(context.Context, config.Source) ([]soundCloudRemoteTrack, error) {
		return []soundCloudRemoteTrack{{ID: "301", Title: "New", URL: trackURL}}, nil
	}
	// Keep the user's SoundCloud sign-in and network out of the test.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	cfg := config.Config{
		Defaults: config.Defaults{StateDir: t.TempDir(), ArchiveFile: "archive.txt", Threads: 1, CommandTimeoutSeconds: 60},
		Sources: []config.Source{{
			ID: "set", Type: config.SourceTypeSoundCloud, Enabled: true, TargetDir: t.TempDir(), URL: playlistURL,
			StateFile: "set.sync.scdl", Sync: config.SyncPolicy{AppendOnly: true}, Adapter: config.AdapterSpec{Kind: "scdl"},
		}},
	}
	runner := &execResultRunner{result: ExecResult{
		ExitCode: 23, Err: errors.New("rejected s-TRACK"), StdoutTail: "token s-TRACK", StderrTail: "token %73%2DTRACK from s-PLAYLIST",
	}}
	var human, jsonOutput bytes.Buffer
	syncer := NewSyncer(map[string]Adapter{"scdl": fakeSpotifyAdapter{}}, runner,
		output.NewMultiEmitter(output.NewHumanEmitter(&human, &human, false, true), output.NewJSONEmitter(&jsonOutput)))
	result, err := syncer.Sync(context.Background(), cfg, SyncOptions{})
	if err != nil || result.Failed != 1 || len(runner.specs) != 1 {
		t.Fatalf("expected one failed download, got %+v, %v, %d commands\n%s", result, err, len(runner.specs), human.String())
	}
	spec := runner.specs[0]
	if !slices.Contains(spec.Args, trackURL) {
		t.Fatalf("execution URL changed: %v", spec.Args)
	}
	if spec.RedactOutput == nil || spec.RedactOutput("token s-TRACK, s-PLAYLIST") != wantLine {
		t.Fatal("downloader output would expose a private link")
	}
	log, err := os.ReadFile(filepath.Join(cfg.Defaults.StateDir, "sync-failures.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	marker := "s-REDACTED"
	if wantLine == output.HiddenText {
		marker = output.HiddenText
	}
	for name, data := range map[string]string{"human": human.String(), "JSON": jsonOutput.String(), "failure log": string(log)} {
		if strings.Contains(data, "TRACK") || strings.Contains(data, "PLAYLIST") || !strings.Contains(data, marker) {
			t.Errorf("unexpected %s output: %s", name, data)
		}
	}
	for _, want := range []string{`"error":"` + wantError + `"`, `"stdout_tail":"` + wantStdout + `"`, `"stderr_tail":"` + wantStderr + `"`} {
		if !strings.Contains(jsonOutput.String(), want) {
			t.Errorf("JSON output lacks %s: %s", want, jsonOutput.String())
		}
	}
}

func TestHiddenOutputKeepsSignInSignals(t *testing.T) {
	unreadable := "https://soundcloud.com/user/track?secret_token=%" + strings.Repeat("25", 8) + "73-TRACK"
	source := config.Source{Type: config.SourceTypeSoundCloud, URL: "https://soundcloud.com/user/likes", Adapter: config.AdapterSpec{Kind: "scdl"}}
	spec := (&Syncer{}).applyFlowObservers(ExecSpec{}, nil, source, true, unreadable)
	got := spec.RedactOutput("[soundcloud] Logging in\ntoken s-TRACK\nWARNING: s-TRACK " + soundCloudGuestFallback + " s-TRACK\n")
	lines := strings.Split(got, "\n")
	if strings.Contains(got, "TRACK") || len(lines) != 4 || !soundCloudLoginConfirmed(lines[0]) || lines[1] != output.HiddenText || !strings.Contains(lines[2], soundCloudGuestFallback) {
		t.Fatalf("unexpected output: %q", got)
	}
	if again := spec.RedactOutput(got); again != got {
		t.Fatalf("redaction is not stable: %q became %q", got, again)
	}
}
