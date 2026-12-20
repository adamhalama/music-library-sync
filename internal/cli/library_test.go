package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/exitcode"
	"github.com/jaa/update-downloads/internal/librarysync"
	"github.com/jaa/update-downloads/internal/output"
	"github.com/jaa/update-downloads/internal/songchange"
)

func libraryCLIFixture(t *testing.T) (config.Config, string) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Defaults.StateDir = t.TempDir()
	cfg.LibrarySync = &config.LibrarySyncConfig{Root: t.TempDir(), Peer: config.LibraryPeer{Root: t.TempDir()}}
	cfg.Sources = []config.Source{{
		ID: "archive", StateFile: "archive.sync.scdl", Type: config.SourceTypeSoundCloud,
		TargetDir: filepath.Join(cfg.LibrarySync.Root, "archive"), URL: "https://soundcloud.com/example/sets/archive",
		Adapter: config.AdapterSpec{Kind: "scdl"}, Sync: config.SyncPolicy{AppendOnly: true},
	}}
	body, err := config.MarshalCanonical(cfg)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg, file
}

func makeLibraryCLIFile(t *testing.T, root, name string) string {
	t.Helper()
	full := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("music"), 0o600); err != nil {
		t.Fatal(err)
	}
	return full
}

func runLibraryCLI(configPath, input string, args ...string) (int, string, string, error) {
	out, errOut := &bytes.Buffer{}, &bytes.Buffer{}
	app := &AppContext{IO: IOStreams{In: strings.NewReader(input), Out: out, ErrOut: errOut}}
	root := newRootCommand(app)
	root.SetArgs(append([]string{"--config", configPath, "library"}, args...))
	err := root.Execute()
	return mapExitCode(err), out.String(), errOut.String(), err
}

func TestLibraryCLIStatusExitCodesAndJSON(t *testing.T) {
	cfg, file := libraryCLIFixture(t)
	code, out, _, err := runLibraryCLI(file, "", "status")
	if code != exitcode.Success || !strings.Contains(out, "No library differences") {
		t.Fatalf("clean status: %d %q %v", code, out, err)
	}
	makeLibraryCLIFile(t, cfg.LibrarySync.Peer.Root, "peer.mp3")
	code, out, _, err = runLibraryCLI(file, "", "status", "--json")
	if code != exitcode.PartialSuccess {
		t.Fatalf("different status: %d %v", code, err)
	}
	var event output.Event
	if err := json.Unmarshal([]byte(out), &event); err != nil || event.Event != "library_status" || !strings.Contains(out, "\"peer_only\":[\"peer.mp3\"]") {
		t.Fatalf("invalid JSON status: %q, %v", out, err)
	}
	if err := os.Rename(cfg.LibrarySync.Peer.Root, cfg.LibrarySync.Peer.Root+".offline"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(cfg.LibrarySync.Peer.Root+".offline", cfg.LibrarySync.Peer.Root) })
	code, _, _, err = runLibraryCLI(file, "", "status")
	if code != exitcode.RuntimeFailure || !strings.Contains(err.Error(), "peer") {
		t.Fatalf("offline status: %d %v", code, err)
	}
}

func TestLibraryCLIStatusListsResolvedAppendOnlyFolders(t *testing.T) {
	cfg, file := libraryCLIFixture(t)
	makeLibraryCLIFile(t, cfg.LibrarySync.Root, "resolved/track.mp3")
	if err := os.Symlink("resolved", cfg.Sources[0].TargetDir); err != nil {
		t.Fatal(err)
	}
	code, out, _, err := runLibraryCLI(file, "", "status")
	if code != exitcode.PartialSuccess || !strings.Contains(out, `Append-only folders: ["resolved"]`) {
		t.Fatalf("status = %d, %q, %v", code, out, err)
	}
	code, out, _, err = runLibraryCLI(file, "", "status", "--json")
	if code != exitcode.PartialSuccess || !strings.Contains(out, `"append_only_folders":["resolved"]`) {
		t.Fatalf("JSON status = %d, %q, %v", code, out, err)
	}
}

