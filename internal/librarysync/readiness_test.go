package librarysync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/exitcode"
)

func TestPolicyHandshakeVersionSkewBothDirections(t *testing.T) {
	cases := []struct {
		name          string
		body          string
		protectedOnly bool
	}{
		{"old map reply", `{"archive/a.mp3":{"provider_id":"101"}}`, false},
		{"empty object", `{}`, true},
		{"wrong version", `{"version":2,"root":"/srv/music","paths":{},"append_folders":[],"archive_only":[],"unresolved":[]}`, true},
		{"missing root", `{"version":1,"paths":{},"append_folders":[],"archive_only":[],"unresolved":[]}`, true},
		{"relative root", `{"version":1,"root":"music","paths":{},"append_folders":[],"archive_only":[],"unresolved":[]}`, true},
		{"missing version", `{"root":"/srv/music","paths":{},"append_folders":[],"archive_only":[],"unresolved":[]}`, true},
		{"null paths", `{"version":1,"root":"/srv/music","paths":null,"append_folders":[],"archive_only":[],"unresolved":[]}`, true},
		{"null append_folders", `{"version":1,"root":"/srv/music","paths":{},"append_folders":null,"archive_only":[],"unresolved":[]}`, true},
		{"null archive_only", `{"version":1,"root":"/srv/music","paths":{},"append_folders":[],"archive_only":null,"unresolved":[]}`, true},
		{"null unresolved", `{"version":1,"root":"/srv/music","paths":{},"append_folders":[],"archive_only":[],"unresolved":null}`, true},
		{"unknown field", `{"version":1,"root":"/srv/music","paths":{},"append_folders":[],"archive_only":[],"unresolved":[],"extra":1}`, true},
		{"trailing data", `{"version":1,"root":"/srv/music","paths":{},"append_folders":[],"archive_only":[],"unresolved":[]} {"extra":1}`, true},
		{"missing exact", `{"version":1,"root":"/srv/music","paths":{},"append_folders":[{"source":"a","path":"a"}],"archive_only":[],"unresolved":[]}`, true},
		{"null exact", `{"version":1,"root":"/srv/music","paths":{},"append_folders":[{"source":"a","path":"a","exact":null}],"archive_only":[],"unresolved":[]}`, true},
		{"empty archive ID", `{"version":1,"root":"/srv/music","paths":{},"append_folders":[],"archive_only":[null],"unresolved":[]}`, false},
		{"empty unresolved ID", `{"version":1,"root":"/srv/music","paths":{},"append_folders":[],"archive_only":[],"unresolved":[""]}`, false},
		{"protected only with archive_only", `{"version":1,"root":"/srv/music","paths":{},"append_folders":[],"archive_only":["1"],"unresolved":[]}`, true},
		{"protected only with unresolved", `{"version":1,"root":"/srv/music","paths":{},"append_folders":[],"archive_only":[],"unresolved":["1"]}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeIDs(bytes.NewBufferString(tc.body), tc.protectedOnly)
			if err == nil || !strings.Contains(err.Error(), "install the same udl build on both machines") {
				t.Fatalf("decodeIDs(%s) = %v, want skew hint", tc.name, err)
			}
		})
	}

	inexact, err := decodeIDs(bytes.NewBufferString(`{"version":1,"root":"/srv/music","paths":{},"append_folders":[{"source":"a","path":"b","exact":false}],"archive_only":[],"unresolved":[]}`), true)
	if err != nil || !reflect.DeepEqual(inexact.AppendFolders, []AppendFolderPolicy{{Source: "a", Path: "b"}}) {
		t.Fatalf("explicit exact=false = %+v, %v", inexact, err)
	}

	// Reverse skew direction: an older client expecting map[string]ProviderMapping
	// must fail to decode the versioned IDsResponse envelope.
	encoded, err := json.Marshal(IDsResponse{
		Version:       PolicyVersion,
		Paths:         map[string]ProviderMapping{"archive/track.mp3": {ProviderID: "101"}},
		AppendFolders: []AppendFolderPolicy{{Source: "archive", Path: "archive", Exact: true}},
		ArchiveOnly:   []string{},
		Unresolved:    []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	var legacy map[string]ProviderMapping
	if err := json.Unmarshal(encoded, &legacy); err == nil {
		t.Fatalf("legacy map decoder unexpectedly accepted versioned reply: %+v", legacy)
	}
}

func TestPolicyRequiresPeerConfigAndMatchesFoldersBothDirections(t *testing.T) {
	ctx := context.Background()

	t.Run("missing peer udl_config refused", func(t *testing.T) {
		cfg, _ := recordPair(t)
		cfg.LibrarySync.Peer.UDLConfig = ""
		l := fixtureLibrary(t, cfg)
		if _, err := l.Status(ctx, false); err == nil {
			t.Fatal("Status accepted missing peer.udl_config")
		}
		if _, err := l.PlanDelete(ctx, []string{"song.mp3"}); err == nil {
			t.Fatal("PlanDelete accepted missing peer.udl_config")
		}
		if _, err := l.SyncAppendOnly(ctx, "", true); err == nil {
			t.Fatal("SyncAppendOnly accepted missing peer.udl_config")
		}
	})

	t.Run("missing peer udl_path with ssh_host refused", func(t *testing.T) {
		cfg, _ := recordPair(t)
		cfg.LibrarySync.Peer.SSHHost = "remote-host"
		cfg.LibrarySync.Peer.UDLPath = ""
		l := fixtureLibrary(t, cfg)
		if _, err := l.Status(ctx, false); err == nil {
			t.Fatal("Status accepted ssh_host without peer.udl_path")
		}
	})

	for _, tc := range []struct {
		name      string
		mutate    func(local, peer *config.Config)
		wantParts []string
	}{
		{
			name: "local has extra append-only folder",
			mutate: func(local, _ *config.Config) {
				local.Sources = append(local.Sources, config.Source{
					ID: "extra", Type: config.SourceTypeSoundCloud, Adapter: config.AdapterSpec{Kind: "scdl"},
					URL: "https://soundcloud.com/example/sets/extra", StateFile: "extra.sync.scdl",
					TargetDir: filepath.Join(local.LibrarySync.Root, "extra"),
					Sync:      config.SyncPolicy{AppendOnly: true},
				})
			},
			wantParts: []string{"local only", "extra"},
		},
		{
			name: "peer has extra append-only folder",
			mutate: func(_, peer *config.Config) {
				peer.Sources = append(peer.Sources, config.Source{
					ID: "peer-only", Type: config.SourceTypeSoundCloud, Adapter: config.AdapterSpec{Kind: "scdl"},
					URL: "https://soundcloud.com/example/sets/peer-only", StateFile: "peer-only.sync.scdl",
					TargetDir: filepath.Join(peer.LibrarySync.Root, "peer-only"),
					Sync:      config.SyncPolicy{AppendOnly: true},
				})
			},
			wantParts: []string{"peer only", "peer-only"},
		},
		{
			name: "differing folder path for same source",
			mutate: func(_, peer *config.Config) {
				peer.Sources[0].TargetDir = filepath.Join(peer.LibrarySync.Root, "other-archive")
			},
			wantParts: []string{"local only", "archive", "peer only", "other-archive"},
		},
		{
			name: "disabled append-only source still participates in policy",
			mutate: func(_, peer *config.Config) {
				peer.Sources = append(peer.Sources, config.Source{
					ID: "disabled-src", Enabled: false, Type: config.SourceTypeSoundCloud, Adapter: config.AdapterSpec{Kind: "scdl"},
					URL: "https://soundcloud.com/example/sets/disabled", StateFile: "disabled.sync.scdl",
					TargetDir: filepath.Join(peer.LibrarySync.Root, "disabled-folder"),
					Sync:      config.SyncPolicy{AppendOnly: true},
				})
			},
			wantParts: []string{"peer only", "disabled-src"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, peer := recordPair(t)
			putFile(t, local.LibrarySync.Root, "plain.mp3", "audio")
			putFile(t, peer.LibrarySync.Root, "plain.mp3", "audio")
			// Plan delete BEFORE introducing policy drift so we also test ApplyDelete re-check.
			lBefore := fixtureLibrary(t, local)
			plan, err := lBefore.PlanDelete(ctx, []string{"plain.mp3"})
			if err != nil {
				t.Fatal(err)
			}

			tc.mutate(&local, &peer)
			writePeerConfig(t, local.LibrarySync.Peer.UDLConfig, peer)
			l := fixtureLibrary(t, local)

			checkErr := func(op string, err error) {
				t.Helper()
				if err == nil {
					t.Fatalf("%s unexpectedly succeeded on policy mismatch", op)
				}
				for _, part := range tc.wantParts {
					if !strings.Contains(err.Error(), part) {
						t.Errorf("%s error %q missing %q", op, err.Error(), part)
					}
				}
			}
			_, err = l.Status(ctx, false)
			checkErr("Status", err)
			_, err = l.PlanDelete(ctx, []string{"plain.mp3"})
			checkErr("PlanDelete", err)
			_, err = l.ApplyDelete(ctx, plan)
			checkErr("ApplyDelete", err)
			_, err = l.SyncAppendOnly(ctx, "", true)
			checkErr("SyncAppendOnly", err)
			// Verify ApplyDelete did not move either copy.
			if readFile(t, filepath.Join(local.LibrarySync.Root, "plain.mp3")) != "audio" ||
				readFile(t, filepath.Join(peer.LibrarySync.Root, "plain.mp3")) != "audio" {
				t.Fatal("ApplyDelete moved files despite policy mismatch")
			}
		})
	}
}

func TestPolicyExactFlagAndEscapingTargetDir(t *testing.T) {
	t.Run("symlink alias marks exact false", func(t *testing.T) {
		cfg := baseLocalConfig(t)
		realDir := filepath.Join(cfg.LibrarySync.Root, "real-archive")
		if err := os.MkdirAll(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		aliasDir := filepath.Join(cfg.LibrarySync.Root, "alias-archive")
		if err := os.Symlink(realDir, aliasDir); err != nil {
			t.Fatal(err)
		}
		cfg.Sources[0].TargetDir = aliasDir
		resp, err := ProtectedRecordPaths(cfg, cfg.LibrarySync.Root)
		if err != nil {
			t.Fatal(err)
		}
		if len(resp.AppendFolders) != 1 || resp.AppendFolders[0].Path != "real-archive" || resp.AppendFolders[0].Exact {
			t.Fatalf("expected exact=false for alias target_dir, got %+v", resp.AppendFolders)
		}
	})

	for _, dangling := range []bool{false, true} {
		name := "existing outside target"
		if dangling {
			name = "dangling outside target"
		}
		t.Run("escaping target_dir is an error: "+name, func(t *testing.T) {
			cfg := baseLocalConfig(t)
			outside := filepath.Join(t.TempDir(), "outside-music")
			if !dangling {
				if err := os.MkdirAll(outside, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			escape := filepath.Join(cfg.LibrarySync.Root, "escape-link")
			if err := os.Symlink(outside, escape); err != nil {
				t.Fatal(err)
			}
			cfg.Sources[0].TargetDir = escape
			if _, err := ProtectedRecordPaths(cfg, cfg.LibrarySync.Root); err == nil {
				t.Fatal("expected error for escaping target_dir, got nil")
			}
			if _, err := New(cfg); err == nil {
				t.Fatal("New accepted escaping target_dir")
			}
		})
	}

	for _, viaAlias := range []bool{false, true} {
		name := "duplicate resolved append-only target"
		if viaAlias {
			name = "duplicate resolved append-only target via alias"
		}
		t.Run(name, func(t *testing.T) {
			cfg := baseLocalConfig(t)
			dupTarget := cfg.Sources[0].TargetDir
			if viaAlias {
				if err := os.MkdirAll(dupTarget, 0o755); err != nil {
					t.Fatal(err)
				}
				dupTarget = filepath.Join(cfg.LibrarySync.Root, "archive-alias")
				if err := os.Symlink(cfg.Sources[0].TargetDir, dupTarget); err != nil {
					t.Fatal(err)
				}
			}
			cfg.Sources = append(cfg.Sources, config.Source{
				ID: "archive-second", Type: config.SourceTypeSoundCloud, Adapter: config.AdapterSpec{Kind: "scdl"},
				URL: "https://soundcloud.com/example/sets/second", StateFile: "archive-second.sync.scdl",
				TargetDir: dupTarget, Sync: config.SyncPolicy{AppendOnly: true},
			})
			if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "same library folder") {
				t.Fatalf("New should reject duplicate append-only target, got %v", err)
			}
			if _, err := ProtectedRecordPaths(cfg, cfg.LibrarySync.Root); err == nil || !strings.Contains(err.Error(), "same library folder") {
				t.Fatalf("ProtectedRecordPaths should reject duplicate append-only target, got %v", err)
			}
		})
	}
}

func TestDeleteQuarantineRacesRestoreAbsenceAndProtection(t *testing.T) {
	ctx := context.Background()

	t.Run("same size and mtime replacement before rename via SSH shim", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("requires GNU coreutils for SSH shell shim")
		}
		local, peer := recordPair(t)
		const rel = "mix/track-a.mp3"
		localFile := putFile(t, local.LibrarySync.Root, rel, "AAAAAAAA")
		peerFile := putFile(t, peer.LibrarySync.Root, rel, "AAAAAAAA")
		replacement := putFile(t, peer.LibrarySync.Root, "staging-replacement.mp3", "BBBBBBBB")
		stamp := time.Unix(1_710_000_000, 123456000)
		for _, p := range []string{localFile, peerFile, replacement} {
			if err := os.Chtimes(p, stamp, stamp); err != nil {
				t.Fatal(err)
			}
		}

		// Configure local to talk to peer through an SSH runner shim that executes
		// peer commands in-process and injects the replacement right before renameat.
		local.LibrarySync.Peer.SSHHost = "peer-box"
		local.LibrarySync.Peer.UDLPath = "/usr/local/bin/udl"
		l := fixtureLibrary(t, local)
		peerCanonical := canonicalPath(t, peer.LibrarySync.Root)
		injected := false
		l.peer = sshFS{
			host: "peer-box",
			root: peer.LibrarySync.Root,
			run: func(callCtx context.Context, args []string, in io.Reader, out io.Writer) error {
				cmd := args[len(args)-1]
				switch {
				case strings.Contains(cmd, "append-only ids --protected-only"):
					resp, err := ProtectedRecordPaths(peer, peer.LibrarySync.Root)
					if err != nil {
						return err
					}
					return json.NewEncoder(out).Encode(resp)
				case strings.Contains(cmd, " library quarantine "):
					var entries []QuarantineEntry
					if err := json.NewDecoder(in).Decode(&entries); err != nil {
						return err
					}
					prev := quarantineHookBeforeRename
					defer func() { quarantineHookBeforeRename = prev }()
					quarantineHookBeforeRename = func(root, relPath string) {
						if root == peerCanonical && relPath == rel && !injected {
							injected = true
							if err := os.Rename(replacement, peerFile); err != nil {
								t.Errorf("inject replacement: %v", err)
							}
						}
					}
					results, err := Quarantine(callCtx, peer, peerCanonical, entries)
					if err != nil {
						return err
					}
					if err := json.NewEncoder(out).Encode(results); err != nil {
						return err
					}
					for _, r := range results {
						if r.Error != "" {
							return exec.Command("sh", "-c", fmt.Sprintf("exit %d", exitcode.PartialSuccess)).Run()
						}
					}
					return nil
				default:
					c := exec.CommandContext(callCtx, "sh", "-c", cmd)
					c.Stdin, c.Stdout = in, out
					return c.Run()
				}
			},
		}

		plan, err := l.PlanDelete(ctx, []string{rel})
		if err != nil {
			t.Fatal(err)
		}
		outcomes, err := l.ApplyDelete(ctx, plan)
		if err == nil {
			t.Fatalf("expected quarantine mismatch failure, got %+v", outcomes)
		}
		if !injected {
			t.Fatal("shim did not inject replacement")
		}
		if outcomes[0].PeerStatus != quarantineStatusFailed || outcomes[0].PeerQuarantine == "" {
			t.Fatalf("expected failed peer quarantine with location, got %+v", outcomes[0])
		}
		if outcomes[0].LocalStatus != quarantineStatusKept {
			t.Fatalf("local file must be kept when peer fails, got %+v", outcomes[0])
		}
		if readFile(t, peerFile) != "BBBBBBBB" {
			t.Fatalf("peer replacement was not restored: %q", readFile(t, peerFile))
		}
		if readFile(t, outcomes[0].PeerQuarantine) != "BBBBBBBB" {
			t.Fatalf("peer quarantine copy missing: %q", readFile(t, outcomes[0].PeerQuarantine))
		}
		if readFile(t, localFile) != "AAAAAAAA" {
			t.Fatalf("local file was unexpectedly modified: %q", readFile(t, localFile))
		}
	})

	t.Run("modification between rename and hash restores without replacing", func(t *testing.T) {
		cfg, l := libraryFixture(t)
		const rel = "between.mp3"
		localFile := putFile(t, cfg.LibrarySync.Root, rel, "11111111")
		peerFile := putFile(t, cfg.LibrarySync.Peer.Root, rel, "11111111")
		plan, err := l.PlanDelete(ctx, []string{rel})
		if err != nil {
			t.Fatal(err)
		}
		stamp := plan[0].Peer.ModTime

		peerCanonical := canonicalPath(t, cfg.LibrarySync.Peer.Root)
		prev := quarantineHookAfterRename
		defer func() { quarantineHookAfterRename = prev }()
		quarantineHookAfterRename = func(root, relPath, quarPath string) {
			if root == peerCanonical && relPath == rel {
				if err := os.WriteFile(quarPath, []byte("22222222"), 0o600); err != nil {
					t.Errorf("mutate moved file: %v", err)
				}
				_ = os.Chtimes(quarPath, stamp, stamp)
			}
		}

		outcomes, err := l.ApplyDelete(ctx, plan)
		if err == nil || outcomes[0].PeerStatus != quarantineStatusFailed || outcomes[0].LocalStatus != quarantineStatusKept {
			t.Fatalf("outcomes = %+v, %v", outcomes, err)
		}
		if readFile(t, peerFile) != "22222222" {
			t.Fatalf("restored peer file = %q", readFile(t, peerFile))
		}
		if readFile(t, outcomes[0].PeerQuarantine) != "22222222" {
			t.Fatalf("quarantine copy = %q", readFile(t, outcomes[0].PeerQuarantine))
		}
		if readFile(t, localFile) != "11111111" {
			t.Fatalf("local file changed: %q", readFile(t, localFile))
		}
	})

	t.Run("open writer keeps writing after rename and bytes stay in quarantine", func(t *testing.T) {
		cfg := baseLocalConfig(t)
		const rel = "open-writer.mp3"
		full := putFile(t, cfg.LibrarySync.Root, rel, "initial")
		info, err := os.Stat(full)
		if err != nil {
			t.Fatal(err)
		}
		writer, err := os.OpenFile(full, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()

		results, err := Quarantine(ctx, cfg, canonicalPath(t, cfg.LibrarySync.Root), []QuarantineEntry{{
			Path:    rel,
			Size:    info.Size(),
			ModTime: info.ModTime(),
			SHA256:  sumBytes([]byte("initial")),
		}})
		if err != nil || len(results) != 1 || results[0].Status != quarantineStatusQuarantined {
			t.Fatalf("Quarantine = %+v, %v", results, err)
		}
		if _, err := writer.WriteString("-late-bytes"); err != nil {
			t.Fatal(err)
		}
		if err := writer.Sync(); err != nil {
			t.Fatal(err)
		}
		assertMissing(t, full)
		if got := readFile(t, results[0].Quarantine); got != "initial-late-bytes" {
			t.Fatalf("quarantine lost open writer bytes: %q", got)
		}
	})

	t.Run("restore when original name is taken leaves replacement untouched and keeps quarantine", func(t *testing.T) {
		cfg := baseLocalConfig(t)
		const rel = "taken.mp3"
		full := putFile(t, cfg.LibrarySync.Root, rel, "orig-data")
		info, err := os.Stat(full)
		if err != nil {
			t.Fatal(err)
		}
		replacement := putFile(t, cfg.LibrarySync.Root, "other.mp3", "diff-data")
		if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}

		rootCanonical := canonicalPath(t, cfg.LibrarySync.Root)
		prevBefore, prevAfter := quarantineHookBeforeRename, quarantineHookAfterRename
		defer func() {
			quarantineHookBeforeRename = prevBefore
			quarantineHookAfterRename = prevAfter
		}()
		quarantineHookBeforeRename = func(root, relPath string) {
			if root == rootCanonical && relPath == rel {
				_ = os.Rename(replacement, full)
			}
		}
		quarantineHookAfterRename = func(root, relPath, _ string) {
			if root == rootCanonical && relPath == rel {
				putFile(t, cfg.LibrarySync.Root, rel, "newcomer")
			}
		}

		results, err := Quarantine(ctx, cfg, canonicalPath(t, cfg.LibrarySync.Root), []QuarantineEntry{{
			Path:    rel,
			Size:    info.Size(),
			ModTime: info.ModTime(),
			SHA256:  sumBytes([]byte("orig-data")),
		}})
		if err != nil || len(results) != 1 || results[0].Status != quarantineStatusFailed || results[0].Quarantine == "" {
			t.Fatalf("Quarantine = %+v, %v", results, err)
		}
		if !strings.Contains(results[0].Error, "could not be put back") {
			t.Fatalf("unexpected error: %q", results[0].Error)
		}
		if readFile(t, full) != "newcomer" {
			t.Fatalf("newcomer file clobbered: %q", readFile(t, full))
		}
		if readFile(t, results[0].Quarantine) != "diff-data" {
			t.Fatalf("quarantine copy lost: %q", readFile(t, results[0].Quarantine))
		}
	})

	t.Run("symlink swapped in before the move stays only in quarantine", func(t *testing.T) {
		cfg, _ := libraryFixture(t)
		full := putFile(t, cfg.LibrarySync.Root, "song.mp3", "audio")
		info, err := os.Stat(full)
		if err != nil {
			t.Fatal(err)
		}
		outside := putFile(t, t.TempDir(), "outside.mp3", "audio")
		if err := os.Chtimes(outside, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		prev := quarantineHookBeforeRename
		defer func() { quarantineHookBeforeRename = prev }()
		quarantineHookBeforeRename = func(string, string) {
			if err := errors.Join(os.Remove(full), os.Symlink(outside, full)); err != nil {
				t.Error(err)
			}
		}
		results, err := Quarantine(ctx, cfg, canonicalPath(t, cfg.LibrarySync.Root), []QuarantineEntry{{Path: "song.mp3", Size: info.Size(), ModTime: info.ModTime(), SHA256: sumBytes([]byte("audio"))}})
		if err != nil || results[0].Status != quarantineStatusFailed || results[0].Quarantine == "" || !strings.Contains(results[0].Error, results[0].Quarantine) {
			t.Fatalf("Quarantine = %+v, %v", results, err)
		}
		assertMissing(t, full)
		if target, err := os.Readlink(results[0].Quarantine); err != nil || target != outside || readFile(t, outside) != "audio" {
			t.Fatalf("quarantined symlink = %q, %v", target, err)
		}
	})

	t.Run("manifest without a valid hash moves nothing", func(t *testing.T) {
		cfg, _ := libraryFixture(t)
		full := putFile(t, cfg.LibrarySync.Root, "song.mp3", "audio")
		info, err := os.Stat(full)
		if err != nil {
			t.Fatal(err)
		}
		for _, sum := range []string{"", "abc", strings.Repeat("Z", 64)} {
			results, err := Quarantine(ctx, cfg, canonicalPath(t, cfg.LibrarySync.Root), []QuarantineEntry{{Path: "song.mp3", Size: info.Size(), ModTime: info.ModTime(), SHA256: sum}})
			if err != nil || results[0].Status != quarantineStatusKept || results[0].Error == "" {
				t.Fatalf("Quarantine(%q) = %+v, %v", sum, results, err)
			}
		}
		assertMissing(t, filepath.Join(cfg.LibrarySync.Root, quarantineDirName))
		if after, err := os.Stat(full); err != nil || !os.SameFile(info, after) {
			t.Fatalf("file was touched: %v", err)
		}
	})

	t.Run("library root redirected after the plan moves nothing", func(t *testing.T) {
		cfg, _ := libraryFixture(t)
		original, other := cfg.LibrarySync.Root, t.TempDir()
		link := filepath.Join(t.TempDir(), "music")
		if err := os.Symlink(original, link); err != nil {
			t.Fatal(err)
		}
		cfg.LibrarySync.Root = link
		cfg.Sources[0].TargetDir = filepath.Join(link, "archive")
		full := putFile(t, original, "song.mp3", "audio")
		if err := os.Link(full, filepath.Join(other, "song.mp3")); err != nil {
			t.Fatal(err)
		}
		l := fixtureLibrary(t, cfg)
		plan, err := l.PlanDelete(ctx, []string{"song.mp3"})
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(os.Remove(link), os.Symlink(other, link)); err != nil {
			t.Fatal(err)
		}
		if _, err := l.ApplyDelete(ctx, plan); err == nil || !strings.Contains(err.Error(), "library root changed") {
			t.Fatalf("ApplyDelete = %v", err)
		}
		if readFile(t, full) != "audio" || readFile(t, filepath.Join(other, "song.mp3")) != "audio" {
			t.Fatal("files were moved")
		}
	})

	t.Run("planned absent file that appeared is refused on both sides", func(t *testing.T) {
		cfg, l := libraryFixture(t)
		const rel = "local-only.mp3"
		localFile := putFile(t, cfg.LibrarySync.Root, rel, "local-audio")
		plan, err := l.PlanDelete(ctx, []string{rel})
		if err != nil || plan[0].Local == nil || plan[0].Peer != nil {
			t.Fatalf("plan = %+v, %v", plan, err)
		}
		// Peer copy appears after confirmation.
		peerFile := putFile(t, cfg.LibrarySync.Peer.Root, rel, "appeared-on-peer")
		outcomes, err := l.ApplyDelete(ctx, plan)
		if err == nil || outcomes[0].LocalStatus != quarantineStatusKept {
			t.Fatalf("outcomes = %+v, %v", outcomes, err)
		}
		if readFile(t, localFile) != "local-audio" || readFile(t, peerFile) != "appeared-on-peer" {
			t.Fatal("files were unexpectedly modified")
		}
		// Direct Quarantine call with Absent=true also fails when file exists.
		results, err := Quarantine(ctx, cfg, canonicalPath(t, cfg.LibrarySync.Root), []QuarantineEntry{{Path: rel, Absent: true}})
		if err != nil || len(results) != 1 || results[0].Status != quarantineStatusKept || !strings.Contains(results[0].Error, "changed after the delete plan") {
			t.Fatalf("Quarantine(absent) = %+v, %v", results, err)
		}
	})

	t.Run("peer refuses protected and hidden paths", func(t *testing.T) {
		cfg := baseLocalConfig(t)
		putFile(t, cfg.LibrarySync.Root, "archive/protected.mp3", "keep")
		putFile(t, cfg.LibrarySync.Root, ".stfolder/marker", "keep")
		results, err := Quarantine(ctx, cfg, canonicalPath(t, cfg.LibrarySync.Root), []QuarantineEntry{
			{Path: "archive/protected.mp3", Size: 4, SHA256: sumBytes([]byte("keep"))},
			{Path: ".stfolder/marker", Size: 4, SHA256: sumBytes([]byte("keep"))},
		})
		if err != nil || len(results) != 2 {
			t.Fatalf("Quarantine = %+v, %v", results, err)
		}
		for _, r := range results {
			if r.Status != quarantineStatusKept || !strings.Contains(r.Error, "protected") {
				t.Errorf("expected protected refusal, got %+v", r)
			}
		}
		if readFile(t, filepath.Join(cfg.LibrarySync.Root, "archive/protected.mp3")) != "keep" {
			t.Fatal("protected track was moved")
		}
	})

	t.Run("zero byte file works in quarantine", func(t *testing.T) {
		cfg := baseLocalConfig(t)
		const rel = "empty.mp3"
		full := putFile(t, cfg.LibrarySync.Root, rel, "")
		info, err := os.Stat(full)
		if err != nil {
			t.Fatal(err)
		}
		results, err := Quarantine(ctx, cfg, canonicalPath(t, cfg.LibrarySync.Root), []QuarantineEntry{{
			Path:    rel,
			Size:    0,
			ModTime: info.ModTime(),
			SHA256:  sumBytes(nil),
		}})
		if err != nil || len(results) != 1 || results[0].Status != quarantineStatusQuarantined || results[0].Quarantine == "" {
			t.Fatalf("zero-byte Quarantine = %+v, %v", results, err)
		}
		assertMissing(t, full)
		if got := readFile(t, results[0].Quarantine); got != "" {
			t.Fatalf("quarantined zero-byte file = %q", got)
		}
	})

	t.Run("exact spelling preserves case-variant aliases on absence and move", func(t *testing.T) {
		cfg := baseLocalConfig(t)
		original := putFile(t, cfg.LibrarySync.Root, "music/song.mp3", "local")
		info, err := os.Stat(original)
		if err != nil {
			t.Fatal(err)
		}
		// Absence verification succeeds for case-variant paths when only exact "music/song.mp3" exists.
		absRes, err := Quarantine(ctx, cfg, canonicalPath(t, cfg.LibrarySync.Root), []QuarantineEntry{
			{Path: "music/Song.mp3", Absent: true},
			{Path: "Music/song.mp3", Absent: true},
		})
		if err != nil || len(absRes) != 2 ||
			absRes[0].Status != quarantineStatusAbsent || absRes[1].Status != quarantineStatusAbsent {
			t.Fatalf("absent exact-spelling check = %+v, %v", absRes, err)
		}
		// Quarantine of a different-case alias refuses and leaves "music/song.mp3" untouched.
		moveRes, err := Quarantine(ctx, cfg, canonicalPath(t, cfg.LibrarySync.Root), []QuarantineEntry{
			{Path: "music/Song.mp3", Size: info.Size(), ModTime: info.ModTime(), SHA256: sumBytes([]byte("local"))},
			{Path: "Music/song.mp3", Size: info.Size(), ModTime: info.ModTime(), SHA256: sumBytes([]byte("local"))},
		})
		if err != nil || len(moveRes) != 2 ||
			moveRes[0].Status != quarantineStatusKept || moveRes[1].Status != quarantineStatusKept {
			t.Fatalf("alias quarantine must refuse: %+v, %v", moveRes, err)
		}
		if readFile(t, original) != "local" {
			t.Fatal("original file was modified")
		}
	})

	t.Run("redirected local state symlink after plan blocks apply", func(t *testing.T) {
		local, peer := recordPair(t)
		localFile := putFile(t, local.LibrarySync.Root, "target.mp3", "state-data\n")
		peerFile := putFile(t, peer.LibrarySync.Root, "target.mp3", "state-data\n")
		l := fixtureLibrary(t, local)
		plan, err := l.PlanDelete(ctx, []string{"target.mp3"})
		if err != nil {
			t.Fatal(err)
		}
		statePath, _ := recordPaths(local)
		if err := os.Symlink(localFile, statePath); err != nil {
			t.Fatal(err)
		}
		if outcomes, err := l.ApplyDelete(ctx, plan); err == nil || !strings.Contains(err.Error(), "protected library path") {
			t.Fatalf("expected protected path error after symlink redirect, got %+v, %v", outcomes, err)
		}
		if readFile(t, localFile) != "state-data\n" || readFile(t, peerFile) != "state-data\n" {
			t.Fatal("planned files were moved despite redirected state symlink")
		}
		if _, err := os.Stat(statePath); err != nil {
			t.Fatalf("state symlink left dangling: %v", err)
		}
	})
}

// The other folder holds a different file with the same bytes and time, so
// only the approved root itself can tell them apart.
func TestDeleteRefusesRedirectedPeerRoot(t *testing.T) {
	const alias, replaced, late = "alias redirected", "approved folder replaced by a symlink", "redirected after the last check"
	for _, test := range []struct {
		change string
		ssh    bool
	}{{alias, false}, {replaced, false}, {alias, true}, {replaced, true}, {late, true}} {
		t.Run(fmt.Sprintf("%s, ssh %v", test.change, test.ssh), func(t *testing.T) {
			if test.ssh && runtime.GOOS != "linux" {
				t.Skip("shell shim requires GNU tools")
			}
			ctx := context.Background()
			local, peer := baseLocalConfig(t), baseLocalConfig(t)
			parent := canonicalPath(t, t.TempDir())
			approved, other, root := filepath.Join(parent, "approved"), filepath.Join(parent, "other"), filepath.Join(parent, "alias")
			stamp := time.Unix(1_710_000_000, 0)
			for _, dir := range []string{local.LibrarySync.Root, approved, other} {
				if err := os.Chtimes(putFile(t, dir, "song.mp3", "audio"), stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(approved, root); err != nil {
				t.Fatal(err)
			}
			redirect := func() {
				if err := errors.Join(os.Remove(root), os.Symlink(other, root)); err != nil {
					t.Error(err)
				}
			}
			kept := approved
			if test.change == replaced {
				root, kept = approved, approved+".saved"
				redirect = func() {
					if err := errors.Join(os.Rename(approved, kept), os.Symlink(other, approved)); err != nil {
						t.Error(err)
					}
				}
			}
			peer.LibrarySync.Root = root
			peer.Sources[0].TargetDir = filepath.Join(root, "archive")
			body, err := config.MarshalCanonical(peer)
			if err != nil {
				t.Fatal(err)
			}
			local.LibrarySync.Peer = config.LibraryPeer{Root: root, UDLConfig: putFile(t, t.TempDir(), "peer.yaml", string(body))}
			if test.ssh {
				local.LibrarySync.Peer.SSHHost, local.LibrarySync.Peer.UDLPath = "peer-box", "/usr/local/bin/udl"
			}
			l := fixtureLibrary(t, local)
			if test.ssh {
				l.peer = sshFS{host: "peer-box", root: root, run: func(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
					command := args[len(args)-1]
					_, expected, _ := strings.Cut(command, "--expect-root ")
					expected = strings.Trim(strings.TrimSuffix(expected, " --json"), "'")
					switch {
					case strings.Contains(command, " ids --protected-only "):
						reply, err := ProtectedRecordPaths(peer, expected)
						return errors.Join(err, json.NewEncoder(out).Encode(reply))
					case strings.Contains(command, " library quarantine "):
						if test.change == late {
							redirect()
						}
						var entries []QuarantineEntry
						if err := json.NewDecoder(in).Decode(&entries); err != nil {
							return err
						}
						results, err := Quarantine(ctx, peer, expected, entries)
						if err != nil {
							return err
						}
						return json.NewEncoder(out).Encode(results)
					}
					cmd := exec.CommandContext(ctx, "sh", "-c", command)
					cmd.Stdin, cmd.Stdout = in, out
					return cmd.Run()
				}}
			}
			plan, err := l.PlanDelete(ctx, []string{"song.mp3"})
			if err != nil {
				t.Fatal(err)
			}
			if test.change != late {
				redirect()
			}
			results, err := l.ApplyDelete(ctx, plan)
			if err == nil {
				t.Errorf("delete through a redirected peer root = %+v", results)
			}
			for _, dir := range []string{local.LibrarySync.Root, kept, other} {
				if data, err := os.ReadFile(filepath.Join(dir, "song.mp3")); err != nil || string(data) != "audio" {
					t.Errorf("file moved from %s: %v", filepath.Base(dir), err)
				}
				if _, err := os.Lstat(filepath.Join(dir, quarantineDirName)); !os.IsNotExist(err) {
					t.Errorf("quarantine created in %s", filepath.Base(dir))
				}
			}
		})
	}
}

func TestFixture27Files24Rows25ArchiveIDs(t *testing.T) {
	local, peer := recordPair(t)
	ctx := context.Background()

	type snapshot struct {
		bytes []byte
		info  os.FileInfo
	}
	originals := make(map[string]snapshot)
	var stateBuf, archiveBuf strings.Builder
	for i := 1; i <= 27; i++ {
		rel := fmt.Sprintf("archive/track-%02d.mp3", i)
		body := fmt.Sprintf("synthetic-audio-payload-%02d", i)
		lp := putFile(t, local.LibrarySync.Root, rel, body)
		pp := putFile(t, peer.LibrarySync.Root, rel, body)
		for _, p := range []string{lp, pp} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			originals[p] = snapshot{bytes: []byte(body), info: info}
		}
		if i <= 24 {
			id := fmt.Sprintf("%d", 1000+i)
			fmt.Fprintf(&stateBuf, "soundcloud %s %s\n", id, lp)
			fmt.Fprintf(&archiveBuf, "soundcloud %s\n", id)
		}
	}
	// One extra archive-only ID with no state row.
	archiveBuf.WriteString("soundcloud 9999\n")

	localState, localArchive := recordPaths(local)
	if err := os.WriteFile(localState, []byte(stateBuf.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localArchive, []byte(archiveBuf.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{localState, localArchive} {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		originals[p] = snapshot{bytes: data, info: info}
	}

	l := fixtureLibrary(t, local)

	// 1. Plain status: exit 0 (Changed() == false), still lists 3 unmapped, 1 archive-only, 24 missing mappings.
	plain, err := l.Status(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if plain.Changed() {
		t.Fatalf("plain status should not be changed: %+v", plain)
	}
	wantUnmapped := []string{"archive/track-25.mp3", "archive/track-26.mp3", "archive/track-27.mp3"}
	checkNotes := func(status Status) {
		t.Helper()
		if got := findingPaths(status.Notes, kindNoRecord); !reflect.DeepEqual(got, wantUnmapped) {
			t.Fatalf("files without a record = %v, want %v", got, wantUnmapped)
		}
		if got := findingPaths(status.Notes, kindIDMissing); len(got) != 24 {
			t.Fatalf("IDs missing on the peer = %v, want 24", got)
		}
		archived := slices.DeleteFunc(slices.Clone(status.Notes), func(f StatusFinding) bool { return f.Kind != kindArchiveOnly })
		if len(archived) != 1 || archived[0].ProviderID != "9999" || archived[0].Side != "local" {
			t.Fatalf("archive-only IDs = %+v", archived)
		}
	}
	checkNotes(plain)

	// 2. Deep status: exit 5 (Changed() == true), names the 3 unmapped files and archive-only ID.
	deep, err := l.Status(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if !deep.Changed() {
		t.Fatalf("deep status should be changed: %+v", deep)
	}
	checkNotes(deep)

	// 3. Dry run: 0 copied, 24 would_record, 3 unmapped.
	dry, err := l.SyncAppendOnly(ctx, "", true)
	if err != nil {
		t.Fatal(err)
	}
	wouldRecord := 0
	for _, item := range dry.Items {
		if item.WouldRecordID != "" {
			wouldRecord++
		}
	}
	if dry.WouldCopy != 0 || dry.Copied != 0 || wouldRecord != 24 || dry.Unmapped != 3 || dry.Unrecorded != 0 || dry.Failed != 0 || dry.RecordConflicts != 0 {
		t.Fatalf("dry run = %+v (wouldRecord=%d)", dry, wouldRecord)
	}

	// 4. Real sync: 0 copied, 24 recorded on peer, 3 unmapped.
	synced, err := l.SyncAppendOnly(ctx, "", false)
	if err != nil {
		t.Fatal(err)
	}
	recorded := 0
	for _, item := range synced.Items {
		if item.RecordedID != "" {
			recorded++
		}
	}
	if synced.Copied != 0 || recorded != 24 || synced.Unmapped != 3 || synced.Unrecorded != 0 || synced.Failed != 0 || synced.RecordConflicts != 0 {
		t.Fatalf("sync = %+v (recorded=%d)", synced, recorded)
	}

	// 5. Rerun: 0 copied, 0 newly recorded, 24 already_present, 3 unmapped.
	rerun, err := l.SyncAppendOnly(ctx, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if rerun.Copied != 0 || rerun.AlreadyPresent != 24 || rerun.Unmapped != 3 || rerun.Unrecorded != 0 || rerun.Failed != 0 || rerun.RecordConflicts != 0 {
		t.Fatalf("rerun = %+v", rerun)
	}

	// 6. Every original audio file (bytes, inode, mtime, mode) and every original record file is untouched.
	for path, snap := range originals {
		after, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %q: %v", path, err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, snap.bytes) || !os.SameFile(snap.info, after) || !after.ModTime().Equal(snap.info.ModTime()) || after.Mode() != snap.info.Mode() {
			t.Fatalf("original file %q changed: mode %v->%v mtime %v->%v", path, snap.info.Mode(), after.Mode(), snap.info.ModTime(), after.ModTime())
		}
	}
}

func TestPreUploadRecordConflictCopiesNothing(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name       string
		localState string
		peerState  string
	}{
		{
			name:       "destination path claimed by another ID",
			localState: "soundcloud 101 new.mp3\n",
			peerState:  "soundcloud 202 new.mp3\n",
		},
		{
			name:       "ID already recorded for another path",
			localState: "soundcloud 101 new.mp3\n",
			peerState:  "soundcloud 101 other.mp3\n",
		},
		{
			name:       "unknown sender over owned receiver path",
			localState: "",
			peerState:  "soundcloud 202 new.mp3\n",
		},
		{
			name:       "truncated receiver record",
			localState: "soundcloud 101 new.mp3\n",
			peerState:  "soundcloud 202 other.mp3", // no trailing newline
		},
		{
			name:       "unresolved state row on receiver",
			localState: "soundcloud 101 new.mp3\n",
			peerState:  "soundcloud 101 /outside/elsewhere.mp3\n",
		},
		{
			name:       "ambiguous ID across two other paths on receiver",
			localState: "soundcloud 101 new.mp3\n",
			peerState:  "soundcloud 101 other-a.mp3\nsoundcloud 101 other-b.mp3\n",
		},
		{
			name:       "ambiguous path with two IDs on receiver",
			localState: "soundcloud 101 new.mp3\n",
			peerState:  "soundcloud 101 other.mp3\nsoundcloud 202 other.mp3\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			local, peer := recordPair(t)
			putFile(t, local.LibrarySync.Root, "archive/new.mp3", "fresh-audio")
			localState, _ := recordPaths(local)
			peerState, _ := recordPaths(peer)
			if tc.localState != "" {
				if err := os.WriteFile(localState, []byte(tc.localState), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.peerState != "" {
				if err := os.WriteFile(peerState, []byte(tc.peerState), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			l := fixtureLibrary(t, local)
			dry, err := l.SyncAppendOnly(ctx, "", true)
			if err != nil || dry.WouldCopy != 0 || dry.RecordConflicts != 1 {
				t.Fatalf("dry-run = %+v, %v, want 0 would_copy and 1 record_conflict", dry, err)
			}
			report, err := l.SyncAppendOnly(ctx, "", false)
			if err != nil {
				t.Fatalf("unexpected source error: %v", err)
			}
			if report.Copied != 0 || report.RecordConflicts != 1 {
				t.Fatalf("report = %+v, want 0 copied and 1 record_conflict", report)
			}
			assertMissing(t, filepath.Join(peer.LibrarySync.Root, "archive/new.mp3"))
		})
	}
}

func TestPendingAppendLockRefusedForReceiveAndRecord(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"configured", "resolved"} {
		t.Run(kind, func(t *testing.T) {
			cfg := baseLocalConfig(t)
			state, _ := recordPaths(cfg)
			var lockPath string
			if kind == "configured" {
				lockPath = state + ".append.lock"
			} else {
				actual := putFile(t, t.TempDir(), "real.sync.scdl", "")
				if err := os.Symlink(actual, state); err != nil {
					t.Fatal(err)
				}
				lockPath = actual + ".append.lock"
			}
			if err := os.WriteFile(lockPath, []byte("pending\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			// 1. ReceiveAppendOnly refuses and publishes nothing.
			req := ReceiveRequest{
				RelativePath: "archive/incoming.mp3",
				SHA256:       sumBytes([]byte("audio")),
				Size:         5,
				ProviderID:   "321",
			}
			if _, err := ReceiveAppendOnly(ctx, cfg, "archive", req, strings.NewReader("audio")); err == nil || !strings.Contains(err.Error(), "pending append lock") {
				t.Fatalf("ReceiveAppendOnly err = %v, want pending append lock", err)
			}
			assertMissing(t, filepath.Join(cfg.LibrarySync.Root, "archive/incoming.mp3"))

			// 2. RecordAppendOnly and PreviewAppendOnly also refuse.
			putFile(t, cfg.LibrarySync.Root, "archive/existing.mp3", "audio")
			entry := RecordEntry{RelativePath: "archive/existing.mp3", SHA256: sumBytes([]byte("audio")), ProviderID: "321"}
			recRes := RecordAppendOnly(cfg, "archive", []RecordEntry{entry})
			if len(recRes) != 1 || recRes[0].RecordedID != "" || !strings.Contains(recRes[0].IDNotRecorded, "pending append lock") {
				t.Fatalf("RecordAppendOnly = %+v", recRes)
			}
			prevRes := PreviewAppendOnly(cfg, "archive", []RecordEntry{entry})
			if len(prevRes) != 1 || prevRes[0].WouldRecordID != "" || !strings.Contains(prevRes[0].IDNotRecorded, "pending append lock") {
				t.Fatalf("PreviewAppendOnly = %+v", prevRes)
			}
		})
	}
}

func TestReceiveAppendOnlyPayloadValidationAndIdempotency(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name    string
		reqSize int64
		reqHash string
		payload string
	}{
		{"short payload", 10, sumBytes([]byte("short")), "short"},
		{"long payload with trailing bytes", 5, sumBytes([]byte("hello")), "helloEXTRA"},
		{"mismatched sha256", 5, strings.Repeat("a", 64), "hello"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseLocalConfig(t)
			req := ReceiveRequest{
				RelativePath: "archive/bad.mp3",
				SHA256:       tc.reqHash,
				Size:         tc.reqSize,
				ProviderID:   "401",
			}
			if _, err := ReceiveAppendOnly(ctx, cfg, "archive", req, strings.NewReader(tc.payload)); err == nil {
				t.Fatalf("%s unexpectedly succeeded", tc.name)
			}
			assertMissing(t, filepath.Join(cfg.LibrarySync.Root, "archive/bad.mp3"))
			stages, _ := filepath.Glob(filepath.Join(cfg.LibrarySync.Root, "archive/.udl-stage-*"))
			if len(stages) != 0 {
				t.Fatalf("staging left behind: %v", stages)
			}
		})
	}

	t.Run("existing identical destination succeeds and appends records", func(t *testing.T) {
		cfg := baseLocalConfig(t)
		putFile(t, cfg.LibrarySync.Root, "archive/same.mp3", "identical-bytes")
		req := ReceiveRequest{
			RelativePath: "archive/same.mp3",
			SHA256:       sumBytes([]byte("identical-bytes")),
			Size:         int64(len("identical-bytes")),
			ProviderID:   "402",
		}
		res, err := ReceiveAppendOnly(ctx, cfg, "archive", req, strings.NewReader("identical-bytes"))
		if err != nil || res.RecordedID != "402" || res.IDNotRecorded != "" {
			t.Fatalf("identical EEXIST = %+v, %v", res, err)
		}
		state, archive := recordPaths(cfg)
		if !strings.Contains(readFile(t, state), "soundcloud 402 ") || !strings.Contains(readFile(t, archive), "soundcloud 402\n") {
			t.Fatalf("records not appended: state=%q archive=%q", readFile(t, state), readFile(t, archive))
		}
	})

	t.Run("empty provider_id publishes unowned path with no id", func(t *testing.T) {
		cfg := baseLocalConfig(t)
		req := ReceiveRequest{
			RelativePath: "archive/untagged.mp3",
			SHA256:       sumBytes([]byte("raw-audio")),
			Size:         int64(len("raw-audio")),
			ProviderID:   "",
		}
		res, err := ReceiveAppendOnly(ctx, cfg, "archive", req, strings.NewReader("raw-audio"))
		if err != nil || res.RecordedID != "" || res.IDNotRecorded != "no id" {
			t.Fatalf("empty provider_id = %+v, %v", res, err)
		}
		if readFile(t, filepath.Join(cfg.LibrarySync.Root, "archive/untagged.mp3")) != "raw-audio" {
			t.Fatal("audio not published")
		}
		state, archive := recordPaths(cfg)
		assertMissing(t, state)
		assertMissing(t, archive)
	})
}

func TestUnreadableFileDoesNotBlockOtherFilesOrSources(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 is still readable as root")
	}
	local, peer := recordPair(t)
	// Add a second append-only source on both sides.
	addSecond := func(c *config.Config) {
		c.Sources = append(c.Sources, config.Source{
			ID: "second", Type: config.SourceTypeSoundCloud, Adapter: config.AdapterSpec{Kind: "scdl"},
			URL: "https://soundcloud.com/example/sets/second", StateFile: "second.sync.scdl",
			TargetDir: filepath.Join(c.LibrarySync.Root, "second"),
			Sync:      config.SyncPolicy{AppendOnly: true},
		})
	}
	addSecond(&local)
	addSecond(&peer)
	writePeerConfig(t, local.LibrarySync.Peer.UDLConfig, peer)

	bad := putFile(t, local.LibrarySync.Root, "archive/locked.mp3", "secret")
	if err := os.Chmod(bad, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(bad, 0o600) })

	good1 := putFile(t, local.LibrarySync.Root, "archive/good.mp3", "good-one")
	good2 := putFile(t, local.LibrarySync.Root, "second/good2.mp3", "good-two")
	putFile(t, local.Defaults.StateDir, "archive.sync.scdl", fmt.Sprintf("soundcloud 11 %s\nsoundcloud 12 %s\n", bad, good1))
	putFile(t, local.Defaults.StateDir, "second.sync.scdl", fmt.Sprintf("soundcloud 21 %s\n", good2))

	l := fixtureLibrary(t, local)
	ctx := context.Background()

	// Deep status reports the unreadable file and marks Changed().
	deep, err := l.Status(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if !deep.Changed() || !slices.Contains(findingPaths(deep.Problems, kindUnreadable), "archive/locked.mp3") {
		t.Fatalf("deep status unreadable = %+v", deep.Problems)
	}

	// Sync fails only the unreadable file and copies both good files across sources.
	report, err := l.SyncAppendOnly(ctx, "", false)
	if err != nil {
		t.Fatalf("unexpected fatal error: %v", err)
	}
	if report.Failed != 1 || report.Copied != 2 {
		t.Fatalf("report = %+v, want Failed=1 Copied=2", report)
	}
	if readFile(t, filepath.Join(peer.LibrarySync.Root, "archive/good.mp3")) != "good-one" {
		t.Fatal("same-source good file not copied")
	}
	if readFile(t, filepath.Join(peer.LibrarySync.Root, "second/good2.mp3")) != "good-two" {
		t.Fatal("other-source good file not copied")
	}
}

func TestSSHCallCountConstantFor150UnchangedFiles(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires GNU find and sha256sum")
	}
	local, peer := recordPair(t)
	var localState, peerState, archiveBuf strings.Builder
	for i := 1; i <= 150; i++ {
		rel := fmt.Sprintf("archive/item-%03d.mp3", i)
		body := fmt.Sprintf("track-content-%03d", i)
		lp := putFile(t, local.LibrarySync.Root, rel, body)
		pp := putFile(t, peer.LibrarySync.Root, rel, body)
		id := fmt.Sprintf("%d", 5000+i)
		fmt.Fprintf(&localState, "soundcloud %s %s\n", id, lp)
		fmt.Fprintf(&peerState, "soundcloud %s %s\n", id, pp)
		fmt.Fprintf(&archiveBuf, "soundcloud %s\n", id)
	}
	ls, la := recordPaths(local)
	ps, pa := recordPaths(peer)
	_ = os.WriteFile(ls, []byte(localState.String()), 0o600)
	_ = os.WriteFile(la, []byte(archiveBuf.String()), 0o600)
	_ = os.WriteFile(ps, []byte(peerState.String()), 0o600)
	_ = os.WriteFile(pa, []byte(archiveBuf.String()), 0o600)

	local.LibrarySync.Peer.SSHHost = "peer-box"
	local.LibrarySync.Peer.UDLPath = "/usr/local/bin/udl"
	l := fixtureLibrary(t, local)

	sshCalls := 0
	l.peer = sshFS{
		host: "peer-box",
		root: peer.LibrarySync.Root,
		run: func(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
			sshCalls++
			if _, ok := ctx.Deadline(); !ok {
				t.Fatalf("SSH call %d missing deadline", sshCalls)
			}
			cmd := args[len(args)-1]
			switch {
			case strings.Contains(cmd, "append-only ids --protected-only"):
				resp, err := ProtectedRecordPaths(peer, peer.LibrarySync.Root)
				if err != nil {
					return err
				}
				return json.NewEncoder(out).Encode(resp)
			case strings.Contains(cmd, "append-only ids --source"):
				resp, err := AppendOnlyIDs(peer, "archive")
				if err != nil {
					return err
				}
				return json.NewEncoder(out).Encode(resp)
			default:
				c := exec.CommandContext(ctx, "sh", "-c", cmd)
				c.Stdin, c.Stdout = in, out
				return c.Run()
			}
		},
	}

	report, err := l.SyncAppendOnly(context.Background(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if report.AlreadyPresent != 150 || report.Copied != 0 || report.Failed != 0 {
		t.Fatalf("report = %+v", report)
	}
	if sshCalls > 5 {
		t.Fatalf("expected constant <= 5 SSH calls for 150 unchanged files, got %d", sshCalls)
	}
}

func TestSSHHashManyXargsExit123KeepsGoodHashes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires GNU xargs and sha256sum")
	}
	root := t.TempDir()
	putFile(t, root, "a.mp3", "alpha")
	putFile(t, root, "b.mp3", "beta")
	s := sshFS{
		host: "peer-box",
		root: root,
		run: func(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
			cmd := exec.CommandContext(ctx, "sh", "-c", args[len(args)-1])
			cmd.Stdin, cmd.Stdout = in, out
			return cmd.Run()
		},
	}
	hashes, errs, err := s.HashMany(context.Background(), []string{"a.mp3", "missing.mp3", "b.mp3"})
	if err != nil {
		t.Fatalf("xargs exit 123 should not be a fatal error: %v", err)
	}
	if hashes["a.mp3"] != sumBytes([]byte("alpha")) || hashes["b.mp3"] != sumBytes([]byte("beta")) {
		t.Fatalf("good hashes lost: %v", hashes)
	}
	if errs["missing.mp3"] == nil {
		t.Fatalf("missing file not reported as per-file error: %v", errs)
	}
}

func TestTransportFailuresDuringDeleteAndSync(t *testing.T) {
	ctx := context.Background()

	t.Run("delete peer transport failure reports unknown and keeps local", func(t *testing.T) {
		for _, mode := range []string{"exit255", "deadline", "invalid-json"} {
			t.Run(mode, func(t *testing.T) {
				local, peer := recordPair(t)
				const rel = "keep-me.mp3"
				localFile := putFile(t, local.LibrarySync.Root, rel, "local-bytes")
				putFile(t, peer.LibrarySync.Root, rel, "peer-bytes")
				local.LibrarySync.Peer.SSHHost = "peer-box"
				local.LibrarySync.Peer.UDLPath = "/usr/local/bin/udl"
				l := fixtureLibrary(t, local)

				l.peer = sshFS{
					host: "peer-box",
					root: peer.LibrarySync.Root,
					run: func(callCtx context.Context, args []string, in io.Reader, out io.Writer) error {
						cmd := args[len(args)-1]
						if strings.Contains(cmd, "append-only ids --protected-only") {
							resp, err := ProtectedRecordPaths(peer, peer.LibrarySync.Root)
							if err != nil {
								return err
							}
							return json.NewEncoder(out).Encode(resp)
						}
						if strings.Contains(cmd, " library quarantine ") {
							switch mode {
							case "exit255":
								return &transportError{err: exec.Command("sh", "-c", "exit 255").Run()}
							case "deadline":
								return &transportError{err: context.DeadlineExceeded}
							case "invalid-json":
								_, _ = io.WriteString(out, "{not-valid-json")
								return nil
							}
						}
						if runtime.GOOS == "linux" {
							c := exec.CommandContext(callCtx, "sh", "-c", cmd)
							c.Stdin, c.Stdout = in, out
							return c.Run()
						}
						return nil
					},
				}

				if runtime.GOOS != "linux" {
					t.Skip("shell shim requires Linux")
				}
				plan, err := l.PlanDelete(ctx, []string{rel})
				if err != nil {
					t.Fatal(err)
				}
				outcomes, err := l.ApplyDelete(ctx, plan)
				if err == nil {
					t.Fatalf("expected error for %s", mode)
				}
				if outcomes[0].PeerStatus != quarantineStatusUnknown || outcomes[0].LocalStatus != quarantineStatusKept {
					t.Fatalf("mode %s outcomes = %+v, want peer=unknown local=kept", mode, outcomes[0])
				}
				if readFile(t, localFile) != "local-bytes" {
					t.Fatal("local file was unexpectedly modified")
				}
			})
		}
	})

	t.Run("sync transport failure ends the run immediately", func(t *testing.T) {
		local, peer := recordPair(t)
		addSecond := func(c *config.Config) {
			c.Sources = append(c.Sources, config.Source{
				ID: "second", Type: config.SourceTypeSoundCloud, Adapter: config.AdapterSpec{Kind: "scdl"},
				URL: "https://soundcloud.com/example/sets/second", StateFile: "second.sync.scdl",
				TargetDir: filepath.Join(c.LibrarySync.Root, "second"),
				Sync:      config.SyncPolicy{AppendOnly: true},
			})
		}
		addSecond(&local)
		addSecond(&peer)
		writePeerConfig(t, local.LibrarySync.Peer.UDLConfig, peer)
		local.LibrarySync.Peer.SSHHost = "peer-box"
		local.LibrarySync.Peer.UDLPath = "/usr/local/bin/udl"
		l := fixtureLibrary(t, local)

		sawSecond := false
		l.peer = sshFS{
			host: "peer-box",
			root: peer.LibrarySync.Root,
			run: func(callCtx context.Context, args []string, in io.Reader, out io.Writer) error {
				cmd := args[len(args)-1]
				if strings.Contains(cmd, "second") {
					sawSecond = true
				}
				if strings.Contains(cmd, "append-only ids --protected-only") {
					resp, err := ProtectedRecordPaths(peer, peer.LibrarySync.Root)
					if err != nil {
						return err
					}
					return json.NewEncoder(out).Encode(resp)
				}
				if strings.Contains(cmd, "append-only ids --source") {
					return &transportError{err: context.DeadlineExceeded}
				}
				return nil
			},
		}

		_, err := l.SyncAppendOnly(ctx, "", false)
		if !isTransportError(err) {
			t.Fatalf("expected transport error, got %v", err)
		}
		if sawSecond {
			t.Fatal("sync continued to second source after transport failure")
		}
	})
}

func TestEverySSHCallSetsContextDeadline(t *testing.T) {
	type callRecord struct {
		name      string
		remaining time.Duration
	}
	var recorded []callRecord
	recordDeadline := func(name string) sshRunner {
		return func(ctx context.Context, _ []string, _ io.Reader, out io.Writer) error {
			dl, ok := ctx.Deadline()
			if !ok {
				t.Errorf("%s: missing context deadline", name)
				return nil
			}
			recorded = append(recorded, callRecord{name: name, remaining: time.Until(dl)})
			switch name {
			case "Stat", "DeleteStat":
				_, _ = io.WriteString(out, "\x001\x00100.0\x00")
			case "Hash":
				_, _ = io.WriteString(out, strings.Repeat("a", 64)+"  x\n")
			case "HashMany":
				_, _ = io.WriteString(out, strings.Repeat("a", 64)+"  a.mp3\x00")
			case "ids":
				_ = json.NewEncoder(out).Encode(IDsResponse{
					Version: PolicyVersion, Root: "/srv/music", Paths: map[string]ProviderMapping{},
					AppendFolders: []AppendFolderPolicy{}, ArchiveOnly: []string{}, Unresolved: []string{},
				})
			case "record":
				_ = json.NewEncoder(out).Encode([]RecordResult{{RelativePath: "archive/a.mp3", RecordedID: "1"}})
			case "check-record":
				_ = json.NewEncoder(out).Encode([]RecordResult{{RelativePath: "archive/a.mp3", WouldRecordID: "1"}})
			case "receive":
				_ = json.NewEncoder(out).Encode(RecordResult{RelativePath: "archive/a.mp3", RecordedID: "1"})
			case "quarantine":
				_ = json.NewEncoder(out).Encode([]QuarantineResult{{Path: "a.mp3", Status: quarantineStatusAbsent}})
			}
			return nil
		}
	}

	ctx := context.Background()
	makeSSH := func(name string) sshFS {
		return sshFS{host: "peer-box", root: "/srv/music", run: recordDeadline(name)}
	}
	makePeer := func(name string) recordPeer {
		return recordPeer{
			settings: config.LibraryPeer{SSHHost: "peer-box", Root: "/srv/music", UDLPath: "/usr/bin/udl", UDLConfig: "/etc/udl.yaml"},
			run:      recordDeadline(name),
		}
	}

	_ = makeSSH("Check").Check(ctx)
	_, _ = makeSSH("List").List(ctx, ".")
	_, _ = makeSSH("Stat").Stat(ctx, "a.mp3")
	_, _ = makeSSH("DeleteStat").DeleteStat(ctx, "a.mp3")
	_, _ = makeSSH("Hash").Hash(ctx, "a.mp3")
	_, _, _ = makeSSH("HashMany").HashMany(ctx, []string{"a.mp3"})
	_ = makeSSH("Read").Read(ctx, "a.mp3", io.Discard)
	_, _ = makePeer("ids").ids(ctx, "")
	_, _ = makePeer("record").record(ctx, "archive", []RecordEntry{{RelativePath: "archive/a.mp3", SHA256: strings.Repeat("a", 64), ProviderID: "1"}}, false)
	_, _ = makePeer("check-record").record(ctx, "archive", []RecordEntry{{RelativePath: "archive/a.mp3", SHA256: strings.Repeat("a", 64), ProviderID: "1"}}, true)
	_, _ = makePeer("receive").receive(ctx, "archive", ReceiveRequest{RelativePath: "archive/a.mp3", SHA256: strings.Repeat("a", 64), Size: 1, ProviderID: "1"}, strings.NewReader("x"))
	_, _ = makePeer("quarantine").quarantine(ctx, "/srv/music", []QuarantineEntry{{Path: "a.mp3", Absent: true}})

	if len(recorded) != 12 {
		t.Fatalf("expected 12 SSH calls recorded, got %d: %+v", len(recorded), recorded)
	}
	longOps := map[string]bool{"Hash": true, "HashMany": true, "Read": true, "receive": true}
	for _, rec := range recorded {
		if longOps[rec.name] {
			if rec.remaining <= 2*time.Minute || rec.remaining > 31*time.Minute {
				t.Errorf("%s deadline %v not in (2m, 31m]", rec.name, rec.remaining)
			}
		} else {
			if rec.remaining <= 0 || rec.remaining > 2*time.Minute+time.Second {
				t.Errorf("%s deadline %v not in (0, 2m]", rec.name, rec.remaining)
			}
		}
	}
}

func findingPaths(findings []StatusFinding, kind string) []string {
	var paths []string
	for _, finding := range findings {
		if finding.Kind == kind {
			paths = append(paths, finding.Path)
		}
	}
	return paths
}

func TestStatusReportsDifferencesAndRecordProblems(t *testing.T) {
	ctx := context.Background()

	t.Run("append-only size difference fails plain status", func(t *testing.T) {
		local, peer := recordPair(t)
		putFile(t, local.LibrarySync.Root, "archive/diff.mp3", "short")
		putFile(t, peer.LibrarySync.Root, "archive/diff.mp3", "much-longer")
		l := fixtureLibrary(t, local)
		st, err := l.Status(ctx, false)
		if err != nil || !st.Changed() || len(st.SizeDifferences) != 1 || st.SizeDifferences[0].Path != "archive/diff.mp3" {
			t.Fatalf("status = %+v, %v", st, err)
		}
	})

	t.Run("same size different bytes caught only by deep status", func(t *testing.T) {
		local, peer := recordPair(t)
		putFile(t, local.LibrarySync.Root, "same-size.mp3", "AAAA")
		putFile(t, peer.LibrarySync.Root, "same-size.mp3", "BBBB")
		l := fixtureLibrary(t, local)
		plain, err := l.Status(ctx, false)
		if err != nil || plain.Changed() {
			t.Fatalf("plain status = %+v, %v", plain, err)
		}
		deep, err := l.Status(ctx, true)
		if err != nil || !deep.Changed() || len(deep.ContentDifferences) != 1 || deep.ContentDifferences[0] != "same-size.mp3" {
			t.Fatalf("deep status = %+v, %v", deep, err)
		}
	})

	t.Run("recorded track missing on local, peer, and both", func(t *testing.T) {
		local, peer := recordPair(t)
		lp := filepath.Join(local.LibrarySync.Root, "archive/gone-both.mp3")
		pp := filepath.Join(peer.LibrarySync.Root, "archive/gone-both.mp3")
		onlyPeerMissing := putFile(t, local.LibrarySync.Root, "archive/gone-peer.mp3", "audio")
		ls, _ := recordPaths(local)
		ps, _ := recordPaths(peer)
		_ = os.WriteFile(ls, []byte(fmt.Sprintf("soundcloud 1 %s\nsoundcloud 2 %s\n", lp, onlyPeerMissing)), 0o600)
		_ = os.WriteFile(ps, []byte(fmt.Sprintf("soundcloud 1 %s\nsoundcloud 2 %s\n", pp, filepath.Join(peer.LibrarySync.Root, "archive/gone-peer.mp3"))), 0o600)

		l := fixtureLibrary(t, local)
		st, err := l.Status(ctx, false)
		if err != nil || !st.Changed() {
			t.Fatalf("status = %+v, %v", st, err)
		}
		want := []string{"archive/gone-both.mp3 local", "archive/gone-both.mp3 peer", "archive/gone-peer.mp3 peer"}
		var got []string
		for _, finding := range st.Problems {
			if finding.Kind == kindMissingFile {
				got = append(got, finding.Path+" "+finding.Side)
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("missing recorded tracks = %v, want %v", got, want)
		}
	})

	t.Run("unresolved and conflicting records fail plain status", func(t *testing.T) {
		local, peer := recordPair(t)
		putFile(t, local.LibrarySync.Root, "archive/a.mp3", "audio")
		putFile(t, peer.LibrarySync.Root, "archive/a.mp3", "audio")
		ls, _ := recordPaths(local)
		ps, _ := recordPaths(peer)
		_ = os.WriteFile(ls, []byte("soundcloud 10 a.mp3\nsoundcloud 77 /outside/missing.mp3\n"), 0o600)
		_ = os.WriteFile(ps, []byte("soundcloud 20 a.mp3\n"), 0o600)

		l := fixtureLibrary(t, local)
		st, err := l.Status(ctx, false)
		if err != nil || !st.Changed() {
			t.Fatalf("status = %+v, %v", st, err)
		}
		sawUnresolved, sawConflict := false, false
		for _, issue := range st.Problems {
			if issue.Kind == kindUnresolved && issue.ProviderID == "77" {
				sawUnresolved = true
			}
			if issue.Kind == kindConflict && issue.Path == "archive/a.mp3" {
				sawConflict = true
			}
		}
		if !sawUnresolved || !sawConflict {
			t.Fatalf("problems = %+v, want unresolved + conflict", st.Problems)
		}
		if len(findingPaths(st.Notes, kindIDMissing)) != 0 {
			t.Fatalf("a conflicting ID is not a missing one: %+v", st.Notes)
		}
	})
}

func TestLocalRecordingRepairsRespectContextCancellation(t *testing.T) {
	local, peer := recordPair(t)
	var peerState, peerArchive strings.Builder
	var report TransferReport
	for i := 1; i <= 20; i++ {
		rel := fmt.Sprintf("archive/cancel-%02d.mp3", i)
		body := fmt.Sprintf("payload-%02d", i)
		putFile(t, local.LibrarySync.Root, rel, body)
		pp := putFile(t, peer.LibrarySync.Root, rel, body)
		id := fmt.Sprintf("%d", 8000+i)
		fmt.Fprintf(&peerState, "soundcloud %s %s\n", id, pp)
		fmt.Fprintf(&peerArchive, "soundcloud %s\n", id)
		report.Items = append(report.Items, TransferItem{
			SourceID: "archive",
			Path:     rel,
			Outcome:  outcomePresent,
			sum:      sumBytes([]byte(body)),
		})
	}
	ps, pa := recordPaths(peer)
	if err := os.WriteFile(ps, []byte(peerState.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pa, []byte(peerArchive.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	l := fixtureLibrary(t, local)
	recPeer, err := l.recordPeer()
	if err != nil {
		t.Fatal(err)
	}
	localResp, err := AppendOnlyIDs(local, "archive")
	if err != nil {
		t.Fatal(err)
	}
	peerResp, err := AppendOnlyIDs(peer, "archive")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.recordTransfers(ctx, &report, 0, "archive", false, recPeer, sourceIDs{resp: localResp}, sourceIDs{resp: peerResp}); err != context.Canceled {
		t.Fatalf("recordTransfers err = %v, want context.Canceled", err)
	}
	ls, la := recordPaths(local)
	assertMissing(t, ls)
	assertMissing(t, la)
}
