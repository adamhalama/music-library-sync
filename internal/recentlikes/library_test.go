package recentlikes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
	"golang.org/x/text/unicode/norm"
)

const testBatchRevision = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type batchTestEnv struct {
	t           *testing.T
	root        string
	cfg         settings
	libRoot     string
	stateFile   string
	archiveFile string
	holdingDir  string
	priorDir    string
}

func newBatchTestEnv(t *testing.T) *batchTestEnv {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	holding := filepath.Join(root, "holding")
	prior := filepath.Join(root, "prior")
	stateDir := filepath.Join(root, "state")
	lib := filepath.Join(root, "library")
	for _, dir := range []string{holding, prior, stateDir, lib} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	stateFile := filepath.Join(stateDir, "likes.scdl")
	archiveFile := filepath.Join(stateDir, "likes.archive")
	writeFileMode(t, stateFile, "# existing header\n\nsoundcloud 908 Known.mp3\nsoundcloud 700\n", 0o644)
	writeFileMode(t, archiveFile, "soundcloud 908\n", 0o640)
	writeFileMode(t, filepath.Join(lib, "Known.mp3"), "existing-media", 0o644)

	no := false
	env := &batchTestEnv{
		t:           t,
		root:        root,
		libRoot:     lib,
		stateFile:   stateFile,
		archiveFile: archiveFile,
		holdingDir:  holding,
		priorDir:    prior,
		cfg: settings{
			Version:       configVersion,
			ProfileURL:    profile,
			UserID:        "4242",
			CutoffTrackID: "905",
			HoldingDir:    holding,
			TransferMode:  transferSCDL,
			Batch:         true,
			History: historySettings{
				StateFile:      stateFile,
				ArchiveFile:    archiveFile,
				VerifiedRecord: &no,
				ApprovalFiles:  []string{},
				LibraryRoots:   []string{lib},
			},
		},
	}
	return env
}

func writeFileMode(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
}

func makeTrack(id uint64, title string, durationMS int64) track {
	t := track{
		Kind:         "track",
		ID:           id,
		Title:        title,
		Permalink:    fmt.Sprintf("https://soundcloud.com/example-artist/track-%d", id),
		Duration:     durationMS,
		FullDuration: json.Number(fmt.Sprint(durationMS)),
		Streamable:   true,
		Policy:       "ALLOW",
		Sharing:      "public",
		State:        "finished",
	}
	t.User.ID = 77
	t.User.Username = "Example Artist"
	return t
}

func generateTestAudio(t *testing.T, ext, seconds string, extraArgs ...string) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sample"+ext)
	args := []string{"-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=" + seconds}
	args = append(args, extraArgs...)
	args = append(args, path)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot generate %s fixture: %v %s", ext, err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func seedCompletedHolding(t *testing.T, dir string, tr track, rev, mode, ext string, audio []byte) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sumBytes := sha256.Sum256(audio)
	sum := hex.EncodeToString(sumBytes[:])

	claim := claimRecord{
		Version:      1,
		SourceID:     engine.LikesSourceID,
		SoundCloudID: tr.id(),
		Revision:     rev,
		ClaimedAt:    time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC),
		TransferMode: mode,
	}
	claimBytes, err := json.Marshal(claim)
	if err != nil {
		t.Fatal(err)
	}
	writeFileMode(t, filepath.Join(dir, claimName), string(claimBytes), 0o600)

	rec := result{
		Source: engine.LikesSourceID,
		Tracks: []saved{{
			ID:          tr.id(),
			Position:    1,
			Title:       tr.Title,
			Artist:      tr.User.Username,
			Outcome:     "new",
			Publication: "published",
			Playback:    "unavailable",
			SHA256:      sum,
		}},
	}
	recBytes, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	writeFileMode(t, filepath.Join(dir, receiptName), string(recBytes), 0o600)
	if err := os.WriteFile(filepath.Join(dir, "soundcloud-"+tr.id()+ext), audio, 0o600); err != nil {
		t.Fatal(err)
	}
	return sum
}

func (e *batchTestEnv) transferDir(id string) string {
	return filepath.Join(e.holdingDir, transfersDirName, id)
}

func (e *batchTestEnv) liveSnapshot() string {
	e.t.Helper()
	var b strings.Builder
	for _, dir := range []string{filepath.Dir(e.stateFile), e.libRoot} {
		err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			info, err := os.Lstat(path)
			if err != nil {
				return err
			}
			var data []byte
			if info.Mode().IsRegular() {
				data, err = os.ReadFile(path)
				if err != nil {
					return err
				}
			}
			fmt.Fprintf(&b, "%s %o %x\n", path, info.Mode().Perm(), data)
			return nil
		})
		if err != nil {
			e.t.Fatal(err)
		}
	}
	return b.String()
}

func prepareBatchForTracks(t *testing.T, cfg settings, rev string, tracks ...track) frozenBatchRef {
	t.Helper()
	rows := make([]row, 0, len(tracks))
	for i, tr := range tracks {
		rows = append(rows, row{
			Type:     "row",
			Source:   engine.LikesSourceID,
			ID:       tr.id(),
			Position: i + 1,
			Title:    tr.Title,
			Artist:   tr.User.Username,
			Duration: tr.Duration,
			Status:   "new",
		})
	}
	ref, err := batchPrepare(cfg, rev, rows)
	if err != nil {
		t.Fatalf("batchPrepare: %v", err)
	}
	return ref
}