func TestLibraryCLIScanWithNoPeerOrSources(t *testing.T) {
	file := makeLibraryCLIFile(t, t.TempDir(), "config.yaml")
	cfg := fmt.Sprintf(`version: 1
defaults:
  state_dir: %q
library_sync:
  root: %q
  navidrome:
    url: http://127.0.0.1:4533
    username: scan
    scan_lock: %q
  syncthing:
    folder_id: music
    api_url: http://127.0.0.1:8384
`, t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "scan.lock"))
	if err := os.WriteFile(file, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _, err := runLibraryCLI(file, "", "scan", "--if-changed", "--dry-run")
	if code != exitcode.Success || !strings.Contains(out, "Would run a locked Navidrome scan") {
		t.Fatalf("scan dry run = %d, %q, %v", code, out, err)
	}
	code, _, _, err = runLibraryCLI(file, "", "status")
	if code != exitcode.InvalidConfig || err == nil || !strings.Contains(err.Error(), "library_sync.peer.root") {
		t.Fatalf("status without peer = %d, %v", code, err)
	}
}

func TestLibraryDeletePromptsOnceAndDefaultsToNo(t *testing.T) {
	for _, test := range []struct {
		name, input string
		deleted     bool
		code        int
	}{
		{"yes", "yes\n", true, exitcode.Success},
		{"no", "no\n", false, exitcode.PartialSuccess},
		{"empty defaults to no", "\n", false, exitcode.PartialSuccess},
		{"EOF", "", false, exitcode.PartialSuccess},
		{"EOF without newline", "yes", false, exitcode.PartialSuccess},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, _ := libraryCLIFixture(t)
			var files []string
			for _, name := range []string{"same.mp3", "next.mp3"} {
				files = append(files, makeLibraryCLIFile(t, cfg.LibrarySync.Root, name), makeLibraryCLIFile(t, cfg.LibrarySync.Peer.Root, name))
			}
			library, err := librarysync.New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			out := new(bytes.Buffer)
			app := &AppContext{IO: IOStreams{In: strings.NewReader(test.input), Out: out, ErrOut: out}}
			prompts := 0
			ask := func(prompt string, defaultYes bool) (bool, error) {
				prompts++
				for _, path := range files {
					if !strings.Contains(out.String(), fmt.Sprintf("%q (present)", path)) {
						t.Errorf("path was not shown before the prompt: %q", path)
					}
				}
				if !strings.Contains(prompt, "remove \"same.mp3\"") || !strings.Contains(prompt, "remove \"next.mp3\"") || defaultYes {
					t.Errorf("unexpected confirmation: %s (%v)", prompt, defaultYes)
				}
				return (cliInteraction{app: app}).Confirm(prompt, defaultYes)
			}
			err = runLibraryDelete(context.Background(), app, library, []string{"same.mp3", "next.mp3"}, songchange.Confirmer(ask))
			if mapExitCode(err) != test.code || prompts != 1 || strings.Count(out.String(), "[y/N]") != 1 {
				t.Fatalf("expected one prompt and code %d, got %v, %d prompts, %q", test.code, err, prompts, out.String())
			}
			for _, file := range files {
				if _, err := os.Stat(file); (err == nil && test.deleted) || (err != nil && (!test.deleted || !os.IsNotExist(err))) {
					t.Errorf("file %q unexpectedly changed: %v", file, err)
				}
			}
		})
	}
}

