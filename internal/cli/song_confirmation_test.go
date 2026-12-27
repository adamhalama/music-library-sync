package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/exitcode"
	"github.com/jaa/update-downloads/internal/freedl"
	"github.com/jaa/update-downloads/internal/songchange"
)

type songConfirmationCase struct {
	name, answer          string
	tty, noInput, approve bool
}

var songConfirmationCases = []songConfirmationCase{
	{name: "yes", tty: true, answer: "y\n", approve: true},
	{name: "no", tty: true, answer: "n\n"},
	{name: "default-no", tty: true, answer: "\n"},
	{name: "eof", tty: true, answer: "\x04"},
	{name: "no-input", tty: true, noInput: true},
	{name: "no-tty", answer: "y\n"},
}

func (tc songConfirmationCase) check(t *testing.T, output string, code int, path string) {
	t.Helper()
	want := 5
	if tc.approve {
		want = 0
	}
	prompt := strings.Contains(output, "[y/N]")
	if code != want || prompt != (tc.tty && !tc.noInput) || !strings.Contains(output, path) {
		t.Fatalf("exit=%d (want %d), prompt=%v, file=%q\n%s", code, want, prompt, path, output)
	}
	if !tc.approve && !strings.Contains(output, "kept") {
		t.Fatalf("kept file missing from output: %s", output)
	}
}

// A pseudo-terminal drives the same stdin checks and prompt used by the executable.
func runSongCommand(t *testing.T, tty bool, answer string, command string, args ...string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if tty {
		python, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("python3 is required for pseudo-terminal fixture")
		}
		cmd = exec.CommandContext(ctx, python, append([]string{"-c", songCommandPTY, answer, command}, args...)...)
	} else {
		cmd = exec.CommandContext(ctx, command, args...)
		cmd.Stdin = strings.NewReader(answer)
	}
	output, err := cmd.CombinedOutput()
	if err == nil {
		return string(output), 0
	}
	if exit, ok := err.(*exec.ExitError); ok && ctx.Err() == nil {
		return string(output), exit.ExitCode()
	}
	t.Fatalf("could not run fixture: %v\n%s", err, output)
	return "", -1
}

const songCommandPTY = `
import errno, os, pty, subprocess, sys
master, slave = pty.openpty()
child = subprocess.Popen(sys.argv[2:], stdin=slave, stdout=slave, stderr=slave)
os.close(slave)
answer = sys.argv[1]
seen = b""
while True:
    try:
        chunk = os.read(master, 4096)
    except OSError as error:
        if error.errno == errno.EIO:
            break
        raise
    if not chunk:
        break
    sys.stdout.buffer.write(chunk)
    sys.stdout.buffer.flush()
    seen = (seen + chunk)[-128:]
    if answer and b"[y/N]: " in seen:
        os.write(master, answer.encode())
        answer = ""
os.close(master)
sys.exit(child.wait())
`

type songFixtureSpotifyTransport struct{}

func (songFixtureSpotifyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body string
	switch req.URL.Host {
	case "open.spotify.com":
		body = `<script id="__NEXT_DATA__">{"props":{"pageProps":{"state":{"settings":{"session":{"accessToken":"fixture"}}}}}}</script>`
	case "spclient.wg.spotify.com":
		body = `{"length":1,"contents":{"pos":0,"items":[{"uri":"spotify:track:currentTrack"}]}}`
	default:
		return nil, fmt.Errorf("unexpected request to %s", req.URL.Host)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
}

func TestSongChangeCLIHelper(t *testing.T) {
	if os.Getenv("UDL_TEST_SONG_COMMAND") != "1" {
		return
	}
	if os.Getenv("UDL_TEST_SPOT_SNAPSHOT") != "" {
		http.DefaultTransport = songFixtureSpotifyTransport{}
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv("UDL_TEST_SONG_ARGS")), &args); err != nil {
		t.Fatal(err)
	}
	app := &AppContext{IO: IOStreams{In: os.Stdin, Out: os.Stdout, ErrOut: os.Stderr}}
	root := newRootCommand(app)
	root.SetArgs(args)
	err := root.Execute()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(mapExitCode(err))
}

// Each successful helper would otherwise spend a second sleeping on exit
// under -race. Leave the parent test process and explicit GORACE options alone.
func configureCLIHelper(t *testing.T) {
	t.Helper()
	opts := os.Getenv("GORACE")
	if !strings.Contains(opts, "atexit_sleep_ms=") {
		t.Setenv("GORACE", strings.TrimSpace(opts+" atexit_sleep_ms=0"))
	}
}