func TestBatchConfigValidation(t *testing.T) {
	ctx := context.Background()
	yes := true
	cases := map[string]func(*batchTestEnv){
		"batch disabled":       func(e *batchTestEnv) { e.cfg.Batch = false },
		"wrong transferMode":   func(e *batchTestEnv) { e.cfg.TransferMode = "" },
		"two library roots":    func(e *batchTestEnv) { e.cfg.History.LibraryRoots = append(e.cfg.History.LibraryRoots, e.root) },
		"missing archive":      func(e *batchTestEnv) { e.cfg.History.ArchiveFile = "" },
		"same state archive":   func(e *batchTestEnv) { e.cfg.History.ArchiveFile = e.cfg.History.StateFile },
		"verifiedRecord true":  func(e *batchTestEnv) { e.cfg.History.VerifiedRecord = &yes },
		"paired verified file": func(e *batchTestEnv) { writeFileMode(t, e.stateFile+".verified.json", "{}", 0o600) },
		"paired verified link": func(e *batchTestEnv) {
			_ = os.Symlink(filepath.Join(e.root, "missing.json"), e.stateFile+".verified.json")
		},
		"world holding":        func(e *batchTestEnv) { _ = os.Chmod(e.holdingDir, 0o755) },
		"world prior":          func(e *batchTestEnv) { e.cfg.PriorHoldingDir = e.priorDir; _ = os.Chmod(e.priorDir, 0o755) },
		"overlapping prior":    func(e *batchTestEnv) { e.cfg.PriorHoldingDir = e.holdingDir },
		"state inside library": func(e *batchTestEnv) { e.cfg.History.StateFile = filepath.Join(e.libRoot, "likes.scdl") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			env := newBatchTestEnv(t)
			mutate(env)
			if _, err := batchInspectPending(ctx, env.cfg); err == nil {
				t.Fatalf("batchInspectPending accepted invalid config %q", name)
			}
			if _, err := batchPrepare(env.cfg, testBatchRevision, []row{{ID: "907", Position: 1, Status: "new"}}); err == nil {
				t.Fatalf("batchPrepare accepted invalid config %q", name)
			}
			if _, err := batchPrior(ctx, env.cfg, makeTrack(907, "Tone", 3000)); err == nil {
				t.Fatalf("batchPrior accepted invalid config %q", name)
			}
		})
	}
}

func TestBatchPrepareFreezesSelectionAndFailedSlots(t *testing.T) {
	env := newBatchTestEnv(t)
	beforeLive := env.liveSnapshot()

	selected := []row{
		{Type: "row", Source: engine.LikesSourceID, ID: "909", Position: 1, Title: "First", Artist: "A", Duration: 3000, Status: "new"},
		{Type: "row", Source: engine.LikesSourceID, ID: "907", Position: 3, Title: "Failed Slot", Artist: "B", Duration: 3000, Status: "new"},
		{Type: "row", Source: engine.LikesSourceID, ID: "906", Position: 5, Title: "Third", Artist: "C", Duration: 3000, Status: "new"},
	}
	ref1, err := batchPrepare(env.cfg, testBatchRevision, selected)
	if err != nil {
		t.Fatalf("batchPrepare: %v", err)
	}
	// Repeating the identical selection is idempotent.
	ref2, err := batchPrepare(env.cfg, testBatchRevision, selected)
	if err != nil {
		t.Fatalf("idempotent batchPrepare: %v", err)
	}
	if ref1.fileName != ref2.fileName || ref1.sha256 != ref2.sha256 {
		t.Fatalf("idempotent refs differ: %+v vs %+v", ref1, ref2)
	}

	// Verify frozen selection exists privately under holdingDir with all slots.
	selDir := filepath.Join(env.holdingDir, batchDirName, selectionsDirName)
	entries, err := os.ReadDir(selDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("selections dir = %v, err = %v", entries, err)
	}
	frozen, err := readFrozenBatch(filepath.Join(selDir, entries[0].Name()))
	if err != nil {
		t.Fatalf("readFrozenBatch: %v", err)
	}
	if frozen.Revision != testBatchRevision || len(frozen.Selected) != 3 {
		t.Fatalf("frozen = %+v", frozen)
	}
	if frozen.Selected[0].Position != 1 || frozen.Selected[0].ID != "909" ||
		frozen.Selected[1].Position != 3 || frozen.Selected[1].ID != "907" ||
		frozen.Selected[2].Position != 5 || frozen.Selected[2].ID != "906" {
		t.Fatalf("frozen positions/IDs = %+v", frozen.Selected)
	}

	// Must never touch live library/history or create verified/order files.
	if env.liveSnapshot() != beforeLive {
		t.Fatal("batchPrepare modified live files")
	}
	if _, err := os.Lstat(env.stateFile + ".verified.json"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("batchPrepare created a verified record")
	}

	// Reject malformed selections.
	badCases := map[string]struct {
		rev  string
		rows []row
	}{
		"empty":      {testBatchRevision, nil},
		"bad rev":    {"not-hex", selected[:1]},
		"out order":  {testBatchRevision, []row{{ID: "907", Position: 3, Status: "new"}, {ID: "909", Position: 1, Status: "new"}}},
		"same pos":   {testBatchRevision, []row{{ID: "909", Position: 2, Status: "new"}, {ID: "907", Position: 2, Status: "new"}}},
		"dup id":     {testBatchRevision, []row{{ID: "909", Position: 1, Status: "new"}, {ID: "909", Position: 2, Status: "new"}}},
		"not new":    {testBatchRevision, []row{{ID: "909", Position: 1, Status: "unknown"}}},
		"bad source": {testBatchRevision, []row{{Source: "other", ID: "909", Position: 1, Status: "new"}}},
	}
	for name, tc := range badCases {
		if _, err := batchPrepare(env.cfg, tc.rev, tc.rows); err == nil {
			t.Errorf("batchPrepare accepted invalid case %q", name)
		}
	}
}

