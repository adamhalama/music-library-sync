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

func baseLibraryCLIConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Defaults.StateDir = t.TempDir()
	cfg.LibrarySync = &config.LibrarySyncConfig{Root: t.TempDir()}
	cfg.Sources = []config.Source{{
		ID: "archive", StateFile: "archive.sync.scdl", Type: config.SourceTypeSoundCloud,
		TargetDir: filepath.Join(cfg.LibrarySync.Root, "archive"), URL: "https://soundcloud.com/example/sets/archive",
		Adapter: config.AdapterSpec{Kind: "scdl"}, Sync: config.SyncPolicy{AppendOnly: true},
	}}
	return cfg
}

func writeCLIConfig(t *testing.T, path string, cfg config.Config) string {
	t.Helper()
	body, err := config.MarshalCanonical(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func libraryCLIFixture(t *testing.T) (config.Config, string) {
	t.Helper()
	peer := baseLibraryCLIConfig(t)
	peerFile := writeCLIConfig(t, filepath.Join(t.TempDir(), "peer.yaml"), peer)
	cfg := baseLibraryCLIConfig(t)
	cfg.LibrarySync.Peer = config.LibraryPeer{Root: peer.LibrarySync.Root, UDLConfig: peerFile}
	file := writeCLIConfig(t, filepath.Join(t.TempDir(), "config.yaml"), cfg)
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
	root.SetOut(out)
	root.SetErr(errOut)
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
	peerCfg, err := config.LoadSingleFile(cfg.LibrarySync.Peer.UDLConfig)
	if err != nil {
		t.Fatal(err)
	}
	peerCfg.Sources[0].TargetDir = filepath.Join(peerCfg.LibrarySync.Root, "resolved")
	writeCLIConfig(t, cfg.LibrarySync.Peer.UDLConfig, peerCfg)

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
			cfg, file := libraryCLIFixture(t)
			var files []string
			for _, name := range []string{"same.mp3", "next.mp3"} {
				files = append(files, makeLibraryCLIFile(t, cfg.LibrarySync.Root, name), makeLibraryCLIFile(t, cfg.LibrarySync.Peer.Root, name))
			}
			out := new(bytes.Buffer)
			app := &AppContext{IO: IOStreams{In: strings.NewReader(test.input), Out: out, ErrOut: out}}
			app.Opts.ConfigPath = file
			library, err := libraryConfig(app)
			if err != nil {
				t.Fatal(err)
			}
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
			if test.deleted && !strings.Contains(out.String(), "moved to quarantine at") {
				t.Fatalf("expected quarantine location in output: %q", out.String())
			}
		})
	}
}