func executeSongFixture(t *testing.T, tc songConfirmationCase, args ...string) (string, int) {
	t.Helper()
	if tc.noInput {
		args = append([]string{"--no-input"}, args...)
	}
	payload, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	configureCLIHelper(t)
	t.Setenv("UDL_TEST_SONG_COMMAND", "1")
	t.Setenv("UDL_TEST_SONG_ARGS", string(payload))
	return runSongCommand(t, tc.tty, tc.answer, os.Args[0], "-test.run=^TestSongChangeCLIHelper$")
}

func writeSongFixture(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func TestSpotDLSyncRemovalConfirmation(t *testing.T) {
	for _, tc := range songConfirmationCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "tracks")
			state := filepath.Join(dir, "source.spotdl")
			removedPath := filepath.Join(target, "previous-track.mp3")
			playlist := "https://open.spotify.com/playlist/playlistTest"
			departed := "https://open.spotify.com/track/departedTrack"
			current := "https://open.spotify.com/track/currentTrack"
			snapshot := func(songs string) string {
				return fmt.Sprintf(`{"type":"sync","query":[%q],"songs":[%s]}`, playlist, songs)
			}
			oldSong := fmt.Sprintf(`{"url":%q,"song_id":"departedTrack","name":"Old Song","artist":"Example"}`, departed)
			newSong := fmt.Sprintf(`{"url":%q,"song_id":"currentTrack","name":"Current Song","artist":"Example"}`, current)
			writeSongFixture(t, removedPath, "old audio", 0o644)
			writeSongFixture(t, filepath.Join(target, "Example - Current Song.mp3"), "current audio", 0o644)
			writeSongFixture(t, state, snapshot(oldSong+","+newSong), 0o600)
			writeSongFixture(t, filepath.Join(dir, "source.spotify"), "departedTrack\ttitle=Old Song\tpath=previous-track.mp3\n", 0o600)
			t.Setenv("UDL_TEST_SPOT_EXPECT", state)
			t.Setenv("UDL_TEST_SPOT_SNAPSHOT", snapshot(newSong))
			bin := filepath.Join(dir, "bin", "spotdl")
			writeSongFixture(t, bin, `#!/bin/sh
if [ "$2" = "$UDL_TEST_SPOT_EXPECT" ]; then echo 'live state' >&2; exit 1; fi
case " $* " in
 *' --sync-without-deleting --overwrite skip '*) ;;
 *) echo 'missing safe flags' >&2; exit 1;;
esac
printf '%s\n' "$UDL_TEST_SPOT_SNAPSHOT" > "$2"
`, 0o755)
			t.Setenv("UDL_SPOTDL_BIN", bin)
			conf := filepath.Join(dir, "config.yaml")
			writeSongFixture(t, conf, fmt.Sprintf(`version: 1
defaults:
  state_dir: %q
  archive_file: archive.txt
  threads: 1
  command_timeout_seconds: 30
sources:
  - id: spotify
    type: spotify
    enabled: true
    target_dir: %q
    url: %s
    state_file: source.spotdl
    adapter:
      kind: spotdl
      extra_args: [--headless, --print-errors]
`, dir, target, playlist), 0o600)
			out, code := executeSongFixture(t, tc, "--config", conf, "sync", "--progress=never")
			tc.check(t, out, code, "previous-track.mp3")
			_, err := os.Stat(removedPath)
			songSaved := strings.Contains(string(policyRead(t, state)), departed)
			if tc.approve && (!os.IsNotExist(err) || songSaved) {
				t.Fatalf("approved track file or state remains: file=%v state=%v", err, songSaved)
			}
			if !tc.approve && (err != nil || !songSaved || string(policyRead(t, removedPath)) != "old audio") {
				t.Fatalf("declined track file or state changed: file=%v state=%v", err, songSaved)
			}
		})
	}
}