func TestBatchPriorValidationAndReuse(t *testing.T) {
	ctx := context.Background()
	wav3s := generateTestAudio(t, ".wav", "3")
	wav8s := generateTestAudio(t, ".wav", "8")
	tr909 := makeTrack(909, "Prior Track", 3000)
	tr907 := makeTrack(907, "Other Track", 3000)

	// Unconfigured priorHoldingDir returns empty string with no error.
	env := newBatchTestEnv(t)
	if dir, err := batchPrior(ctx, env.cfg, tr909); err != nil || dir != "" {
		t.Fatalf("unconfigured batchPrior = (%q, %v)", dir, err)
	}

	// Valid priorHoldingDir matches ID (both default and scdl claim modes) and
	// returns empty string for other track IDs.
	for _, mode := range []string{"", transferSCDL} {
		t.Run("valid_mode_"+mode, func(t *testing.T) {
			env := newBatchTestEnv(t)
			env.cfg.PriorHoldingDir = env.priorDir
			seedCompletedHolding(t, env.priorDir, tr909, testBatchRevision, mode, ".wav", wav3s)

			got, err := batchPrior(ctx, env.cfg, tr909)
			if err != nil || got != env.priorDir {
				t.Fatalf("matching batchPrior = (%q, %v), want %q", got, err, env.priorDir)
			}
			got, err = batchPrior(ctx, env.cfg, tr907)
			if err != nil || got != "" {
				t.Fatalf("other-ID batchPrior = (%q, %v), want empty", got, err)
			}
		})
	}

	// Corrupt/inconsistent priorHoldingDir MUST fail closed for BOTH matching
	// and non-matching track IDs so a previous success is never re-downloaded.
	corruptCases := map[string]func(*batchTestEnv){
		"empty dir": func(e *batchTestEnv) {},
		"missing receipt": func(e *batchTestEnv) {
			seedCompletedHolding(t, e.priorDir, tr909, testBatchRevision, transferSCDL, ".wav", wav3s)
			_ = os.Remove(filepath.Join(e.priorDir, receiptName))
		},
		"missing claim": func(e *batchTestEnv) {
			seedCompletedHolding(t, e.priorDir, tr909, testBatchRevision, transferSCDL, ".wav", wav3s)
			_ = os.Remove(filepath.Join(e.priorDir, claimName))
		},
		"claim receipt id mismatch": func(e *batchTestEnv) {
			seedCompletedHolding(t, e.priorDir, tr909, testBatchRevision, transferSCDL, ".wav", wav3s)
			data, _ := os.ReadFile(filepath.Join(e.priorDir, receiptName))
			writeFileMode(t, filepath.Join(e.priorDir, receiptName), strings.ReplaceAll(string(data), "909", "908"), 0o600)
		},
		"altered audio bytes": func(e *batchTestEnv) {
			seedCompletedHolding(t, e.priorDir, tr909, testBatchRevision, transferSCDL, ".wav", wav3s)
			tampered := append([]byte(nil), wav3s...)
			tampered[len(tampered)-1] ^= 0xff
			_ = os.WriteFile(filepath.Join(e.priorDir, "soundcloud-909.wav"), tampered, 0o600)
		},
		"wrong extension for format": func(e *batchTestEnv) {
			// WAV bytes stored with .mp3 extension and a matching receipt digest.
			seedCompletedHolding(t, e.priorDir, tr909, testBatchRevision, transferSCDL, ".mp3", wav3s)
		},
		"truncated audio with matching receipt": func(e *batchTestEnv) {
			seedCompletedHolding(t, e.priorDir, tr909, testBatchRevision, transferSCDL, ".wav", wav3s[:256])
		},
		"extra leftover file": func(e *batchTestEnv) {
			seedCompletedHolding(t, e.priorDir, tr909, testBatchRevision, transferSCDL, ".wav", wav3s)
			writeFileMode(t, filepath.Join(e.priorDir, partName), "partial", 0o600)
		},
		"world readable audio": func(e *batchTestEnv) {
			seedCompletedHolding(t, e.priorDir, tr909, testBatchRevision, transferSCDL, ".wav", wav3s)
			_ = os.Chmod(filepath.Join(e.priorDir, "soundcloud-909.wav"), 0o644)
		},
		"symlinked audio": func(e *batchTestEnv) {
			seedCompletedHolding(t, e.priorDir, tr909, testBatchRevision, transferSCDL, ".wav", wav3s)
			realFile := filepath.Join(e.root, "outside.wav")
			_ = os.WriteFile(realFile, wav3s, 0o600)
			_ = os.Remove(filepath.Join(e.priorDir, "soundcloud-909.wav"))
			_ = os.Symlink(realFile, filepath.Join(e.priorDir, "soundcloud-909.wav"))
		},
	}
	for name, setup := range corruptCases {
		t.Run("fail_closed_"+name, func(t *testing.T) {
			env := newBatchTestEnv(t)
			env.cfg.PriorHoldingDir = env.priorDir
			setup(env)
			if _, err := batchPrior(ctx, env.cfg, tr909); err == nil {
				t.Fatalf("batchPrior(matching) succeeded for corrupt case %q", name)
			}
			if _, err := batchPrior(ctx, env.cfg, tr907); err == nil {
				t.Fatalf("batchPrior(other) succeeded for corrupt case %q", name)
			}
		})
	}

	// Wrong duration for matching track ID must fail closed even if receipt matches bytes.
	t.Run("fail_closed_wrong_duration_matching_id", func(t *testing.T) {
		env := newBatchTestEnv(t)
		env.cfg.PriorHoldingDir = env.priorDir
		seedCompletedHolding(t, env.priorDir, tr909, testBatchRevision, transferSCDL, ".wav", wav8s)
		if _, err := batchPrior(ctx, env.cfg, tr909); err == nil {
			t.Fatal("batchPrior accepted wrong duration for matching track")
		}
	})
}

