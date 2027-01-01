package librarysync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/config"
)

func canonicalPath(t *testing.T, p string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(resolved)
}

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	return canonicalPath(t, t.TempDir())
}

func baseLocalConfig(t *testing.T) config.Config {
	t.Helper()
	root := canonicalTempDir(t)
	cfg := config.DefaultConfig()
	cfg.Defaults.StateDir = canonicalTempDir(t)
	cfg.LibrarySync = &config.LibrarySyncConfig{Root: root, Peer: config.LibraryPeer{Root: canonicalTempDir(t)}}
	cfg.Sources = []config.Source{{
		ID: "archive", Type: config.SourceTypeSoundCloud, Adapter: config.AdapterSpec{Kind: "scdl"}, URL: "https://soundcloud.com/example/sets/fixture", StateFile: "archive.sync.scdl", TargetDir: filepath.Join(cfg.LibrarySync.Root, "archive"),
		Sync: config.SyncPolicy{AppendOnly: true},
	}}
	return cfg
}

func libraryFixture(t *testing.T) (config.Config, *Library) {
	t.Helper()
	cfg, _ := recordPair(t)
	library, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, library
}

func putFile(t *testing.T, root, name, contents string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return full
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

func assertMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%q should be absent, got %v", path, err)
	}
}

func sumBytes(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func TestPathMapping(t *testing.T) {
	root := t.TempDir()
	music := filepath.Join(root, "music")
	if err := os.Mkdir(music, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(music, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "outside")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(music, filepath.Join(t.TempDir(), "outside-alias")); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ path, want string }{
		{root + "/alias/missing/Café.mp3", "music/missing/Café.mp3"},
		{root, "."},
		{root + "/outside/track.mp3", ""},
		{root + "/music/../track.mp3", ""},
		{root + "-unrelated/track.mp3", ""},
		{"track.mp3", ""},
	} {
		got, err := RelativePath(root, test.path)
		if got != test.want || (err == nil) != (test.want != "") {
			t.Errorf("RelativePath(%q) = %q, %v, want %q", test.path, got, err, test.want)
		}
	}
	if got, err := PeerPath("/srv/music", "live/set's song.mp3"); err != nil || got != "/srv/music/live/set's song.mp3" {
		t.Fatalf("PeerPath = %q, %v", got, err)
	}
	for _, unsafe := range []string{"../track", "/track", "a/../track", "a//track", "a/./track", "a\x00"} {
		if _, err := PeerPath("/srv/music", unsafe); err == nil {
			t.Errorf("accepted %q", unsafe)
		}
	}
}

func TestStatusExplainsOneSidedFilesAndVariants(t *testing.T) {
	cfg, library := libraryFixture(t)
	local, peer := cfg.LibrarySync.Root, cfg.LibrarySync.Peer.Root
	for _, root := range []string{local, peer} {
		putFile(t, root, "deleted-here.mp3", "track")
		putFile(t, root, "equal.mp3", "same")
	}
	if err := os.Remove(filepath.Join(local, "deleted-here.mp3")); err != nil {
		t.Fatal(err)
	}
	putFile(t, local, "local-only.mp3", "track")
	putFile(t, local, "resized.mp3", "old")
	putFile(t, peer, "resized.mp3", "longer")
	putFile(t, local, "mix.sync-conflict-20260101.mp3", "conflict")
	putFile(t, peer, "peer.sync-conflict-20260101.mp3", "conflict")
	putFile(t, local, "Case.mp3", "variant")
	putFile(t, peer, "case.mp3", "variant")
	putFile(t, local, "Café.mp3", "variant")
	putFile(t, peer, "Cafe\u0301.mp3", "variant")
	putFile(t, local, "archive/local.mp3", "archive")
	putFile(t, peer, "archive/peer.mp3", "archive")
	for _, name := range []string{".udl-stage-transfer-X/hidden.mp3", "folder/.udl-meta/x", ".stversions/x", ".stfolder/x",
		".stignore", ".DS_Store", "folder/._track", "x.part", "x.partial", "x.tmp", "x.ytdl"} {
		putFile(t, peer, name, "ignored")
	}
	status, err := library.Status(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !status.Changed() ||
		!reflect.DeepEqual(status.LocalOnly, []string{"local-only.mp3", "mix.sync-conflict-20260101.mp3"}) ||
		!reflect.DeepEqual(status.PeerOnly, []string{"deleted-here.mp3", "peer.sync-conflict-20260101.mp3"}) ||
		len(status.SizeDifferences) != 1 || status.SizeDifferences[0].Path != "resized.mp3" ||
		len(status.LocalConflicts) != 1 || len(status.PeerConflicts) != 1 || len(status.Variants) != 2 ||
		!reflect.DeepEqual(status.AppendLocalOnly, []string{"archive/local.mp3"}) ||
		!reflect.DeepEqual(status.AppendPeerOnly, []string{"archive/peer.mp3"}) {
		t.Fatalf("unexpected status: %+v", status)
	}
	assertMissing(t, filepath.Join(local, "deleted-here.mp3"))
	if got := readFile(t, filepath.Join(peer, "deleted-here.mp3")); got != "track" {
		t.Fatal(got)
	}
}

type recordedFS struct {
	filesystem
	beforeCheck func() error
}

func (f recordedFS) Check(ctx context.Context) error {
	if f.beforeCheck != nil {
		if err := f.beforeCheck(); err != nil {
			return err
		}
	}
	return f.filesystem.Check(ctx)
}

func TestDeleteOrderAndPartialFailure(t *testing.T) {
	cfg, library := libraryFixture(t)
	local, peer := cfg.LibrarySync.Root, cfg.LibrarySync.Peer.Root
	for _, root := range []string{local, peer} {
		for _, name := range []string{"both.mp3", "peer-fails.mp3", "local-fails.mp3"} {
			putFile(t, root, name, "original")
		}
	}
	putFile(t, local, "only-local.mp3", "local")
	putFile(t, peer, "only-peer.mp3", "peer")

	var calls []string
	online := true
	library.peer = recordedFS{filesystem: library.peer, beforeCheck: func() error {
		if !online {
			return errors.New("peer offline")
		}
		return nil
	}}

	ctx := context.Background()
	plan, err := library.PlanDelete(ctx, []string{filepath.Join(local, "both.mp3"), "peer-fails.mp3", "local-fails.mp3", "./only-local.mp3", "only-peer.mp3"})
	if err != nil {
		t.Fatal(err)
	}
	online = false
	if _, err := library.ApplyDelete(ctx, plan); err == nil || len(calls) != 0 {
		t.Fatalf("offline peer allowed deletes: %v, %v", err, calls)
	}
	online = true

	peerCanonical := canonicalPath(t, peer)
	prevHook := quarantineHookBeforeRename
	t.Cleanup(func() { quarantineHookBeforeRename = prevHook })
	quarantineHookBeforeRename = func(root, rel string) {
		side := "local"
		if root == peerCanonical {
			side = "peer"
		}
		calls = append(calls, side+":"+rel)
		if side == "peer" && rel == "peer-fails.mp3" {
			putFile(t, peer, rel, "changed-peer")
		}
		if side == "local" && rel == "local-fails.mp3" {
			putFile(t, local, rel, "changed-local")
		}
	}

	outcomes, err := library.ApplyDelete(ctx, plan)
	if err == nil || len(outcomes) != 5 ||
		outcomes[0].PeerStatus != quarantineStatusQuarantined || outcomes[0].LocalStatus != quarantineStatusQuarantined ||
		outcomes[1].PeerStatus == quarantineStatusQuarantined || outcomes[1].LocalStatus != quarantineStatusKept ||
		outcomes[2].PeerStatus != quarantineStatusQuarantined || outcomes[2].LocalStatus == quarantineStatusQuarantined ||
		outcomes[3].PeerStatus != quarantineStatusAbsent || outcomes[3].LocalStatus != quarantineStatusQuarantined ||
		outcomes[4].PeerStatus != quarantineStatusQuarantined || outcomes[4].LocalStatus != quarantineStatusAbsent {
		t.Fatalf("outcomes = %+v, %v", outcomes, err)
	}
	want := []string{"peer:both.mp3", "local:both.mp3", "peer:peer-fails.mp3", "peer:local-fails.mp3", "local:local-fails.mp3", "local:only-local.mp3", "peer:only-peer.mp3"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
	if got := readFile(t, filepath.Join(local, "peer-fails.mp3")); got != "original" {
		t.Fatal(got)
	}
	if got := readFile(t, filepath.Join(local, "local-fails.mp3")); got != "changed-local" {
		t.Fatal(got)
	}
	if got := readFile(t, filepath.Join(peer, "peer-fails.mp3")); got != "changed-peer" {
		t.Fatal(got)
	}
	if outcomes[0].LocalQuarantine == "" || readFile(t, outcomes[0].LocalQuarantine) != "original" {
		t.Fatalf("local quarantine missing: %+v", outcomes[0])
	}
	if outcomes[0].PeerQuarantine == "" || readFile(t, outcomes[0].PeerQuarantine) != "original" {
		t.Fatalf("peer quarantine missing: %+v", outcomes[0])
	}
}

func TestDeleteRefusesProtectedPathsAndChangedFiles(t *testing.T) {
	cfg, library := libraryFixture(t)
	local, peer := cfg.LibrarySync.Root, cfg.LibrarySync.Peer.Root
	track := putFile(t, local, "safe.mp3", "unchanged")
	putFile(t, peer, "safe.mp3", "peer")
	putFile(t, peer, "folder/nested.mp3", "nested")
	protected := putFile(t, local, "archive/track.mp3", "protected")
	if err := os.Symlink(filepath.Dir(protected), filepath.Join(local, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(track, filepath.Join(peer, "link.mp3")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, name := range []string{".", "archive/track.mp3", "ARCHIVE/track.mp3", "alias/track.mp3", protected,
		".udl-stage-X/track.mp3", ".stversions/track.mp3", "../outside.mp3", "link.mp3", "folder", filepath.Join(t.TempDir(), "outside.mp3")} {
		_, err := library.PlanDelete(ctx, []string{"safe.mp3", name})
		var invalid *InvalidPathError
		if !errors.As(err, &invalid) {
			t.Errorf("%q: expected invalid path, got %v", name, err)
		}
	}
	plan, err := library.PlanDelete(ctx, []string{"safe.mp3"})
	if err != nil {
		t.Fatal(err)
	}
	putFile(t, local, "safe.mp3", "changed after prompt")
	outcomes, err := library.ApplyDelete(ctx, plan)
	if err == nil || outcomes[0].PeerStatus == quarantineStatusQuarantined || outcomes[0].LocalStatus == quarantineStatusQuarantined {
		t.Fatalf("modified file was not preserved: %+v %v", outcomes, err)
	}
}

func TestAppendOnlyTargetUsesDiskSpelling(t *testing.T) {
	cfg, peerCfg := recordPair(t)
	parent := cfg.LibrarySync.Root
	cfg.LibrarySync.Root = filepath.Join(parent, "Music")
	const track = "Archive/Live/track.mp3"
	putFile(t, cfg.LibrarySync.Root, track, "local")
	target := filepath.Join(parent, "music", "archive", "live")
	if _, err := os.Stat(target); errors.Is(err, os.ErrNotExist) {
		t.Skip("fixture filesystem is case-sensitive")
	} else if err != nil {
		t.Fatal(err)
	}
	cfg.Sources[0].TargetDir = target
	peerCfg.Sources[0].TargetDir = filepath.Join(peerCfg.LibrarySync.Root, "Archive", "Live")
	if err := os.MkdirAll(peerCfg.Sources[0].TargetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writePeerConfig(t, cfg.LibrarySync.Peer.UDLConfig, peerCfg)
	library, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	status, err := library.Status(ctx, false)
	if err != nil || !reflect.DeepEqual(status.AppendFolders, []string{"Archive/Live"}) ||
		!reflect.DeepEqual(status.AppendLocalOnly, []string{track}) {
		t.Fatalf("status = %+v, %v", status, err)
	}
	if _, err := library.PlanDelete(ctx, []string{track}); err == nil || !strings.Contains(err.Error(), "protected library path") {
		t.Fatalf("delete plan must protect the append-only track, got %v", err)
	}
}

func TestDeleteRequiresExactLocalSpelling(t *testing.T) {
	for _, peerName := range []string{"music/Song.mp3", "Music/song.mp3"} {
		t.Run(peerName, func(t *testing.T) {
			cfg, library := libraryFixture(t)
			local, peer := cfg.LibrarySync.Root, cfg.LibrarySync.Peer.Root
			original := putFile(t, local, "music/song.mp3", "local")
			if _, err := os.Stat(filepath.Join(local, peerName)); errors.Is(err, os.ErrNotExist) {
				t.Skip("fixture filesystem is case-sensitive")
			} else if err != nil {
				t.Fatal(err)
			}
			peerFile := putFile(t, peer, peerName, "peer")
			ctx := context.Background()
			plan, err := library.PlanDelete(ctx, []string{peerName})
			if err != nil || len(plan) != 1 || plan[0].Local != nil || plan[0].Peer == nil {
				t.Fatalf("plan = %+v, %v", plan, err)
			}
			outcomes, err := library.ApplyDelete(ctx, plan)
			if err != nil || outcomes[0].LocalStatus != quarantineStatusAbsent || outcomes[0].PeerStatus != quarantineStatusQuarantined {
				t.Fatalf("outcomes = %+v, %v", outcomes, err)
			}
			assertMissing(t, peerFile)
			if got := readFile(t, original); got != "local" {
				t.Fatalf("local bytes = %q", got)
			}
		})
	}
}

func TestDeletePreservesReplacementDuringPeerDelete(t *testing.T) {
	cfg, library := libraryFixture(t)
	const name = "song.mp3"
	local := putFile(t, cfg.LibrarySync.Root, name, "original")
	peer := putFile(t, cfg.LibrarySync.Peer.Root, name, "peer")
	replacement := putFile(t, cfg.LibrarySync.Root, "replacement.mp3", "replaced")
	stamp := time.Unix(1_700_000_000, 0)
	for _, path := range []string{local, replacement} {
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	peerCanonical := canonicalPath(t, cfg.LibrarySync.Peer.Root)
	prevHook := quarantineHookBeforeRename
	t.Cleanup(func() { quarantineHookBeforeRename = prevHook })
	quarantineHookBeforeRename = func(root, rel string) {
		if root == peerCanonical && rel == name {
			if err := os.Rename(replacement, local); err != nil {
				t.Errorf("replace local file: %v", err)
			}
		}
	}
	ctx := context.Background()
	plan, err := library.PlanDelete(ctx, []string{name})
	if err != nil {
		t.Fatal(err)
	}
	outcomes, err := library.ApplyDelete(ctx, plan)
	if err == nil || outcomes[0].LocalStatus == quarantineStatusQuarantined || outcomes[0].PeerStatus != quarantineStatusQuarantined || outcomes[0].LocalQuarantine == "" {
		t.Fatalf("outcomes = %+v, %v", outcomes, err)
	}
	assertMissing(t, peer)
	if got := readFile(t, local); got != "replaced" {
		t.Fatalf("replacement bytes = %q", got)
	}
	if got := readFile(t, outcomes[0].LocalQuarantine); got != "replaced" {
		t.Fatalf("quarantine copy bytes = %q", got)
	}
}

func TestDeleteProtectsSyncthingMetadata(t *testing.T) {
	_, library := libraryFixture(t)
	for _, name := range []string{".stignore", ".stignore/file", ".stfolder", ".stfolder/file",
		".stversions", ".stversions/file", "nested/.STFOLDER/file", "nested/.stversions/file"} {
		t.Run(name, func(t *testing.T) {
			_, err := library.PlanDelete(context.Background(), []string{name})
			var invalid *InvalidPathError
			if !errors.As(err, &invalid) || !strings.Contains(err.Error(), "protected library path") {
				t.Fatalf("expected protected path error, got %v", err)
			}
		})
	}
}

func TestAppendOnlyProviderIDsUseRecordedPaths(t *testing.T) {
	cfg, _ := libraryFixture(t)
	absolute := filepath.Join(cfg.LibrarySync.Root, "archive", "absolute.mp3")
	putFile(t, cfg.Defaults.StateDir, "archive.sync.scdl", fmt.Sprintf("soundcloud 101 %s\nsoundcloud 102 relative.mp3\n", absolute))
	got, err := AppendOnlyIDs(cfg, "archive")
	want := map[string]ProviderMapping{"archive/absolute.mp3": {ProviderID: "101"}, "archive/relative.mp3": {ProviderID: "102"}}
	if err != nil || got.Version != PolicyVersion || !reflect.DeepEqual(got.Paths, want) {
		t.Fatalf("provider IDs = %+v, %v", got, err)
	}
}

func TestAppendSyncPreservesExistingFiles(t *testing.T) {
	cfg, _ := recordPair(t)
	library := fixtureLibrary(t, cfg)
	local, peer := cfg.LibrarySync.Root, cfg.LibrarySync.Peer.Root
	originals := map[string]string{
		putFile(t, local, "archive/from-local.mp3", "local song"):               "local song",
		putFile(t, peer, "archive/nested/from-peer.mp3", "peer song"):           "peer song",
		putFile(t, local, "archive/original name.mp3", "rename song"):           "rename song",
		putFile(t, peer, "archive/nested/other name.mp3", "rename song"):        "rename song",
		putFile(t, local, "archive/collision.mp3", "local collision"):           "local collision",
		putFile(t, peer, "archive/collision.mp3", "peer collision"):             "peer collision",
		putFile(t, local, "archive/same.mp3", "same"):                           "same",
		putFile(t, peer, "archive/same.mp3", "same"):                            "same",
		putFile(t, local, "archive/.udl-stage-write/incomplete.mp3", "staging"): "staging",
	}
	state := fmt.Sprintf("soundcloud 123 %s\n", filepath.Join(local, "archive/from-local.mp3"))
	originals[putFile(t, cfg.Defaults.StateDir, "archive.sync.scdl", state)] = state
	before := make(map[string]os.FileInfo)
	for path := range originals {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		before[path] = info
	}

	ctx := context.Background()
	dryRun, err := library.SyncAppendOnly(ctx, "archive", true)
	if err != nil || dryRun.WouldCopy != 2 || dryRun.Copied != 0 || dryRun.Renamed != 1 || dryRun.Collisions != 1 || dryRun.Unmapped != 1 || dryRun.AlreadyPresent != 0 {
		t.Fatalf("dry run = %+v, %v", dryRun, err)
	}
	assertMissing(t, filepath.Join(peer, "archive/from-local.mp3"))
	assertMissing(t, filepath.Join(local, "archive/nested/from-peer.mp3"))
	report, err := library.SyncAppendOnly(ctx, "archive", false)
	if err != nil || report.Copied != 2 || report.Renamed != 1 || report.Collisions != 1 || report.Unmapped != 1 || report.AlreadyPresent != 0 || report.Unrecorded != 1 {
		t.Fatalf("sync = %+v, %v", report, err)
	}
	for _, item := range report.Items {
		if item.Path == "archive/from-local.mp3" && item.ProviderID != "123" {
			t.Errorf("missing state provider ID: %+v", item)
		}
	}
	if got := readFile(t, filepath.Join(peer, "archive/from-local.mp3")); got != "local song" {
		t.Fatal(got)
	}
	if got := readFile(t, filepath.Join(local, "archive/nested/from-peer.mp3")); got != "peer song" {
		t.Fatal(got)
	}
	for _, unwanted := range []string{filepath.Join(peer, "archive/original name.mp3"), filepath.Join(local, "archive/nested/other name.mp3"),
		filepath.Join(peer, "archive/.udl-stage-write/incomplete.mp3")} {
		assertMissing(t, unwanted)
	}
	for _, root := range []string{local, peer} {
		stages, err := filepath.Glob(filepath.Join(root, "archive/.udl-stage-transfer-*"))
		if err != nil || len(stages) > 0 {
			t.Fatalf("left staging behind: %v, %v", stages, err)
		}
	}
	for path, contents := range originals {
		after, err := os.Stat(path)
		if err != nil || !os.SameFile(before[path], after) || !after.ModTime().Equal(before[path].ModTime()) || readFile(t, path) != contents {
			t.Fatalf("existing file changed: %q, %v", path, err)
		}
	}
}

func TestAppendOnlyFailedVerificationCleansStaging(t *testing.T) {
	_, peerCfg := recordPair(t)
	req := ReceiveRequest{
		RelativePath: "archive/new.mp3",
		SHA256:       strings.Repeat("0", 64),
		Size:         5,
		ProviderID:   "123",
	}
	if _, err := ReceiveAppendOnly(context.Background(), peerCfg, "archive", req, strings.NewReader("track")); err == nil || !strings.Contains(err.Error(), "SHA-256 verification") {
		t.Fatalf("expected verification failure, got %v", err)
	}
	assertMissing(t, filepath.Join(peerCfg.LibrarySync.Root, "archive/new.mp3"))
	files, err := os.ReadDir(filepath.Join(peerCfg.LibrarySync.Root, "archive"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("stage was not removed: %v", files)
	}
}

func TestAppendPublishingNeverClobbersConcurrentFile(t *testing.T) {
	_, peerCfg := recordPair(t)
	target := putFile(t, peerCfg.LibrarySync.Root, "archive/new.mp3", "concurrent")
	original, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	req := ReceiveRequest{
		RelativePath: "archive/new.mp3",
		SHA256:       sumBytes([]byte("incoming")),
		Size:         int64(len("incoming")),
		ProviderID:   "123",
	}
	_, err = ReceiveAppendOnly(context.Background(), peerCfg, "archive", req, strings.NewReader("incoming"))
	if !errors.Is(err, errCollision) {
		t.Fatalf("expected collision error, got %v", err)
	}
	current, err := os.Stat(target)
	if err != nil || !os.SameFile(original, current) || !current.ModTime().Equal(original.ModTime()) || readFile(t, target) != "concurrent" {
		t.Fatalf("concurrent file was changed: %v", err)
	}
	files, err := os.ReadDir(filepath.Dir(target))
	if err != nil || len(files) != 1 {
		t.Fatalf("stage was not removed: %v, %v", files, err)
	}
}

func TestShellQuoteRoundTrip(t *testing.T) {
	for _, path := range []string{"", "literal spaces", "it's quoted", "$(exit 7)", "\"; exit 7; #", "unicode é\n\n"} {
		got, err := exec.Command("sh", "-c", "printf '%s' "+shellQuote(path)).Output()
		if err != nil || string(got) != path {
			t.Errorf("quoted %q produced %q, %v", path, got, err)
		}
	}
}

func TestSSHUsesOneQuotedCommandAndNULTuples(t *testing.T) {
	root := "/srv/music user/' root"
	path := "nested/quote' \n space.mp3"
	wantBase := sshBaseArgs("server")
	s := sshFS{host: "server", root: root, run: func(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("SSH call missing deadline")
		}
		if len(args) != len(wantBase)+1 || !reflect.DeepEqual(args[:len(wantBase)], wantBase) || in != nil {
			t.Fatalf("SSH invocation: %q, stdin = %v", args, in)
		}
		if !strings.HasSuffix(args[len(wantBase)], " sh "+shellQuote(root)+" "+shellQuote(path)) {
			t.Fatalf("unquoted SSH command: %s", args[len(wantBase)])
		}
		_, err := io.WriteString(out, "\x0042\x00123.1234567890\x00")
		return err
	}}
	file, err := s.Stat(context.Background(), path)
	if err != nil || file.Path != path || file.Size != 42 || !file.ModTime.Equal(time.Unix(123, 123456789)) {
		t.Fatalf("SSH stat = %+v, %v", file, err)
	}
	s.host = "-oProxyCommand=malicious"
	if err := s.Check(context.Background()); err == nil {
		t.Fatal("SSH accepted an option as a host")
	}
}

func TestSSHResolvesNewlineTerminatedPaths(t *testing.T) {
	bin := t.TempDir()
	shim := putFile(t, bin, "realpath", "#!/bin/sh\nprintf '%s\\n' \"$3\"\n")
	if err := os.Chmod(shim, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "root' name\n")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	s := sshFS{"server", root, func(ctx context.Context, args []string, _ io.Reader, out io.Writer) error {
		cmd := exec.CommandContext(ctx, "sh", "-c", args[len(args)-1])
		cmd.Stdin, cmd.Stdout = nil, out
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		return cmd.Run()
	}}
	rel := "nested/track' name\n\n"
	err := s.command(context.Background(), sshSmallTimeout, `resolve "$1" && printf '%s' "$resolved"`, nil, &output, rel)
	if err != nil || output.String() != root+"/"+rel {
		t.Fatalf("remote path = %q, %v", output.String(), err)
	}
}

func TestSSHFileOperationsWithGNUCoreutils(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires GNU find and coreutils")
	}
	root := filepath.Join(t.TempDir(), "root' name\n")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	s := sshFS{"server", root, func(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
		cmd := exec.CommandContext(ctx, "sh", "-c", args[len(args)-1])
		cmd.Stdin, cmd.Stdout = in, out
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%w: %s", err, stderr.String())
		}
		return nil
	}}
	ctx := context.Background()
	final := "folder/new' music\n"
	second := "folder/second song.mp3"
	putFile(t, root, final, "music")
	putFile(t, root, second, "second")
	if err := s.Check(ctx); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := s.Read(ctx, final, &out); err != nil || out.String() != "music" {
		t.Fatalf("%q, %v", out.String(), err)
	}
	sum, err := s.Hash(ctx, final)
	if err != nil || sum != sumBytes([]byte("music")) {
		t.Fatalf("%s, %v", sum, err)
	}
	hashes, errs, err := s.HashMany(ctx, []string{final, second})
	if err != nil || len(errs) != 0 || hashes[final] != sumBytes([]byte("music")) || hashes[second] != sumBytes([]byte("second")) {
		t.Fatalf("HashMany = %v, %v, %v", hashes, errs, err)
	}
	files, err := s.List(ctx, ".")
	if err != nil || len(files) != 2 {
		t.Fatalf("%+v, %v", files, err)
	}
	if _, err := s.DeleteStat(ctx, "folder"); !errors.Is(err, errNotRegular) {
		t.Fatalf("expected errNotRegular for directory, got %v", err)
	}
	if st, err := s.DeleteStat(ctx, final); err != nil || st == nil || st.Size != 5 {
		t.Fatalf("DeleteStat = %+v, %v", st, err)
	}
}