func TestPromoteFreeDLReplacementConfirmation(t *testing.T) {
	for _, mode := range []string{"in-place", "write-dir-overwrite"} {
		t.Run(mode, func(t *testing.T) {
			for _, tc := range songConfirmationCases {
				t.Run(tc.name, func(t *testing.T) {
					dir := t.TempDir()
					free := filepath.Join(dir, "free")
					library := filepath.Join(dir, "library")
					writeDir := filepath.Join(dir, "out")
					original := filepath.Join(library, "song.m4a")
					output := original
					writeSongFixture(t, filepath.Join(free, "song.wav"), "source", 0o644)
					writeSongFixture(t, original, "old audio", 0o644)
					args := []string{"promote-freedl", "--apply", "--free-dl-dir", free, "--library-dir", library}
					if mode == "write-dir-overwrite" {
						output = filepath.Join(writeDir, "song.m4a")
						writeSongFixture(t, output, "old audio", 0o644)
						args = append(args, "--write-dir", writeDir, "--overwrite")
					}

					bin := filepath.Join(dir, "bin")
					writeSongFixture(t, filepath.Join(bin, "ffprobe"), `#!/bin/sh
for last do :; done
case " $* " in *format_tags*) echo '{}'; exit 0;; esac
case "$last" in *.wav) codec=pcm_s16le;; *) codec=aac;; esac
printf '{"streams":[{"codec_name":"%s","bit_rate":"192000"}]}\n' "$codec"
`, 0o755)
					writeSongFixture(t, filepath.Join(bin, "ffmpeg"), `#!/bin/sh
for output do :; done
case "$output" in */.udl-promote-*/*) ;; *) echo 'not staged' >&2; exit 1;; esac
printf upgraded > "$output"
`, 0o755)
					t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
					out, code := executeSongFixture(t, tc, args...)
					tc.check(t, out, code, "song.m4a")
					want := "old audio"
					if tc.approve {
						want = "upgraded"
					}
					if got := string(policyRead(t, output)); got != want {
						t.Fatalf("output = %q, want %q", got, want)
					}
					if output != original && string(policyRead(t, original)) != "old audio" {
						t.Fatal("write-dir promotion changed the library file")
					}
				})
			}
		})
	}
}

func TestTUIFreeDLPromotionConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, key           string
		noInput, noTTY, yes bool
	}{
		{name: "default-no", key: "enter"},
		{name: "yes", key: "y", yes: true},
		{name: "no-input", noInput: true},
		{name: "no-tty", noTTY: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			library := filepath.Join(dir, "library", "song.m4a")
			free := filepath.Join(dir, "free", "song.m4a")
			writeSongFixture(t, library, "old audio", 0o644)
			writeSongFixture(t, free, "new audio", 0o644)
			bin := filepath.Join(dir, "bin")
			writeSongFixture(t, filepath.Join(bin, "ffmpeg"), "#!/bin/sh\nfor output do :; done\nprintf upgraded > \"$output\"\n", 0o755)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			app := &AppContext{Opts: GlobalOptions{NoInput: tc.noInput}, tuiSongPromptUnavailable: tc.noTTY}
			model := newTUIFreeDLModel(app)
			model.phase, model.width, model.height = tuiFreeDLPhasePromote, 145, 30
			model.promoPlan = &freedl.PromotionPlan{
				RunID:  "example",
				LogDir: filepath.Join(dir, "log"),
				Rows: []freedl.PromotionRow{{
					Index: 1, LibraryPath: library, FreeDLPath: free, Selected: true, Action: freedl.PromotionCopyAudio,
					BackupPath: filepath.Join(dir, "backup", "song.m4a"),
				}},
			}
			model, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
			if !tc.noInput && !tc.noTTY {
				root := tuiRootModel{screen: tuiScreenFreeDL, freeDLModel: model, width: 145, height: 30}
				view := ansi.Strip(root.View())
				if model.phase != tuiFreeDLPhaseConfirm || !strings.Contains(view, "Confirm Promotion") || !strings.Contains(view, "FreeDL upgrade") || !strings.Contains(view, "keep files (default)") || !strings.Contains(view, "song.m4a") {
					t.Fatalf("confirmation missing from view:\n%s", view)
				}
				if !tc.yes {
					t.Logf("CONFIRM VIEW BEGIN\n%s\nCONFIRM VIEW END", view)
					model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
				} else {
					model, cmd = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(tc.key)})
				}
			}
			if cmd == nil || model.phase != tuiFreeDLPhaseApplying {
				t.Fatal("promotion must proceed without another prompt")
			}
			root := tuiRootModel{screen: tuiScreenFreeDL, freeDLModel: model}
			updated, _ := root.Update(cmd())
			final := updated.(tuiRootModel)
			model = final.freeDLModel
			if tc.yes {
				if final.keptSongCount != 0 {
					t.Fatalf("approved promotion marked partial: %d kept", final.keptSongCount)
				}
				if model.result.Replaced != 1 || string(policyRead(t, library)) != "upgraded" {
					t.Fatalf("approved promotion failed: %+v", model.result)
				}
			} else if final.keptSongCount != 1 || len(model.result.Kept) != 1 || string(policyRead(t, library)) != "old audio" || !strings.Contains(strings.Join(model.doneLines(), "\n"), "song.m4a") {
				t.Fatalf("kept promotion missing from summary: %+v", model.result)
			}
		})
	}
}