func TestBatchCommitPublishesIndependentCopyAndAppends(t *testing.T) {
	ctx := context.Background()
	cover := []string{"-f", "lavfi", "-i", "color=red:s=16x16", "-map", "0", "-map", "1", "-frames:v", "1", "-c:v", "mjpeg", "-disposition:v", "attached_pic"}
	formats := []struct {
		ext  string
		args []string
	}{
		{".m4a", append(cover, "-c:a", "aac")},
		{".mp3", cover},
		{".wav", nil},
	}

	for _, fm := range formats {
		t.Run(fm.ext, func(t *testing.T) {
			env := newBatchTestEnv(t)
			audio := generateTestAudio(t, fm.ext, "3", fm.args...)

			// Track 909 published from priorHoldingDir; track 907 with tricky title
			// published from holdingDir/transfers/907.
			env.cfg.PriorHoldingDir = env.priorDir
			trPrior := makeTrack(909, "Café: Live / Set?", 3000)
			trFresh := makeTrack(907, "../../etc/passwd\tMix", 3000)

			wantPriorSum := seedCompletedHolding(t, env.priorDir, trPrior, testBatchRevision, "", fm.ext, audio)
			wantFreshSum := seedCompletedHolding(t, env.transferDir(trFresh.id()), trFresh, testBatchRevision, transferSCDL, fm.ext, audio)
			selRef := prepareBatchForTracks(t, env.cfg, testBatchRevision, trPrior, trFresh)

			origState, _ := os.ReadFile(env.stateFile)
			origArchive, _ := os.ReadFile(env.archiveFile)

			// Commit track from priorHoldingDir.
			priorDir, err := batchPrior(ctx, env.cfg, trPrior)
			if err != nil || priorDir != env.priorDir {
				t.Fatalf("batchPrior = (%q, %v)", priorDir, err)
			}
			gotSum, err := batchCommit(ctx, env.cfg, selRef, trPrior, priorDir, wantPriorSum)
			if err != nil || gotSum != wantPriorSum {
				t.Fatalf("batchCommit(prior) = (%q, %v), want %q", gotSum, err, wantPriorSum)
			}

			// Commit track from transfers/<id>.
			gotSum2, err := batchCommit(ctx, env.cfg, selRef, trFresh, env.transferDir(trFresh.id()), wantFreshSum)
			if err != nil || gotSum2 != wantFreshSum {
				t.Fatalf("batchCommit(fresh) = (%q, %v), want %q", gotSum2, err, wantFreshSum)
			}

			wantPriorRel := "Café Live Set [909]" + fm.ext
			wantFreshRel := "etc passwd Mix [907]" + fm.ext

			for _, tc := range []struct {
				srcPath string
				rel     string
			}{
				{filepath.Join(env.priorDir, "soundcloud-909"+fm.ext), wantPriorRel},
				{filepath.Join(env.transferDir("907"), "soundcloud-907"+fm.ext), wantFreshRel},
			} {
				destPath := filepath.Join(env.libRoot, tc.rel)
				srcInfo, err := os.Lstat(tc.srcPath)
				if err != nil {
					t.Fatal(err)
				}
				destInfo, err := os.Lstat(destPath)
				if err != nil {
					t.Fatalf("published file missing: %v", err)
				}
				if !destInfo.Mode().IsRegular() {
					t.Fatalf("published file %q is not regular", tc.rel)
				}
				if os.SameFile(srcInfo, destInfo) {
					t.Fatalf("published file %q is hard-linked to holding source", tc.rel)
				}
				if n, ok := fileLinkCount(destInfo); ok && n != 1 {
					t.Fatalf("published file %q has link count %d, want 1", tc.rel, n)
				}
				gotBytes, err := os.ReadFile(destPath)
				if err != nil || !bytes.Equal(gotBytes, audio) {
					t.Fatalf("published bytes mismatch for %q", tc.rel)
				}
			}

			// Verify exact prior bytes + appended lines + preserved permissions.
			gotState, _ := os.ReadFile(env.stateFile)
			wantState := string(origState) +
				"soundcloud 909 " + filepath.Join(env.libRoot, wantPriorRel) + "\n" +
				"soundcloud 907 " + filepath.Join(env.libRoot, wantFreshRel) + "\n"
			if string(gotState) != wantState {
				t.Fatalf("state =\n%q\nwant\n%q", string(gotState), wantState)
			}
			stateInfo, _ := os.Lstat(env.stateFile)
			if stateInfo.Mode().Perm() != 0o644 {
				t.Fatalf("state perm = %o, want 0644", stateInfo.Mode().Perm())
			}

			gotArchive, _ := os.ReadFile(env.archiveFile)
			wantArchive := string(origArchive) + "soundcloud 909\nsoundcloud 907\n"
			if string(gotArchive) != wantArchive {
				t.Fatalf("archive =\n%q\nwant\n%q", string(gotArchive), wantArchive)
			}
			archiveInfo, _ := os.Lstat(env.archiveFile)
			if archiveInfo.Mode().Perm() != 0o640 {
				t.Fatalf("archive perm = %o, want 0640", archiveInfo.Mode().Perm())
			}

			// Pre-existing media and verified record absence must remain intact.
			if known, err := os.ReadFile(filepath.Join(env.libRoot, "Known.mp3")); err != nil || string(known) != "existing-media" {
				t.Fatalf("existing library file changed: %v %q", err, known)
			}
			if _, err := os.Lstat(env.stateFile + ".verified.json"); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("batchCommit created a global verified file")
			}

			// Idempotent repeat of batchCommit produces same SHA256 and zero duplicate lines.
			againSum, err := batchCommit(ctx, env.cfg, selRef, trFresh, env.transferDir(trFresh.id()), wantFreshSum)
			if err != nil || againSum != wantFreshSum {
				t.Fatalf("idempotent batchCommit = (%q, %v)", againSum, err)
			}
			if gotAfter, _ := os.ReadFile(env.stateFile); string(gotAfter) != wantState {
				t.Fatal("idempotent batchCommit duplicated .scdl row")
			}
			if gotAfter, _ := os.ReadFile(env.archiveFile); string(gotAfter) != wantArchive {
				t.Fatal("idempotent batchCommit duplicated archive row")
			}
		})
	}
}