func TestLibraryDeleteReloadsConfigurationAfterConfirmation(t *testing.T) {
	for _, test := range []struct {
		name  string
		edit  func(t *testing.T, cfg *config.Config)
		moved bool
	}{
		{"selected folder becomes append-only", func(t *testing.T, cfg *config.Config) {
			source := cfg.Sources[0]
			source.ID, source.StateFile, source.TargetDir = "sets", "sets.sync.scdl", filepath.Join(cfg.LibrarySync.Root, "sets")
			cfg.Sources = append(cfg.Sources, source)
		}, false},
		{"local root", func(t *testing.T, cfg *config.Config) { cfg.LibrarySync.Root = t.TempDir() }, false},
		{"peer root", func(t *testing.T, cfg *config.Config) { cfg.LibrarySync.Peer.Root = t.TempDir() }, false},
		{"peer configuration", func(t *testing.T, cfg *config.Config) {
			cfg.LibrarySync.Peer.UDLConfig = writeCLIConfig(t, filepath.Join(t.TempDir(), "other.yaml"), baseLibraryCLIConfig(t))
		}, false},
		{"state folder", func(t *testing.T, cfg *config.Config) { cfg.Defaults.StateDir = t.TempDir() }, false},
		{"unreadable", nil, false},
		{"rewritten without a change", func(*testing.T, *config.Config) {}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, file := libraryCLIFixture(t)
			files := []string{makeLibraryCLIFile(t, cfg.LibrarySync.Root, "sets/song.mp3"), makeLibraryCLIFile(t, cfg.LibrarySync.Peer.Root, "sets/song.mp3")}
			roots := []string{cfg.LibrarySync.Root, cfg.LibrarySync.Peer.Root}
			out := new(bytes.Buffer)
			app := &AppContext{IO: IOStreams{In: strings.NewReader(""), Out: out, ErrOut: out}}
			app.Opts.ConfigPath = file
			library, err := libraryConfig(app)
			if err != nil {
				t.Fatal(err)
			}
			err = runLibraryDelete(context.Background(), app, library, []string{"sets/song.mp3"}, func(string, bool) (bool, error) {
				if test.edit == nil {
					return true, os.WriteFile(file, []byte("sources: ["), 0o600)
				}
				test.edit(t, &cfg)
				writeCLIConfig(t, file, cfg)
				return true, nil
			})
			if test.moved {
				if err != nil {
					t.Fatal(err)
				}
			} else if mapExitCode(err) != exitcode.InvalidConfig || !strings.Contains(err.Error(), "nothing was moved") {
				t.Fatalf("delete after a configuration change = %v", err)
			}
			for i, path := range files {
				if _, err := os.Stat(path); (err == nil) == test.moved {
					t.Errorf("%q present = %v", path, err == nil)
				}
				if _, err := os.Stat(filepath.Join(roots[i], ".udl-quarantine")); (err == nil) != test.moved {
					t.Errorf("quarantine created = %v", err == nil)
				}
			}
		})
	}
}