func TestTUISyncSongConfirmationUsesPromptHandshake(t *testing.T) {
	for _, tc := range []struct {
		name, key string
		approved  bool
	}{
		{name: "default-no", key: "enter"},
		{name: "yes", key: "y", approved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			messages := make(chan tea.Msg, 1)
			results := make(chan songchange.Decision, 1)
			interaction := &tuiSyncInteraction{ch: messages}
			item := songchange.Item{Path: "/music/departed.mp3", Reason: "track left the SoundCloud likes", Kind: songchange.Remove}
			go func() {
				decision, _ := songchange.Confirm("likes", []songchange.Item{item}, interaction.confirmSongChanges)
				results <- decision
			}()
			model := newTUISyncModel(nil, tuiSyncWorkflowInteractive)
			model, _ = model.Update(tuiConfigLoadedMsg{cfg: config.Config{Sources: []config.Source{{
				ID: "likes", Type: config.SourceTypeSoundCloud, Enabled: true, Adapter: config.AdapterSpec{Kind: "scdl"},
			}}}})
			model.running = true
			model.interactivePhase = tuiInteractivePhaseSyncing
			model, _ = model.Update(<-messages)
			view := model.interactionPromptModal()
			if view == nil || view.Title != "Confirm Song Changes" || !strings.Contains(strings.Join(view.Lines, "\n"), item.String()) {
				t.Fatalf("song change is missing from prompt: %+v", view)
			}
			root := tuiRootModel{screen: tuiScreenInteractiveSync, syncModel: model, width: 145, height: 30}
			rendered := ansi.Strip(root.View())
			if !strings.Contains(rendered, view.Title) || !strings.Contains(rendered, item.String()) {
				t.Fatalf("confirmation missing from rendered view:\n%s", rendered)
			}
			if !tc.approved {
				t.Logf("CONFIRM VIEW BEGIN\n%s\nCONFIRM VIEW END", rendered)
			}
			key := tea.KeyMsg{Type: tea.KeyEnter}
			if tc.key == "y" {
				key = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(tc.key)}
			}
			model, _ = model.Update(key)
			result := <-results
			if (len(result.Approved) > 0) != tc.approved || (len(result.Kept) > 0) == tc.approved || model.interactionPrompt != nil {
				t.Fatalf("unexpected prompt result: %+v", result)
			}
		})
	}
}

func TestTUIKeepsSongCountsWhenWorkflowsFail(t *testing.T) {
	item := songchange.Item{Path: "/music/song.mp3", Kind: songchange.Remove}
	model := tuiRootModel{}
	next, _ := model.Update(tuiSyncDoneMsg{Result: engine.SyncResult{KeptSongs: []songchange.Item{item}}})
	model = next.(tuiRootModel)
	if code := mapExitCode(model.songWorkflowExit()); code != exitcode.PartialSuccess {
		t.Fatalf("kept-only exit = %d", code)
	}
	next, _ = model.Update(tuiSyncDoneMsg{Result: engine.SyncResult{Failed: 1, KeptSongs: []songchange.Item{item}}})
	model = next.(tuiRootModel)
	if model.keptSongCount != 2 || mapExitCode(model.songWorkflowExit()) != exitcode.RuntimeFailure {
		t.Fatalf("mixed sync outcome: kept=%d exit=%v", model.keptSongCount, model.songWorkflowExit())
	}
	next, _ = model.Update(tuiFreeDLApplyMsg{Result: freedl.PromotionResult{Failed: 1, Kept: []songchange.Item{item}}})
	model = next.(tuiRootModel)
	if model.keptSongCount != 3 || mapExitCode(model.songWorkflowExit()) != exitcode.RuntimeFailure {
		t.Fatalf("mixed promotion outcome: kept=%d exit=%v", model.keptSongCount, model.songWorkflowExit())
	}
	next, _ = model.Update(tuiSyncDoneMsg{Result: engine.SyncResult{DependencyFailures: 1}})
	model = next.(tuiRootModel)
	if model.keptSongCount != 3 || mapExitCode(model.songWorkflowExit()) != exitcode.MissingDependency {
		t.Fatalf("mixed dependency outcome: kept=%d exit=%v", model.keptSongCount, model.songWorkflowExit())
	}
}