func TestBatchLongTitleTruncationIsSafe(t *testing.T) {
	tr := makeTrack(1234567890, strings.Repeat("é", 180), 3000)
	rel, err := publishedFilename(tr, ".m4a")
	if err != nil {
		t.Fatalf("publishedFilename: %v", err)
	}
	if len(rel) > 255 || len(norm.NFD.String(rel)) > 255 {
		t.Fatalf("filename too long: utf8=%d nfd=%d", len(rel), len(norm.NFD.String(rel)))
	}
	if !strings.HasSuffix(rel, " [1234567890].m4a") {
		t.Fatalf("unexpected filename %q", rel)
	}
}

func TestBatchCrashRecoveryAtEveryStep(t *testing.T) {
	ctx := context.Background()
	audio := generateTestAudio(t, ".wav", "3")
	tr := makeTrack(907, "Crash Test Track", 3000)
	wantRel := "Crash Test Track [907].wav"

	steps := []string{
		"after_intent_link",
		"after_intent",
		"after_tmp_write",
		"after_link_dest",
		"after_publish_file",
		"after_state_append",
		"after_archive_append",
		"after_committed_receipt",
	}

	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			env := newBatchTestEnv(t)
			wantSum := seedCompletedHolding(t, env.transferDir(tr.id()), tr, testBatchRevision, transferSCDL, ".wav", audio)
			selRef := prepareBatchForTracks(t, env.cfg, testBatchRevision, tr)
			origState, _ := os.ReadFile(env.stateFile)
			origArchive, _ := os.ReadFile(env.archiveFile)

			injected := errors.New("simulated crash at " + step)
			commitCrashHook = func(s string) error {
				if s == step {
					return injected
				}
				return nil
			}
			t.Cleanup(func() { commitCrashHook = nil })

			if _, err := batchCommit(ctx, env.cfg, selRef, tr, env.transferDir(tr.id()), wantSum); !errors.Is(err, injected) {
				t.Fatalf("batchCommit crash at %s: got %v, want %v", step, err, injected)
			}
			commitCrashHook = nil

			// Discovery inspection MUST be read-only and offer ONLY the verified interrupted track.
			snapBeforeDiscover := env.liveSnapshot()
			pending, err := batchInspectPending(ctx, env.cfg)
			if err != nil || pending == nil {
				t.Fatalf("batchInspectPending at %s = (%+v, %v)", step, pending, err)
			}
			if env.liveSnapshot() != snapBeforeDiscover {
				t.Fatalf("batchInspectPending modified live files at %s", step)
			}
			if pending.revision == testBatchRevision || !revisionPattern.MatchString(pending.revision) {
				t.Fatalf("recovery revision = %q at %s", pending.revision, step)
			}
			pending2, err := batchInspectPending(ctx, env.cfg)
			if err != nil || pending2 == nil || pending2.revision != pending.revision {
				t.Fatalf("recovery revision not stable at %s: %v vs %v", step, pending2, err)
			}

			// Stale, unrelated, or multi-track approvals MUST fail closed without writes.
			for _, bad := range []struct {
				rev string
				ids []string
			}{
				{testBatchRevision, []string{tr.id()}},
				{pending.revision, []string{"909"}},
				{pending.revision, []string{tr.id(), "909"}},
			} {
				if _, err := batchCompletePending(ctx, env.cfg, bad.rev, bad.ids); err == nil {
					t.Fatalf("batchCompletePending accepted bad approval %+v at %s", bad, step)
				}
				if env.liveSnapshot() != snapBeforeDiscover {
					t.Fatalf("bad approval modified live files at %s", step)
				}
			}

			// New prepare and new commit MUST be refused while pending intent exists.
			if _, err := batchPrepare(env.cfg, testBatchRevision, []row{{ID: "909", Position: 1, Status: "new"}}); err == nil {
				t.Fatalf("batchPrepare succeeded during pending crash state at %s", step)
			}
			if _, err := batchCommit(ctx, env.cfg, selRef, tr, env.transferDir(tr.id()), wantSum); err == nil {
				t.Fatalf("batchCommit succeeded during pending crash state at %s", step)
			}

			// Confirmed recovery publish with EXACT recovery revision and single ID finishes cleanly.
			res, err := batchCompletePending(ctx, env.cfg, pending.revision, []string{tr.id()})
			if err != nil {
				t.Fatalf("batchCompletePending at %s: %v", step, err)
			}
			if len(res.Tracks) != 1 || res.Tracks[0].ID != tr.id() || res.Tracks[0].Position != 1 ||
				res.Tracks[0].Title != tr.Title || res.Tracks[0].Outcome != "new" ||
				res.Tracks[0].Publication != "published" || res.Tracks[0].SHA256 != wantSum {
				t.Fatalf("recovery result at %s = %+v", step, res)
			}

			// Verify clean, complete, independent publication and exact history.
			destPath := filepath.Join(env.libRoot, wantRel)
			srcInfo, _ := os.Lstat(filepath.Join(env.transferDir(tr.id()), "soundcloud-907.wav"))
			destInfo, err := os.Lstat(destPath)
			if err != nil {
				t.Fatalf("dest missing after recovery at %s: %v", step, err)
			}
			if os.SameFile(srcInfo, destInfo) {
				t.Fatalf("dest hard-linked to source after recovery at %s", step)
			}
			if n, ok := fileLinkCount(destInfo); ok && n != 1 {
				t.Fatalf("dest link count = %d after recovery at %s", n, step)
			}
			gotAudio, _ := os.ReadFile(destPath)
			if !bytes.Equal(gotAudio, audio) {
				t.Fatalf("dest audio bytes mismatch after recovery at %s", step)
			}
			gotState, _ := os.ReadFile(env.stateFile)
			if string(gotState) != string(origState)+"soundcloud 907 "+filepath.Join(env.libRoot, wantRel)+"\n" {
				t.Fatalf("state after recovery at %s = %q", step, string(gotState))
			}
			gotArchive, _ := os.ReadFile(env.archiveFile)
			if string(gotArchive) != string(origArchive)+"soundcloud 907\n" {
				t.Fatalf("archive after recovery at %s = %q", step, string(gotArchive))
			}
			if info, _ := os.Lstat(env.stateFile); info.Mode().Perm() != 0o644 {
				t.Fatalf("state perm changed at %s: %o", step, info.Mode().Perm())
			}
			if info, _ := os.Lstat(env.archiveFile); info.Mode().Perm() != 0o640 {
				t.Fatalf("archive perm changed at %s: %o", step, info.Mode().Perm())
			}

			// No leftover temp files, pending.tmp, or pending.json.
			for _, leftover := range []string{pendingIntentName, pendingTempName} {
				if _, err := os.Lstat(filepath.Join(env.holdingDir, batchDirName, leftover)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s still exists after recovery at %s", leftover, step)
				}
			}
			libEntries, _ := os.ReadDir(env.libRoot)
			for _, e := range libEntries {
				if strings.HasPrefix(e.Name(), ".udl-like-") {
					t.Fatalf("leftover library temp %q after recovery at %s", e.Name(), step)
				}
			}

			// Subsequent inspection sees clean slate, replay of recovery fails, and repeat batchCommit is idempotent.
			if afterPending, err := batchInspectPending(ctx, env.cfg); err != nil || afterPending != nil {
				t.Fatalf("post-recovery batchInspectPending at %s = (%+v, %v)", step, afterPending, err)
			}
			if _, err := batchCompletePending(ctx, env.cfg, pending.revision, []string{tr.id()}); err == nil {
				t.Fatalf("replayed batchCompletePending succeeded at %s", step)
			}
			if sum, err := batchCommit(ctx, env.cfg, selRef, tr, env.transferDir(tr.id()), wantSum); err != nil || sum != wantSum {
				t.Fatalf("post-recovery idempotent batchCommit at %s = (%q, %v)", step, sum, err)
			}
			if after, _ := os.ReadFile(env.stateFile); string(after) != string(gotState) {
				t.Fatalf("idempotent calls changed .scdl at %s", step)
			}
			if after, _ := os.ReadFile(env.archiveFile); string(after) != string(gotArchive) {
				t.Fatalf("idempotent calls changed archive at %s", step)
			}
		})
	}

	// Extra crash edge cases: pending.tmp without pending.json, partial library
	// temp bytes, and stale state/archive temp files.
	t.Run("pending_tmp_without_intent", func(t *testing.T) {
		env := newBatchTestEnv(t)
		batchDir := filepath.Join(env.holdingDir, batchDirName)
		_ = os.Mkdir(batchDir, 0o700)
		tmpPath := filepath.Join(batchDir, pendingTempName)
		writeFileMode(t, tmpPath, "{partial", 0o600)
		snap := env.liveSnapshot()
		// Read-only inspection accepts harmless unlinked debris without deleting it.
		if pending, err := batchInspectPending(ctx, env.cfg); err != nil || pending != nil {
			t.Fatalf("batchInspectPending(pending.tmp) = (%+v, %v)", pending, err)
		}
		if _, err := os.Lstat(tmpPath); err != nil {
			t.Fatalf("read-only inspection deleted pending.tmp: %v", err)
		}
		if env.liveSnapshot() != snap {
			t.Fatal("inspection changed live state")
		}
		// Invalid batchPrepare must not delete pending.tmp.
		if _, err := batchPrepare(env.cfg, "bad-rev", []row{{ID: "907", Position: 1, Status: "new"}}); err == nil {
			t.Fatal("invalid batchPrepare succeeded")
		}
		if _, err := os.Lstat(tmpPath); err != nil {
			t.Fatalf("invalid batchPrepare deleted pending.tmp: %v", err)
		}
		// Valid confirmed batchPrepare cleans harmless debris safely.
		if _, err := batchPrepare(env.cfg, testBatchRevision, []row{{ID: "907", Position: 1, Title: "Tone", Artist: "A", Duration: 3000, Status: "new"}}); err != nil {
			t.Fatalf("batchPrepare with pending.tmp: %v", err)
		}
		if _, err := os.Lstat(tmpPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("batchPrepare did not clean pending.tmp: %v", err)
		}
	})

	t.Run("partial_library_temp_and_stale_history_temps", func(t *testing.T) {
		env := newBatchTestEnv(t)
		wantSum := seedCompletedHolding(t, env.transferDir(tr.id()), tr, testBatchRevision, transferSCDL, ".wav", audio)
		selRef := prepareBatchForTracks(t, env.cfg, testBatchRevision, tr)
		commitCrashHook = func(s string) error {
			if s == "after_intent" {
				return errors.New("stop")
			}
			return nil
		}
		_, _ = batchCommit(ctx, env.cfg, selRef, tr, env.transferDir(tr.id()), wantSum)
		commitCrashHook = nil

		p, err := validateBatchConfig(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		intent, err := readCommitIntent(p)
		if err != nil {
			t.Fatal(err)
		}
		writeFileMode(t, filepath.Join(env.libRoot, intent.TempName), "half-written", 0o600)
		writeFileMode(t, filepath.Join(filepath.Dir(env.stateFile), intent.StateTempName), "half-state", 0o600)
		writeFileMode(t, filepath.Join(filepath.Dir(env.archiveFile), intent.ArchiveTempName), "half-archive", 0o600)

		pending, err := batchInspectPending(ctx, env.cfg)
		if err != nil || pending == nil {
			t.Fatalf("batchInspectPending: %v", err)
		}
		if _, err := batchCompletePending(ctx, env.cfg, pending.revision, []string{tr.id()}); err != nil {
			t.Fatalf("batchCompletePending: %v", err)
		}
		for _, leftover := range []string{
			filepath.Join(env.libRoot, intent.TempName),
			filepath.Join(filepath.Dir(env.stateFile), intent.StateTempName),
			filepath.Join(filepath.Dir(env.archiveFile), intent.ArchiveTempName),
		} {
			if _, err := os.Lstat(leftover); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("temp file %q was not cleaned up", leftover)
			}
		}
	})
}