func TestLibraryReceiveRequiresEveryField(t *testing.T) {
	cfg, file := libraryCLIFixture(t)
	sum := fmt.Sprintf("%x", sha256.Sum256(nil))
	for _, header := range []string{
		`{"relative_path":"archive/a.mp3","sha256":"` + sum + `","size":0}`,
		`{"relative_path":"archive/a.mp3","sha256":"` + sum + `","size":0,"provider_id":null}`,
		`{"relative_path":"archive/a.mp3","sha256":"` + sum + `","provider_id":"7"}`,
		`{"relative_path":"archive/a.mp3","size":0,"provider_id":"7"}`,
		`{"sha256":"` + sum + `","size":0,"provider_id":"7"}`,
		`{"relative_path":"archive/a.mp3","sha256":"` + sum + `","size":0,"provider_id":"7","extra":1}`,
	} {
		if code, _, _, err := runLibraryCLI(file, header+"\n", "append-only", "receive", "--source", "archive"); code == 0 || err == nil {
			t.Errorf("accepted %s", header)
		}
	}
	if _, err := os.Stat(filepath.Join(cfg.LibrarySync.Root, "archive/a.mp3")); !os.IsNotExist(err) {
		t.Fatalf("incomplete request published a file: %v", err)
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
	cfg := baseLibraryCLIConfig(t)
	cfg.LibrarySync.Peer = config.LibraryPeer{Root: t.TempDir()}
	file := writeCLIConfig(t, filepath.Join(t.TempDir(), "config.yaml"), cfg)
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
	peer := baseLibraryCLIConfig(t)
	peerPath := writeCLIConfig(t, filepath.Join(t.TempDir(), "peer.yaml"), peer)
	cfg.LibrarySync.Peer = config.LibraryPeer{Root: peer.LibrarySync.Root, UDLConfig: peerPath}
	writeCLIConfig(t, file, cfg)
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
	cfg := baseLibraryCLIConfig(t)
	file := writeCLIConfig(t, filepath.Join(t.TempDir(), "receiver.yaml"), cfg)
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
	var resp librarysync.IDsResponse
	if code != 0 || json.Unmarshal([]byte(out), &resp) != nil || resp.Version != librarysync.PolicyVersion ||
		len(resp.Paths) != 0 || len(resp.AppendFolders) != 1 || resp.AppendFolders[0].Source != "archive" ||
		resp.AppendFolders[0].Path != "archive" || !resp.AppendFolders[0].Exact ||
		resp.ArchiveOnly == nil || len(resp.ArchiveOnly) != 0 || resp.Unresolved == nil || len(resp.Unresolved) != 0 {
		t.Fatalf("protected paths %d %q %v", code, out, err)
	}
	code, out, _, err = runLibraryCLI(file, input, args...)
	var results []librarysync.RecordResult
	if code != 0 || json.Unmarshal([]byte(out), &results) != nil || len(results) != 1 || results[0].RecordedID != "123" {
		t.Fatalf("record %d %q %v", code, out, err)
	}
	code, out, _, err = runLibraryCLI(file, "", "append-only", "ids", "--source", "archive", "--json")
	var idsResp librarysync.IDsResponse
	if code != 0 || json.Unmarshal([]byte(out), &idsResp) != nil || idsResp.Version != librarysync.PolicyVersion ||
		idsResp.Paths[name].ProviderID != "123" || !idsResp.Paths[name].Archived {
		t.Fatalf("ids %d %q %v", code, out, err)
	}
	code, out, _, err = runLibraryCLI(file, strings.Replace(input, name, "archive/missing.mp3", 1), args...)
	if code != exitcode.PartialSuccess || !strings.Contains(out, "id_not_recorded") {
		t.Fatalf("missing file %d %q %v", code, out, err)
	}
}

func TestLibraryAppendBusyAndRetry(t *testing.T) {
	local := baseLibraryCLIConfig(t)
	peer := baseLibraryCLIConfig(t)
	peerPath := writeCLIConfig(t, filepath.Join(t.TempDir(), "peer.yaml"), peer)
	local.LibrarySync.Peer = config.LibraryPeer{Root: peer.LibrarySync.Root, UDLConfig: peerPath}
	file := writeCLIConfig(t, filepath.Join(t.TempDir(), "config.yaml"), local)
	makeLibraryCLIFile(t, local.LibrarySync.Root, "archive/song.mp3")
	if err := os.WriteFile(filepath.Join(local.Defaults.StateDir, local.Sources[0].StateFile), []byte("soundcloud 123 song.mp3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(peer.Defaults.StateDir, peer.Sources[0].StateFile)
	release, busy, err := engine.TryLockSourceState(state)
	if busy || err != nil {
		t.Fatal(err)
	}
	code, out, _, err := runLibraryCLI(file, "", "append-only", "sync", "--json")
	release()
	if code != exitcode.PartialSuccess || !strings.Contains(out, `"outcome":"failed"`) || !strings.Contains(out, "source busy") || !strings.Contains(out, `"copied":0`) {
		t.Fatalf("busy %d %s %v", code, out, err)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatal("state written while busy")
	}
	if _, err := os.Stat(filepath.Join(peer.LibrarySync.Root, "archive/song.mp3")); !os.IsNotExist(err) {
		t.Fatal("audio published while source lock held")
	}
	code, out, _, err = runLibraryCLI(file, "", "append-only", "sync")
	if code != 0 || !strings.Contains(out, "Copied 1") || !strings.Contains(out, "(peer) recorded_id: 123") {
		t.Fatalf("retry %d %s %v", code, out, err)
	}
}

func TestLibraryScanHelpDescribesVisibleFileFingerprint(t *testing.T) {
	code, out, _, err := runLibraryCLI("", "", "scan", "--help")
	if code != 0 || err != nil {
		t.Fatalf("scan --help failed: code=%d err=%v", code, err)
	}
	if !strings.Contains(out, "visible-file fingerprint") {
		t.Fatalf("scan --help should describe visible-file fingerprint:\n%s", out)
	}
	if strings.Contains(out, "Syncthing sequence") || strings.Contains(out, "local staging") {
		t.Fatalf("scan --help still mentions stale Syncthing/staging wording:\n%s", out)
	}
}