func TestLibraryDeleteWithoutInputAndDryRun(t *testing.T) {
	cfg, file := libraryCLIFixture(t)
	local := makeLibraryCLIFile(t, cfg.LibrarySync.Root, "one-sided.mp3")
	for _, test := range []struct {
		flag string
		code int
	}{
		{"", exitcode.PartialSuccess},
		{"--no-input", exitcode.PartialSuccess},
		{"--json", exitcode.PartialSuccess},
		{"--dry-run", exitcode.Success},
		{"--yes", exitcode.InvalidUsage},
	} {
		t.Run(test.flag, func(t *testing.T) {
			args := []string{"delete", "one-sided.mp3"}
			if test.flag != "" {
				args = append(args, test.flag)
			}
			code, out, _, err := runLibraryCLI(file, "yes\n", args...)
			if code != test.code || strings.Contains(out, "[y/N]") {
				t.Fatalf("unexpected result: %d %q %v", code, out, err)
			}
			if code != exitcode.InvalidUsage && (!strings.Contains(out, local) || !strings.Contains(out, filepath.Join(cfg.LibrarySync.Peer.Root, "one-sided.mp3"))) {
				t.Fatalf("missing delete plan: %q", out)
			}
			if _, err := os.Stat(local); err != nil {
				t.Fatal(err)
			}
		})
	}
	code, _, _, err := runLibraryCLI(file, "yes\n", "delete", "archive/new.mp3")
	if code != exitcode.InvalidUsage {
		t.Fatalf("append-only delete code = %d, %v", code, err)
	}
}