func TestBatchCommitRefusesConflictsAndSubstitutions(t *testing.T) {
	ctx := context.Background()
	audio := generateTestAudio(t, ".wav", "3")
	tr := makeTrack(907, "Café", 3000)
	wantRel := "Café [907].wav"

	conflictCases := map[string]func(*batchTestEnv) string{
		"existing exact file": func(e *batchTestEnv) string {
			writeFileMode(t, filepath.Join(e.libRoot, wantRel), "mine", 0o644)
			return e.transferDir(tr.id())
		},
		"case alias in library": func(e *batchTestEnv) string {
			writeFileMode(t, filepath.Join(e.libRoot, "café [907].wav"), "mine", 0o644)
			return e.transferDir(tr.id())
		},
		"unicode NFD alias in library": func(e *batchTestEnv) string {
			writeFileMode(t, filepath.Join(e.libRoot, norm.NFD.String(wantRel)), "mine", 0o644)
			return e.transferDir(tr.id())
		},
		"dangling symlink at destination": func(e *batchTestEnv) string {
			_ = os.Symlink(filepath.Join(e.root, "missing.wav"), filepath.Join(e.libRoot, wantRel))
			return e.transferDir(tr.id())
		},
		"directory at destination": func(e *batchTestEnv) string {
			_ = os.Mkdir(filepath.Join(e.libRoot, wantRel), 0o700)
			return e.transferDir(tr.id())
		},
		"duplicate ID in another library file": func(e *batchTestEnv) string {
			writeFileMode(t, filepath.Join(e.libRoot, "Other [907].mp3"), "other", 0o644)
			return e.transferDir(tr.id())
		},
		"matching title already in library": func(e *batchTestEnv) string {
			writeFileMode(t, filepath.Join(e.libRoot, "Café.mp3"), "other", 0o644)
			return e.transferDir(tr.id())
		},
		"unfinished stage dir in library": func(e *batchTestEnv) string {
			_ = os.Mkdir(filepath.Join(e.libRoot, ".udl-stage-1"), 0o700)
			return e.transferDir(tr.id())
		},
		"id already in scdl": func(e *batchTestEnv) string {
			data, _ := os.ReadFile(e.stateFile)
			writeFileMode(t, e.stateFile, string(data)+"soundcloud 907 Old.mp3\n", 0o644)
			return e.transferDir(tr.id())
		},
		"id already in archive": func(e *batchTestEnv) string {
			data, _ := os.ReadFile(e.archiveFile)
			writeFileMode(t, e.archiveFile, string(data)+"soundcloud 907\n", 0o640)
			return e.transferDir(tr.id())
		},
		"id already in verified record": func(e *batchTestEnv) string {
			rec := `{"url":"` + profile + `/likes","library":"` + e.libRoot + `","order":["907"],"files":{"907":{"path":"Old.mp3","sha256":"` + testBatchRevision + `","size":10}}}`
			writeFileMode(t, e.stateFile+".verified.json", rec, 0o600)
			return e.transferDir(tr.id())
		},
		"other scdl id claims colliding filename": func(e *batchTestEnv) string {
			data, _ := os.ReadFile(e.stateFile)
			writeFileMode(t, e.stateFile, string(data)+"soundcloud 999 café [907].wav\n", 0o644)
			return e.transferDir(tr.id())
		},
		"mid-line scdl": func(e *batchTestEnv) string {
			writeFileMode(t, e.stateFile, "soundcloud 908 Known.mp3", 0o644)
			return e.transferDir(tr.id())
		},
		"mid-line archive": func(e *batchTestEnv) string {
			writeFileMode(t, e.archiveFile, "soundcloud 908", 0o640)
			return e.transferDir(tr.id())
		},
		"symlinked scdl": func(e *batchTestEnv) string {
			realState := filepath.Join(e.root, "real.scdl")
			data, _ := os.ReadFile(e.stateFile)
			writeFileMode(t, realState, string(data), 0o644)
			_ = os.Remove(e.stateFile)
			_ = os.Symlink(realState, e.stateFile)
			return e.transferDir(tr.id())
		},
		"untrusted holding dir": func(e *batchTestEnv) string {
			other := filepath.Join(e.root, "untrusted")
			seedCompletedHolding(t, other, tr, testBatchRevision, transferSCDL, ".wav", audio)
			return other
		},
		"wrong transfer id dir": func(e *batchTestEnv) string {
			other := e.transferDir("999")
			seedCompletedHolding(t, other, tr, testBatchRevision, transferSCDL, ".wav", audio)
			return other
		},
		"substituted audio bytes": func(e *batchTestEnv) string {
			d := e.transferDir(tr.id())
			tampered := append([]byte(nil), audio...)
			tampered[len(tampered)-1] ^= 1
			_ = os.WriteFile(filepath.Join(d, "soundcloud-907.wav"), tampered, 0o600)
			return d
		},
	}

	for name, setup := range conflictCases {
		t.Run(name, func(t *testing.T) {
			env := newBatchTestEnv(t)
			wantSum := seedCompletedHolding(t, env.transferDir(tr.id()), tr, testBatchRevision, transferSCDL, ".wav", audio)
			selRef := prepareBatchForTracks(t, env.cfg, testBatchRevision, tr)
			dir := setup(env)
			snap := env.liveSnapshot()
			if _, err := batchCommit(ctx, env.cfg, selRef, tr, dir, wantSum); err == nil {
				t.Fatalf("batchCommit unexpectedly succeeded for %q", name)
			}
			if env.liveSnapshot() != snap {
				t.Fatalf("batchCommit modified live files on conflict %q", name)
			}
		})
	}
}