func TestFreeDLPromotionsProtectAppendOnlyTargetAliases(t *testing.T) {
	dir := t.TempDir()
	library := filepath.Join(dir, "library")
	target := filepath.Join(library, "protected")
	song := filepath.Join(target, "song.m4a")
	writeSongFixture(t, song, "original audio", 0o644)
	if err := os.Symlink(target, filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	buffer := filepath.Join(dir, "buffer")
	free := filepath.Join(buffer, "run", "downloads")
	writeSongFixture(t, filepath.Join(free, "song.wav"), "new audio", 0o644)
	bin := filepath.Join(dir, "bin")
	writeSongFixture(t, filepath.Join(bin, "ffprobe"), `#!/bin/sh
for last do :; done
case " $* " in *format_tags*) echo '{}'; exit 0;; esac
case "$last" in *.wav) codec=pcm_s16le;; *) codec=aac;; esac
printf '{"streams":[{"codec_name":"%s","bit_rate":"192000"}]}\n' "$codec"
`, 0o755)
	writeSongFixture(t, filepath.Join(bin, "ffmpeg"), "#!/bin/sh\necho 'unexpected replacement' >&2\nexit 1\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	conf := filepath.Join(dir, "config.yaml")
	writeSongFixture(t, conf, fmt.Sprintf(`version: 1
sources:
  - id: protected
    type: soundcloud
    enabled: false
    url: https://soundcloud.com/example/likes
    target_dir: %q
    state_file: protected.scdl
    sync:
      append_only: true
    adapter:
      kind: scdl
`, filepath.Join(dir, "alias")), 0o600)
	t.Run("CLI", func(t *testing.T) {
		out, code := executeSongFixture(t, songConfirmationCases[0], "--config", conf, "promote-freedl", "--apply", "--free-dl-dir", free, "--library-dir", library)
		if code != exitcode.PartialSuccess || strings.Contains(out, "[y/N]") || !strings.Contains(out, freedl.AppendOnlyPromotionReason) {
			t.Fatalf("protected CLI promotion: exit=%d, output=%s", code, out)
		}
	})
	t.Run("TUI", func(t *testing.T) {
		cfg, err := config.Load(config.LoadOptions{ExplicitPath: conf})
		if err != nil {
			t.Fatal(err)
		}
		model := newTUIFreeDLModel(nil)
		model.mainConfig = cfg
		model.plan = &freedl.CapturePlan{RunID: "run", Job: freedl.Job{
			LibraryDir: library, BufferDir: buffer, BackupDir: filepath.Join(dir, "backup"), LogDir: filepath.Join(dir, "logs"),
		}}
		model, _ = model.Update(model.buildPromotionPlanCmd()())
		if model.promoPlan == nil || len(model.promoPlan.Rows) != 1 || len(model.promoPlan.SongChanges()) != 0 {
			t.Fatalf("protected track was not excluded from the TUI prompt: plan=%+v err=%v", model.promoPlan, model.err)
		}
		model, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
		if model.phase != tuiFreeDLPhaseApplying || cmd == nil {
			t.Fatal("protected-only promotion should proceed without a confirmation")
		}
		model, _ = model.Update(cmd())
		if model.result == nil || model.result.Replaced != 0 || len(model.result.Kept) != 1 ||
			!strings.Contains(strings.Join(model.doneLines(), "\n"), freedl.AppendOnlyPromotionReason) {
			t.Fatalf("protected TUI promotion missing from kept report: %+v", model.result)
		}
	})
	if got := string(policyRead(t, song)); got != "original audio" {
		t.Fatalf("protected audio changed: %q", got)
	}
}

func TestCLISongConfirmerDisabledInJSONMode(t *testing.T) {
	f := newPolicyFixture(t, false, "")
	t.Setenv("UDL_TEST_INTERACTIVE", "1")
	t.Setenv("UDL_TEST_SC_JSON", "1")
	out, code := runSongCommand(t, true, "y\n", os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
	if code != 5 || strings.Contains(out, "[y/N]") || !strings.Contains(out, "vanished.m4a") {
		t.Fatalf("JSON confirmation result: exit=%d, output=%s", code, out)
	}
	if !strings.HasPrefix(string(policyRead(t, f.state)), string(f.stateBefore)) ||
		string(policyRead(t, filepath.Join(f.target, "vanished.m4a"))) != "original vanished audio" {
		t.Fatal("JSON sync changed the unapproved song or its state")
	}
	t.Logf("CLI CAPTURE BEGIN\nScenario: JSON sync with terminal stdin\n%sExit code: %d\nCLI CAPTURE END",
		strings.ReplaceAll(out, "\r\n", "\n"), code)
}
