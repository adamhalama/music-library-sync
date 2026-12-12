package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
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
	code, out, _, err := runLibraryCLI(file, "", "append-only", "sync", "--source", "archive", "--dry-run")
	if code != exitcode.Success || !strings.Contains(out, "would copy 1") {
		t.Fatalf("append dry run: %d %q %v", code, out, err)
	}
	code, out, _, err = runLibraryCLI(file, "", "append-only", "sync", "--source", "archive")
	if code != exitcode.Success || !strings.Contains(out, "Copied 1") {
		t.Fatalf("append sync: %d %q %v", code, out, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.LibrarySync.Peer.Root, "archive", "local.mp3")); err != nil {
		t.Fatal(err)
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