func TestBatchRecoverRefusesAlteredOrConflictingPartialState(t *testing.T) {
	ctx := context.Background()
	audio := generateTestAudio(t, ".wav", "3")
	tr := makeTrack(907, "Recovery Guard", 3000)
	wantRel := "Recovery Guard [907].wav"

	cases := map[string]struct {
		crashStep string
		tamper    func(*batchTestEnv)
	}{
		"altered published bytes": {
			crashStep: "after_publish_file",
			tamper: func(e *batchTestEnv) {
				dest := filepath.Join(e.libRoot, wantRel)
				data, _ := os.ReadFile(dest)
				data[len(data)-1] ^= 0xff
				_ = os.WriteFile(dest, data, 0o644)
			},
		},
		"published file replaced with symlink": {
			crashStep: "after_publish_file",
			tamper: func(e *batchTestEnv) {
				dest := filepath.Join(e.libRoot, wantRel)
				other := filepath.Join(e.root, "copy.wav")
				_ = os.WriteFile(other, audio, 0o644)
				_ = os.Remove(dest)
				_ = os.Symlink(other, dest)
			},
		},
		"published file hard-linked to source": {
			crashStep: "after_publish_file",
			tamper: func(e *batchTestEnv) {
				dest := filepath.Join(e.libRoot, wantRel)
				_ = os.Remove(dest)
				_ = os.Link(filepath.Join(e.transferDir(tr.id()), "soundcloud-907.wav"), dest)
			},
		},
		"conflicting scdl path": {
			crashStep: "after_publish_file",
			tamper: func(e *batchTestEnv) {
				data, _ := os.ReadFile(e.stateFile)
				writeFileMode(t, e.stateFile, string(data)+"soundcloud 907 Wrong.wav\n", 0o644)
			},
		},
		"archive present before scdl": {
			crashStep: "after_publish_file",
			tamper: func(e *batchTestEnv) {
				data, _ := os.ReadFile(e.archiveFile)
				writeFileMode(t, e.archiveFile, string(data)+"soundcloud 907\n", 0o640)
			},
		},
		"dest deleted after scdl append": {
			crashStep: "after_state_append",
			tamper: func(e *batchTestEnv) {
				_ = os.Remove(filepath.Join(e.libRoot, wantRel))
			},
		},
		"altered source before copy": {
			crashStep: "after_intent",
			tamper: func(e *batchTestEnv) {
				src := filepath.Join(e.transferDir(tr.id()), "soundcloud-907.wav")
				data, _ := os.ReadFile(src)
				data[len(data)-1] ^= 0xff
				_ = os.WriteFile(src, data, 0o600)
			},
		},
		"tampered pending intent": {
			crashStep: "after_intent",
			tamper: func(e *batchTestEnv) {
				p := filepath.Join(e.holdingDir, batchDirName, pendingIntentName)
				data, _ := os.ReadFile(p)
				writeFileMode(t, p, strings.ReplaceAll(string(data), wantRel, "../escape.wav"), 0o600)
			},
		},
		"world readable pending intent": {
			crashStep: "after_intent",
			tamper: func(e *batchTestEnv) {
				_ = os.Chmod(filepath.Join(e.holdingDir, batchDirName, pendingIntentName), 0o644)
			},
		},
		"deleted bound frozen selection": {
			crashStep: "after_intent",
			tamper: func(e *batchTestEnv) {
				selDir := filepath.Join(e.holdingDir, batchDirName, selectionsDirName)
				entries, _ := os.ReadDir(selDir)
				for _, entry := range entries {
					_ = os.Remove(filepath.Join(selDir, entry.Name()))
				}
			},
		},
		"tampered bound frozen selection": {
			crashStep: "after_intent",
			tamper: func(e *batchTestEnv) {
				selDir := filepath.Join(e.holdingDir, batchDirName, selectionsDirName)
				entries, _ := os.ReadDir(selDir)
				p := filepath.Join(selDir, entries[0].Name())
				data, _ := os.ReadFile(p)
				writeFileMode(t, p, strings.ReplaceAll(string(data), "Recovery Guard", "Other Title"), 0o600)
			},
		},
		"config changed since frozen selection": {
			crashStep: "after_intent",
			tamper: func(e *batchTestEnv) {
				e.cfg.CutoffTrackID = "904"
			},
		},
		"paired verified record appeared before recovery": {
			crashStep: "after_publish_file",
			tamper: func(e *batchTestEnv) {
				writeFileMode(t, e.stateFile+".verified.json", `{"url":"`+profile+`/likes","library":"`+e.libRoot+`","order":[],"files":{}}`, 0o600)
			},
		},
		"paired verified symlink appeared before recovery": {
			crashStep: "after_publish_file",
			tamper: func(e *batchTestEnv) {
				_ = os.Symlink(filepath.Join(e.root, "missing.json"), e.stateFile+".verified.json")
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := newBatchTestEnv(t)
			wantSum := seedCompletedHolding(t, env.transferDir(tr.id()), tr, testBatchRevision, transferSCDL, ".wav", audio)
			selRef := prepareBatchForTracks(t, env.cfg, testBatchRevision, tr)
			commitCrashHook = func(s string) error {
				if s == tc.crashStep {
					return errors.New("stop")
				}
				return nil
			}
			_, _ = batchCommit(ctx, env.cfg, selRef, tr, env.transferDir(tr.id()), wantSum)
			commitCrashHook = nil

			// Capture the valid recovery revision before tampering to prove even
			// an earlier valid recovery revision fails closed once tampered.
			prePending, err := batchInspectPending(ctx, env.cfg)
			if err != nil || prePending == nil {
				t.Fatalf("pre-tamper batchInspectPending: %v", err)
			}

			tc.tamper(env)
			snap := env.liveSnapshot()

			if _, err := batchInspectPending(ctx, env.cfg); err == nil {
				t.Fatalf("batchInspectPending accepted tampered state %q", name)
			}
			if env.liveSnapshot() != snap {
				t.Fatalf("batchInspectPending modified live files for %q", name)
			}
			if _, err := batchCompletePending(ctx, env.cfg, prePending.revision, []string{tr.id()}); err == nil {
				t.Fatalf("batchCompletePending accepted tampered state %q", name)
			}
			if env.liveSnapshot() != snap {
				t.Fatalf("batchCompletePending modified live files on conflict %q", name)
			}
		})
	}
}
