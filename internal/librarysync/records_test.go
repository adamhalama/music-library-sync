package librarysync

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/fileops"
)

func linkFixture(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func fixtureLibrary(t *testing.T, cfg config.Config) *Library {
	t.Helper()
	l, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestLibraryProtectsRecordTargets(t *testing.T) {
	for _, kind := range []string{"state", "archive", "archive override", "lock", "resolved lock", "chain", "parent", "configured"} {
		t.Run(kind, func(t *testing.T) {
			cfg, _ := recordPair(t)
			root, peer, dir := cfg.LibrarySync.Root, cfg.LibrarySync.Peer.Root, cfg.Defaults.StateDir
			state := filepath.Join(dir, cfg.Sources[0].StateFile)
			archive, err := config.ResolveArchiveFile(dir, cfg.Defaults.ArchiveFile, cfg.Sources[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			const name = "archive/protected"
			target := filepath.Join(root, name)
			switch kind {
			case "state":
				linkFixture(t, target, state)
			case "archive":
				linkFixture(t, target, archive)
			case "archive override":
				alias := filepath.Join(dir, "override")
				cfg.Sources[0].Adapter.ExtraArgs = []string{"--yt-dlp-args", "--download-archive '" + alias + "'"}
				linkFixture(t, target, alias)
			case "lock":
				linkFixture(t, target, state+".lock")
			case "resolved lock":
				actual := putFile(t, dir, "actual", "")
				linkFixture(t, actual, state)
				linkFixture(t, target, actual+".lock")
			case "chain":
				linkFixture(t, target, state+".next")
				linkFixture(t, state+".next", state)
			case "parent":
				linkFixture(t, filepath.Dir(target), filepath.Join(dir, "alias"))
				cfg.Sources[0].StateFile = "alias/protected"
			case "configured":
				cfg.Sources[0].StateFile = target
				if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
					t.Fatal(err)
				}
				linkFixture(t, putFile(t, dir, "external", ""), target)
			}
			if kind != "configured" {
				putFile(t, root, name, "soundcloud 1 song.mp3\n")
			}
			ctx := context.Background()
			// Exercise protection independently of the folder guard (matching peer policy).
			peerCfg, err := config.LoadSingleFile(cfg.LibrarySync.Peer.UDLConfig)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Sources[0].Sync.AppendOnly = false
			peerCfg.Sources[0].Sync.AppendOnly = false
			writePeerConfig(t, cfg.LibrarySync.Peer.UDLConfig, peerCfg)
			l := fixtureLibrary(t, cfg)
			if _, err := l.PlanDelete(ctx, []string{name}); err == nil || !strings.Contains(err.Error(), "protected library path") {
				t.Errorf("delete protection: %v", err)
			}
			if status, err := l.Status(ctx, false); err != nil || status.Changed() {
				t.Errorf("status: %+v, %v", status, err)
			}
			cfg.Sources[0].Sync.AppendOnly = true
			peerCfg.Sources[0].Sync.AppendOnly = true
			writePeerConfig(t, cfg.LibrarySync.Peer.UDLConfig, peerCfg)
			l = fixtureLibrary(t, cfg)
			if report, err := l.SyncAppendOnly(ctx, "", false); err != nil || len(report.Items) != 0 {
				t.Errorf("local record transferred: %+v, %v", report, err)
			}
			assertMissing(t, filepath.Join(peer, name))
			putFile(t, peer, name, "different peer bytes")
			if status, err := l.Status(ctx, false); err != nil || len(status.LocalOnly) != 0 || len(status.PeerOnly) != 0 ||
				len(status.AppendLocalOnly) != 0 || len(status.AppendPeerOnly) != 0 || len(status.SizeDifferences) != 0 {
				t.Errorf("append status leaked protected record: %+v, %v", status, err)
			}
			if report, err := l.SyncAppendOnly(ctx, "", false); err != nil || len(report.Items) != 0 {
				t.Errorf("peer record included: %+v, %v", report, err)
			}
		})
	}
}

func TestLibraryProtectsMissingRecordTargetFromPeer(t *testing.T) {
	cfg, _ := recordPair(t)
	const name = "archive/protected"
	target := filepath.Join(cfg.LibrarySync.Root, name)
	linkFixture(t, target, filepath.Join(cfg.Defaults.StateDir, cfg.Sources[0].StateFile))
	putFile(t, cfg.LibrarySync.Peer.Root, name, "peer file")
	l := fixtureLibrary(t, cfg)
	if status, err := l.Status(context.Background(), false); err != nil || len(status.LocalOnly) != 0 || len(status.PeerOnly) != 0 ||
		len(status.AppendLocalOnly) != 0 || len(status.AppendPeerOnly) != 0 || len(status.SizeDifferences) != 0 {
		t.Errorf("status leaked protected record: %+v, %v", status, err)
	}
	if report, err := l.SyncAppendOnly(context.Background(), "", false); err != nil || len(report.Items) != 0 {
		t.Errorf("transfer: %+v, %v", report, err)
	}
	assertMissing(t, target)
}

func writePeerConfig(t *testing.T, path string, cfg config.Config) {
	t.Helper()
	body, err := config.MarshalCanonical(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func recordPair(t *testing.T) (config.Config, config.Config) {
	t.Helper()
	local := baseLocalConfig(t)
	peer := baseLocalConfig(t)
	local.LibrarySync.Peer.Root = peer.LibrarySync.Root
	body, err := config.MarshalCanonical(peer)
	if err != nil {
		t.Fatal(err)
	}
	local.LibrarySync.Peer.UDLConfig = putFile(t, t.TempDir(), "peer.yaml", string(body))
	return local, peer
}

const trackName = "archive/nested/new song.mp3"

func trackEntry() RecordEntry {
	return RecordEntry{trackName, fmt.Sprintf("%x", sha256.Sum256([]byte("music"))), "123"}
}

func recordPaths(cfg config.Config) (string, string) {
	return filepath.Join(cfg.Defaults.StateDir, "archive.sync.scdl"), filepath.Join(cfg.Defaults.StateDir, "archive.archive.txt")
}

func statFixture(t *testing.T, name string) os.FileInfo {
	t.Helper()
	f, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestAppendRecordBothDirections(t *testing.T) {
	for _, side := range []string{"local", "peer"} {
		for _, initial := range []string{"missing", "published", "state only", "archive only"} {
			t.Run(side+"/"+initial, func(t *testing.T) {
				local, peer := recordPair(t)
				sender, receiver := local, peer
				if side == "local" {
					sender, receiver = peer, local
				}
				sent := putFile(t, sender.LibrarySync.Root, trackName, "music")
				received := filepath.Join(receiver.LibrarySync.Root, trackName)
				state, archive := recordPaths(receiver)
				senderState, senderArchive := recordPaths(sender)
				const original = "soundcloud 123 nested/new song.mp3\n"
				const idLine = "soundcloud 123\n"
				putFile(t, sender.Defaults.StateDir, filepath.Base(senderState), original)
				putFile(t, sender.Defaults.StateDir, filepath.Base(senderArchive), idLine)
				const oldState = "# untouched\r\nsoundcloud 7 old.mp3\n"
				const oldArchive = "other 999\nsoundcloud 7\n"
				resolved, err := fileops.ResolveSymlinks(received)
				if err != nil {
					t.Fatal(err)
				}
				newState := "soundcloud 123 " + resolved + "\n"
				a, b := oldState, oldArchive
				if initial == "state only" {
					a += newState
				}
				if initial == "archive only" {
					b += idLine
				}
				putFile(t, receiver.Defaults.StateDir, filepath.Base(state), a)
				putFile(t, receiver.Defaults.StateDir, filepath.Base(archive), b)
				before := map[string]os.FileInfo{sent: statFixture(t, sent)}
				if initial != "missing" {
					putFile(t, receiver.LibrarySync.Root, trackName, "music")
					before[received] = statFixture(t, received)
				}
				library := fixtureLibrary(t, local)
				run := func(dry bool) TransferReport {
					report, err := library.SyncAppendOnly(context.Background(), "archive", dry)
					if err != nil || report.Unrecorded != 0 {
						t.Fatalf("sync %+v %v", report, err)
					}
					return report
				}
				dry := run(true)
				if len(dry.Items) != 1 || dry.Items[0].WouldRecordID != "123" || dry.Items[0].Receiver != side || readFile(t, state) != a || readFile(t, archive) != b {
					t.Fatalf("dry run %+v", dry)
				}
				assertMissing(t, state+".lock")
				if initial == "missing" {
					assertMissing(t, received)
				}
				report := run(false)
				if len(report.Items) != 1 || report.Items[0].RecordedID != "123" || report.Items[0].Receiver != side || (report.Copied == 1) != (initial == "missing") {
					t.Fatalf("report %+v", report)
				}
				before[received] = statFixture(t, received)
				for i := 0; i < 2; i++ {
					if readFile(t, state) != oldState+newState || readFile(t, archive) != oldArchive+idLine || readFile(t, senderState) != original || readFile(t, senderArchive) != idLine {
						t.Fatalf("unexpected state %q expected %q archive %q", readFile(t, state), oldState+newState, readFile(t, archive))
					}
					for name, info := range before {
						after := statFixture(t, name)
						if !os.SameFile(info, after) || !info.ModTime().Equal(after.ModTime()) || readFile(t, name) != "music" {
							t.Fatalf("track changed %q", name)
						}
					}
					if i == 0 {
						if rerun := run(false); rerun.AlreadyPresent != 1 || rerun.Copied != 0 || len(rerun.Items) != 0 {
							t.Fatalf("rerun %+v", rerun)
						}
					}
				}
			})
		}
	}
}

func TestAppendRecordAmbiguousAndMissing(t *testing.T) {
	for _, tc := range []struct {
		rows     string
		reason   string
		conflict bool
	}{
		{"soundcloud 123 nested/new song.mp3\nsoundcloud 456 nested/new song.mp3\n", "ambiguous", true},
		{"soundcloud 123 nested/new song.mp3\nsoundcloud 123 renamed.mp3\n", "ambiguous", true},
		{"soundcloud 123 nested/New song.mp3\n", "no id", false},
		{"", "no id", false},
	} {
		local, peer := recordPair(t)
		putFile(t, local.LibrarySync.Root, trackName, "music")
		putFile(t, local.Defaults.StateDir, local.Sources[0].StateFile, tc.rows)
		report, err := fixtureLibrary(t, local).SyncAppendOnly(context.Background(), "", false)
		if tc.conflict {
			if err != nil || report.Copied != 0 || report.RecordConflicts != 1 || !strings.Contains(report.Items[0].Error, tc.reason) {
				t.Fatalf("rows %q: %+v %v", tc.rows, report, err)
			}
			assertMissing(t, filepath.Join(peer.LibrarySync.Root, trackName))
		} else {
			if err != nil || report.Copied != 1 || report.Unrecorded != 1 || report.Items[0].IDNotRecorded != tc.reason {
				t.Fatalf("rows %q: %+v %v", tc.rows, report, err)
			}
		}
		state, archive := recordPaths(peer)
		assertMissing(t, state)
		assertMissing(t, archive)
	}
}

func TestRecordAppendOnlyRefusesUnsafeEntries(t *testing.T) {
	cfg, _ := libraryFixture(t)
	file := putFile(t, cfg.LibrarySync.Root, trackName, "music")
	putFile(t, cfg.LibrarySync.Root, "other.mp3", "music")
	linkFixture(t, file, filepath.Join(cfg.Sources[0].TargetDir, "alias.mp3"))
	linkFixture(t, filepath.Dir(file), filepath.Join(cfg.Sources[0].TargetDir, "link"))
	for _, path := range []string{trackName, "archive/alias.mp3", "archive/link/new song.mp3", "other.mp3", "archive/../other.mp3", "archive/nested", "archive/missing", "archive/bad\nline.mp3", "bad id"} {
		e := trackEntry()
		switch path {
		case trackName:
			e.SHA256 = strings.Repeat("0", 64)
		case "bad id":
			e.ProviderID = "1\nsoundcloud 2"
		default:
			e.RelativePath = path
		}
		got := RecordAppendOnly(cfg, "archive", []RecordEntry{e})
		if len(got) != 1 || got[0].IDNotRecorded == "" || path == trackName && !strings.Contains(got[0].IDNotRecorded, "SHA-256") {
			t.Errorf("%q %+v", path, got)
		}
	}
	state, archive := recordPaths(cfg)
	assertMissing(t, state)
	assertMissing(t, archive)
}

func TestRecordAppendOnlyRecordBoundaries(t *testing.T) {
	for _, kind := range []string{"state", "archive", "state inside", "archive inside", "lock inside", "hard link", "missing parent"} {
		t.Run(kind, func(t *testing.T) {
			cfg, _ := libraryFixture(t)
			file := putFile(t, cfg.LibrarySync.Root, trackName, "music")
			state, archive := recordPaths(cfg)
			name, other := state, archive
			if strings.HasPrefix(kind, "archive") {
				name, other = archive, state
			}
			reason := "record file ends mid-line"
			switch kind {
			case "state inside", "archive inside", "lock inside":
				if kind == "lock inside" {
					name = state + ".lock"
				}
				linkFixture(t, putFile(t, cfg.LibrarySync.Root, "archive/record", "existing\n"), name)
				reason = "inside library root"
			case "hard link":
				if err := os.Link(file, name); err != nil {
					t.Fatal(err)
				}
				reason = "one link"
			case "missing parent":
				cfg.Defaults.ArchiveFile = "missing/record"
				name = file
				reason = "no such file"
			default:
				putFile(t, cfg.Defaults.StateDir, filepath.Base(name), "soundcloud 77 unfinished")
			}
			before, bytes := statFixture(t, name), readFile(t, name)
			r := RecordAppendOnly(cfg, "archive", []RecordEntry{trackEntry()})
			if len(r) != 1 || !strings.Contains(r[0].IDNotRecorded, reason) {
				t.Fatalf("result %+v", r)
			}
			if readFile(t, name) != bytes || !statFixture(t, name).ModTime().Equal(before.ModTime()) {
				t.Fatal("record changed")
			}
			assertMissing(t, other)
		})
	}
}

func TestRecordAppendOnlyLockAliasAndConcurrentCalls(t *testing.T) {
	cfg, _ := libraryFixture(t)
	file := putFile(t, cfg.LibrarySync.Root, trackName, "music")
	state, archive := recordPaths(cfg)
	target := filepath.Join(t.TempDir(), "actual")
	linkFixture(t, target, state)
	release, busy, err := engine.TryLockSourceState(target)
	if busy || err != nil {
		t.Fatal(err)
	}
	record := func() RecordResult { return RecordAppendOnly(cfg, "archive", []RecordEntry{trackEntry()})[0] }
	r := record()
	release()
	if r.IDNotRecorded != "source busy" {
		t.Fatalf("alias lock %+v", r)
	}
	assertMissing(t, target)
	assertMissing(t, archive)
	start := make(chan struct{})
	results := make(chan RecordResult, 8)
	for range cap(results) {
		go func() { <-start; results <- record() }()
	}
	close(start)
	successes := 0
	for range cap(results) {
		r := <-results
		if r.RecordedID == "123" {
			successes++
		} else if r.IDNotRecorded != "source busy" {
			t.Fatalf("result %+v", r)
		}
	}
	file, err = filepath.EvalSymlinks(file)
	if err != nil {
		t.Fatal(err)
	}
	if successes == 0 || readFile(t, target) != "soundcloud 123 "+file+"\n" || readFile(t, archive) != "soundcloud 123\n" {
		t.Fatal("missing or duplicate record")
	}
	if link, err := os.Readlink(state); err != nil || link != target {
		t.Fatalf("state alias %q %v", link, err)
	}
	for _, name := range []string{target, archive} {
		if statFixture(t, name).Mode().Perm() != 0600 {
			t.Fatalf("permissions %s", name)
		}
	}
}

func TestConfiguredPeerRecordTargets(t *testing.T) {
	local, peer := recordPair(t)
	state, archive := recordPaths(peer)
	linkFixture(t, putFile(t, peer.LibrarySync.Root, "archive/metadata", "soundcloud 19 old.mp3\n"), state)
	linkFixture(t, putFile(t, peer.LibrarySync.Root, "ordinary/metadata", "soundcloud 19\n"), archive)
	l := fixtureLibrary(t, local)
	ctx := context.Background()
	if _, err := l.PlanDelete(ctx, []string{"ordinary/metadata"}); err == nil || !strings.Contains(err.Error(), "protected library path") {
		t.Errorf("peer deletion plan: %v", err)
	}
	if got, err := l.Status(ctx, false); err != nil || len(got.LocalOnly) != 0 || len(got.PeerOnly) != 0 ||
		len(got.AppendLocalOnly) != 0 || len(got.AppendPeerOnly) != 0 || len(got.SizeDifferences) != 0 ||
		len(got.Problems) != 1 || got.Problems[0].Kind != kindMissingFile || got.Problems[0].Path != "archive/old.mp3" {
		t.Errorf("peer status: %+v %v", got, err)
	}
	if got, err := l.SyncAppendOnly(ctx, "", true); err != nil || got.WouldCopy != 0 {
		t.Errorf("peer inventory: %+v %v", got, err)
	}
}

func TestRecordAppendOnlyRefusesConflictingPairs(t *testing.T) {
	cases := []struct {
		name, state string
		entries     []RecordEntry
		reason      string
	}{
		{"id recorded for another path", "soundcloud 123 other.mp3\n", []RecordEntry{trackEntry()}, "ID already recorded for another path"},
		{"path recorded with another id", "soundcloud 999 nested/new song.mp3\n", []RecordEntry{trackEntry()}, "path claimed by another ID"},
		{"path recorded with both ids", "soundcloud 123 nested/new song.mp3\nsoundcloud 999 nested/new song.mp3\n", []RecordEntry{trackEntry()}, "path claimed by another ID"},
		{"different case for same id", "soundcloud 123 nested/new song.mp3\nsoundcloud 123 nested/New song.mp3\n", []RecordEntry{trackEntry()}, "conflicting or unresolved paths"},
		{"duplicate id in batch", "", []RecordEntry{trackEntry(), {"archive/second.mp3", fmt.Sprintf("%x", sha256.Sum256([]byte("music"))), "123"}}, "more than one path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := libraryFixture(t)
			putFile(t, cfg.LibrarySync.Root, trackName, "music")
			putFile(t, cfg.LibrarySync.Root, "archive/second.mp3", "music")
			state, archive := recordPaths(cfg)
			if tc.state != "" {
				putFile(t, cfg.Defaults.StateDir, filepath.Base(state), tc.state)
			}
			got := RecordAppendOnly(cfg, "archive", tc.entries)
			for _, r := range got {
				if r.RecordedID != "" || !strings.Contains(r.IDNotRecorded, tc.reason) {
					t.Fatalf("result %+v", got)
				}
			}
			if tc.state != "" && readFile(t, state) != tc.state {
				t.Fatal("state changed")
			}
			assertMissing(t, archive)
		})
	}
}

func TestAppendOnlyIDsRejectsPartialSenderRecord(t *testing.T) {
	for _, kind := range []string{"state", "archive"} {
		t.Run(kind, func(t *testing.T) {
			cfg, _ := libraryFixture(t)
			putFile(t, cfg.LibrarySync.Root, trackName, "music")
			state, archive := recordPaths(cfg)
			putFile(t, cfg.Defaults.StateDir, filepath.Base(state), "soundcloud 123 nested/new song.mp3\n")
			putFile(t, cfg.Defaults.StateDir, filepath.Base(archive), "soundcloud 123\n")
			name := state
			if kind == "archive" {
				name = archive
			}
			putFile(t, cfg.Defaults.StateDir, filepath.Base(name), readFile(t, name)+"soundcloud 4")
			if ids, err := AppendOnlyIDs(cfg, "archive"); err == nil || !strings.Contains(err.Error(), "mid-line") {
				t.Fatalf("ids %+v, error %v", ids, err)
			}
		})
	}
}

func TestAppendSyncProtectsPeerRecordsWhenIDsFail(t *testing.T) {
	for _, broken := range []string{"state", "archive"} {
		t.Run(broken, func(t *testing.T) {
			local, peer := recordPair(t)
			bad, missing := recordPaths(peer)
			if broken == "archive" {
				bad, missing = missing, bad
			}
			const partial = "soundcloud 123 incomplete"
			const existingName = "archive/existing.mp3"
			const missingName = "archive/missing.mp3"
			existing := putFile(t, peer.LibrarySync.Root, existingName, partial)
			target := filepath.Join(peer.LibrarySync.Root, missingName)
			linkFixture(t, existing, bad)
			linkFixture(t, target, missing)
			song := putFile(t, local.LibrarySync.Root, missingName, "music")
			if _, err := AppendOnlyIDs(peer, "archive"); err == nil || !strings.Contains(err.Error(), "mid-line") {
				t.Fatalf("expected a partial peer record, got %v", err)
			}
			l := fixtureLibrary(t, local)
			for _, dry := range []bool{true, false} {
				got, err := l.SyncAppendOnly(context.Background(), "archive", dry)
				if err != nil || len(got.Items) != 0 {
					t.Errorf("dry=%t: copied=%d previewed=%d items=%d err=%v", dry, got.Copied, got.WouldCopy, len(got.Items), err)
				}
				assertMissing(t, filepath.Join(local.LibrarySync.Root, existingName))
				assertMissing(t, target)
				if readFile(t, existing) != partial || readFile(t, song) != "music" {
					t.Fatal("original bytes changed")
				}
				for link, want := range map[string]string{bad: existing, missing: target} {
					if got, err := os.Readlink(link); err != nil || got != want {
						t.Fatalf("record symlink changed: %v", err)
					}
				}
			}
		})
	}
}

func TestAppendSyncStopsBeforeTransferWithoutPeerProtections(t *testing.T) {
	for _, kind := range []string{"unconfigured", "missing config", "symlink loop"} {
		t.Run(kind, func(t *testing.T) {
			local, peer := recordPair(t)
			state, archive := recordPaths(peer)
			switch kind {
			case "unconfigured":
				local.LibrarySync.Peer.UDLConfig = ""
			case "missing config":
				local.LibrarySync.Peer.UDLConfig += ".missing"
			case "symlink loop":
				linkFixture(t, state, state)
			}
			a := putFile(t, local.LibrarySync.Root, "archive/local.mp3", "local")
			b := putFile(t, peer.LibrarySync.Root, "archive/peer.mp3", "peer")
			l := fixtureLibrary(t, local)
			for _, dry := range []bool{true, false} {
				got, err := l.SyncAppendOnly(context.Background(), "", dry)
				if err == nil || len(got.Items) != 0 {
					t.Errorf("dry=%t: copied=%d previewed=%d items=%d err=%v", dry, got.Copied, got.WouldCopy, len(got.Items), err)
				}
				assertMissing(t, filepath.Join(peer.LibrarySync.Root, "archive/local.mp3"))
				assertMissing(t, filepath.Join(local.LibrarySync.Root, "archive/peer.mp3"))
				assertMissing(t, archive)
				if readFile(t, a) != "local" || readFile(t, b) != "peer" {
					t.Fatal("original bytes changed")
				}
			}
		})
	}
}

func TestAppendSyncRejectsOverlappingPeerRecordPaths(t *testing.T) {
	for _, tc := range []struct{ target, song string }{
		{"archive/reserved", "archive/reserved/song.mp3"},
		{"archive/reserved/record", "archive/reserved"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			local, peer := recordPair(t)
			state, archive := recordPaths(peer)
			target := filepath.Join(peer.LibrarySync.Root, tc.target)
			linkFixture(t, target, archive)
			putFile(t, peer.Defaults.StateDir, filepath.Base(state), "soundcloud 7 incomplete")
			putFile(t, local.LibrarySync.Root, tc.song, "music")
			l := fixtureLibrary(t, local)
			for _, dry := range []bool{true, false} {
				got, err := l.SyncAppendOnly(context.Background(), "", dry)
				if err != nil || len(got.Items) != 0 {
					t.Errorf("dry=%t copied=%d items=%d err=%v", dry, got.Copied, len(got.Items), err)
				}
				assertMissing(t, filepath.Join(peer.LibrarySync.Root, "archive/reserved"))
			}
		})
	}
}