func TestLibraryAppendSyncCLI(t *testing.T) {
	cfg, file := libraryCLIFixture(t)
	makeLibraryCLIFile(t, cfg.LibrarySync.Root, "archive/local.mp3")
	for _, extra := range [][]string{{"--dry-run"}, nil} {
		args := append([]string{"append-only", "sync", "--source", "archive"}, extra...)
		code, out, _, err := runLibraryCLI(file, "", args...)
		if code != exitcode.RuntimeFailure || err == nil || !strings.Contains(err.Error(), "peer receiver not configured") || !strings.Contains(out, "Copied 0, would copy 0") {
			t.Fatalf("unconfigured peer: %d %q %v", code, out, err)
		}
		if _, err := os.Stat(filepath.Join(cfg.LibrarySync.Peer.Root, "archive")); !os.IsNotExist(err) {
			t.Fatalf("peer changed: %v", err)
		}
	}
	peer, peerPath := libraryCLIFixture(t)
	cfg.LibrarySync.Peer = config.LibraryPeer{Root: peer.LibrarySync.Root, UDLConfig: peerPath}
	body, err := config.MarshalCanonical(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, body, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, _, err := runLibraryCLI(file, "", "append-only", "sync", "--source", "archive")
	if code != exitcode.PartialSuccess || !strings.Contains(out, "Copied 1") || !strings.Contains(out, "id_not_recorded: no id") {
		t.Fatalf("append sync: %d %q %v", code, out, err)
	}
	makeLibraryCLIFile(t, cfg.LibrarySync.Root, "archive/renamed.mp3")
	code, out, _, err = runLibraryCLI(file, "", "append-only", "sync")
	if code != exitcode.PartialSuccess || !strings.Contains(out, "renamed elsewhere 1") {
		t.Fatalf("append differences: %d %q %v", code, out, err)
	}
	code, _, _, err = runLibraryCLI(file, "", "append-only", "sync", "--source", "unknown")
	if code != exitcode.InvalidUsage {
		t.Fatalf("unknown source = %d %v", code, err)
	}
}

func TestLibraryRecordPlumbing(t *testing.T) {
	cfg, _ := libraryCLIFixture(t)
	cfg.LibrarySync.Peer = config.LibraryPeer{}
	body, err := config.MarshalCanonical(cfg)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "receiver.yaml")
	if err := os.WriteFile(file, body, 0600); err != nil {
		t.Fatal(err)
	}
	const name = "archive/song.mp3"
	makeLibraryCLIFile(t, cfg.LibrarySync.Root, name)
	input := fmt.Sprintf(`[{"relative_path":%q,"provider_id":"123","sha256":"%x"}]`, name, sha256.Sum256([]byte("music")))
	args := []string{"append-only", "record", "--source", "archive"}
	for _, bad := range []string{"null", input + " []", "{}"} {
		if code, _, _, _ := runLibraryCLI(file, bad, args...); code != exitcode.InvalidUsage {
			t.Fatalf("invalid manifest %q: %d", bad, code)
		}
	}
	if code, _, _, _ := runLibraryCLI(file, input, append(args, "--dry-run")...); code != exitcode.InvalidUsage {
		t.Fatal(code)
	}
	code, out, _, err := runLibraryCLI(file, input, "append-only", "check-record", "--source", "archive")
	if code != 0 || !strings.Contains(out, `"would_record_id":"123"`) || strings.Contains(out, `"recorded_id"`) {
		t.Fatalf("preview %d %q %v", code, out, err)
	}
	state := filepath.Join(cfg.Defaults.StateDir, cfg.Sources[0].StateFile)
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("unexpected state before record")
	}
	protected := []string{"append-only", "ids", "--protected-only", "--json", "--expect-root"}
	code, out, _, err = runLibraryCLI(file, "", append(protected, t.TempDir())...)
	if code == 0 || out != "" || err == nil || !strings.Contains(err.Error(), "root mismatch") {
		t.Fatalf("wrong peer root %d %q %v", code, out, err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(cfg.LibrarySync.Root, alias); err != nil {
		t.Fatal(err)
	}
	code, out, _, err = runLibraryCLI(file, "", append(protected, alias)...)
	if code != 0 || strings.TrimSpace(out) != "{}" {
		t.Fatalf("protected paths %d %q %v", code, out, err)
	}
	code, out, _, err = runLibraryCLI(file, input, args...)
	var results []librarysync.RecordResult
	if code != 0 || json.Unmarshal([]byte(out), &results) != nil || len(results) != 1 || results[0].RecordedID != "123" {
		t.Fatalf("record %d %q %v", code, out, err)
	}
	code, out, _, err = runLibraryCLI(file, "", "append-only", "ids", "--source", "archive", "--json")
	var ids map[string]librarysync.ProviderMapping
	if code != 0 || json.Unmarshal([]byte(out), &ids) != nil || ids[name].ProviderID != "123" || !ids[name].Archived {
		t.Fatalf("ids %d %q %v", code, out, err)
	}
	code, out, _, err = runLibraryCLI(file, strings.Replace(input, name, "archive/missing.mp3", 1), args...)
	if code != exitcode.PartialSuccess || !strings.Contains(out, "id_not_recorded") {
		t.Fatalf("missing file %d %q %v", code, out, err)
	}
}

func TestLibraryAppendBusyAndRetry(t *testing.T) {
	local, _ := libraryCLIFixture(t)
	peer, peerPath := libraryCLIFixture(t)
	local.LibrarySync.Peer = config.LibraryPeer{Root: peer.LibrarySync.Root, UDLConfig: peerPath}
	body, err := config.MarshalCanonical(local)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, body, 0600); err != nil {
		t.Fatal(err)
	}
	makeLibraryCLIFile(t, local.LibrarySync.Root, "archive/song.mp3")
	if err := os.WriteFile(filepath.Join(local.Defaults.StateDir, local.Sources[0].StateFile), []byte("soundcloud 123 song.mp3\n"), 0600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(peer.Defaults.StateDir, peer.Sources[0].StateFile)
	release, busy, err := engine.TryLockSourceState(state)
	if busy || err != nil {
		t.Fatal(err)
	}
	code, out, _, err := runLibraryCLI(file, "", "append-only", "sync", "--json")
	release()
	if code != exitcode.PartialSuccess || !strings.Contains(out, `"id_not_recorded":"source busy"`) || !strings.Contains(out, `"receiver":"peer"`) || !strings.Contains(out, `"copied":1`) {
		t.Fatalf("busy %d %s %v", code, out, err)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("state written while busy")
	}
	if _, err := os.Stat(filepath.Join(peer.LibrarySync.Root, "archive/song.mp3")); err != nil {
		t.Fatal(err)
	}
	code, out, _, err = runLibraryCLI(file, "", "append-only", "sync")
	if code != 0 || !strings.Contains(out, "already present 1") || !strings.Contains(out, "(peer) recorded_id: 123") {
		t.Fatalf("retry %d %s %v", code, out, err)
	}
}
