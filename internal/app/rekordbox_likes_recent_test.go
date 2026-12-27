package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/rekordbox/bridge"
	"github.com/jaa/update-downloads/internal/rekordbox/playlistsync"
	"github.com/jaa/update-downloads/internal/rekordbox/sourceimport"
)

// recentLab is a Mac without a worker record: only the manifest describes files.
type recentLab struct {
	*likesLab
	batches []engine.RecentBatch
	library string
}

func newRecentLab(t *testing.T) *recentLab {
	l := &recentLab{likesLab: newLikesLab(t), library: likesTestLibrary}
	if err := errors.Join(os.Remove(l.state), os.Remove(l.state+".verified.json")); err != nil {
		t.Fatal(err)
	}
	return l
}

// deliver settles verified files without touching any worker record.
func (l *recentLab) deliver(ids ...string) {
	l.Helper()
	for _, id := range ids {
		body := "audio " + id
		l.write(filepath.Join(l.music, id+".mp3"), body)
		l.files[id] = engine.VerifiedMedia{Path: id + ".mp3", SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(body))), Size: int64(len(body))}
	}
}

// batch prepares a selection. IDs are newest first; window can be nil.
func (l *recentLab) batch(window []string, ids ...string) {
	b := engine.RecentBatch{Revision: fmt.Sprintf("%064x", len(l.batches)+1), Window: window}
	for i, id := range ids {
		b.Selected = append(b.Selected, engine.ApprovedLike{SoundCloudID: id, Position: i + 1})
	}
	l.batches = append(l.batches, b)
}

func (l *recentLab) manifest() string {
	l.Helper()
	files := map[string]map[string]any{}
	for id, file := range l.files {
		files[id] = map[string]any{"path": file.Path, "size": file.Size, "sha256": file.SHA256}
	}
	data, err := json.Marshal(map[string]any{"version": 1, "sourceId": engine.LikesSourceID, "url": likesTestURL, "library": l.library, "batches": l.batches, "files": files})
	if err != nil {
		l.Fatal(err)
	}
	path := filepath.Join(l.root, "recent.json")
	l.write(path, string(data))
	return path
}

func (l *recentLab) tryRecent(analyse bool) (RekordboxLikesImportResult, error) {
	l.Helper()
	req := RekordboxLikesImportRequest{Config: l.cfg, RecentManifestPath: l.manifest(), Analyse: analyse}
	plan, err := l.use.Plan(context.Background(), req)
	if err != nil {
		return RekordboxLikesImportResult{}, err
	}
	return l.use.Apply(context.Background(), req, plan)
}

func (l *recentLab) runRecent(analyse bool, want ...string) RekordboxLikesImportResult {
	l.Helper()
	before := l.loadDB().Contents
	result, err := l.tryRecent(analyse)
	if err != nil {
		l.Fatal(err)
	}
	var got []string
	for _, row := range result.Plan.Rows {
		got = append(got, row.SoundCloudID+"="+row.Outcome)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		l.Fatalf("outcomes %v, want %v (%+v)", got, want, result.Plan.Rows)
	}
	l.unchanged(before)
	return result
}

// receipts checks that exactly these IDs have a receipt matching the collection.
func (l *recentLab) receipts(result RekordboxLikesImportResult, ids ...string) {
	l.Helper()
	rows := map[string]map[string]any{}
	for _, row := range l.loadDB().Contents {
		rows[row["FolderPath"].(string)] = row
	}
	var got []string
	for _, r := range result.Receipts {
		got = append(got, r.SoundCloudID)
		file := l.files[r.SoundCloudID]
		row := rows[r.Path]
		if row == nil || r.Path != filepath.Join(l.music, file.Path) || r.SHA256 != file.SHA256 || r.Size != file.Size ||
			r.ContentKey != fmt.Sprintf("%x", sha256.Sum256([]byte(row["UUID"].(string)))) {
			l.Fatalf("receipt %+v does not match row %+v", r, row)
		}
	}
	slices.Sort(got)
	if result.Receipts == nil || !slices.Equal(got, ids) {
		l.Fatalf("receipts %v, want %v", got, ids)
	}
}

func TestRecentImportReservesEveryBatchAndRepairsFailures(t *testing.T) {
	l := newRecentLab(t)
	l.batch([]string{"13", "12", "11", "5"}, "13", "12", "11")
	l.batch([]string{"15", "14", "13", "12", "11"}, "15", "14")
	l.deliver("11", "13", "15")
	first := l.runRecent(false, "11=import", "12=waiting", "13=import", "14=waiting", "15=import")
	l.receipts(first, "11", "13", "15")
	l.order("15", "13", "11", "Old")
	slot := l.slot("12")
	if first.Imported != 3 || l.backups != 1 || first.Analysis != nil {
		t.Fatalf("%+v", first)
	}
	if entries, _ := filepath.Glob(l.state + "*"); len(entries) != 2 { // ledger and its lock
		t.Fatalf("the worker's history was touched: %v", entries)
	}

	// 12 fails again, is selected in a later batch and then arrives.
	l.clock = l.clock.Add(48 * time.Hour)
	l.batch([]string{"16", "15", "14", "13", "12", "11"}, "16", "12")
	l.deliver("12", "16")
	late := l.runRecent(false, "11=imported", "12=import", "13=imported", "14=waiting", "15=imported", "16=import")
	l.receipts(late, "11", "12", "13", "15", "16")
	l.order("16", "15", "13", "12", "11", "Old")
	if l.slot("12").CreatedAt != slot.CreatedAt {
		t.Fatal("the failed Like lost its date")
	}
	// Replaying writes nothing and still returns every receipt, even while
	// Rekordbox is open.
	backups := l.backups
	l.use.CheckClosed = func(context.Context, string) error { return errors.New("open") }
	l.receipts(l.runRecent(false, "11=imported", "12=imported", "13=imported", "14=waiting", "15=imported", "16=imported"), "11", "12", "13", "15", "16")
	if l.backups != backups {
		t.Fatal("replay made a backup")
	}
}

func TestRecentImportRecoversInterruptedRuns(t *testing.T) {
	for crash, outcome := range map[string]string{"before_commit": "=import", "after_commit": "=recover"} {
		t.Run(crash, func(t *testing.T) {
			l := newRecentLab(t)
			l.batch(nil, "12", "11")
			l.deliver("11", "12")
			t.Setenv("FAKE_REKORDBOX_CRASH", crash)
			if _, err := l.tryRecent(false); err == nil {
				t.Fatal("expected an interrupted helper")
			}
			t.Setenv("FAKE_REKORDBOX_CRASH", "")
			bound := l.slot("11")
			l.clock = l.clock.Add(time.Hour)
			l.receipts(l.runRecent(false, "11"+outcome, "12"+outcome), "11", "12")
			if after := l.slot("11"); after.RowUUID != bound.RowUUID || after.CreatedAt != bound.CreatedAt || after.State != sourceimport.SlotImported {
				t.Fatalf("retry changed the identity: %+v %+v", bound, after)
			}
			l.order("12", "11", "Old")
		})
	}
}

func TestRecentImportStaysApartFromApprovals(t *testing.T) {
	l := newRecentLab(t)
	l.batch(nil, "11")
	l.runRecent(false, "11=waiting")
	if _, err := l.try(""); err == nil || !strings.Contains(err.Error(), "--approval") {
		t.Fatalf("a plain retry used recent batches: %v", err)
	}
	// Ordinary imports keep holding the date.
	l.feed = []string{"11"}
	l.arrive("11")
	if plan, err := l.ordinary(true); err != nil || plan.HasChanges() {
		t.Fatalf("ordinary import took a reserved Like: %+v %v", plan, err)
	}
	if _, err := l.ordinary(false); !errors.Is(err, errReservedReorder) {
		t.Fatal(err)
	}
	// An approval in the same ledger neither imports nor reports recent slots,
	// except when its own Like is already reserved there.
	l.feed = []string{"13", "12", "11"}
	l.saveRecord()
	l.run(l.approve("11", "12", "13"), "11=not_reserved", "12=waiting", "13=waiting")
	l.arrive("12")
	l.files = map[string]engine.VerifiedMedia{}
	l.deliver("11")
	l.receipts(l.runRecent(false, "11=import"), "11")
	l.order("11", "Old")
	if l.slot("12").State != sourceimport.SlotReserved {
		t.Fatal("a recent run imported an approved Like")
	}
}

func TestRecentImportKeepsSafeguards(t *testing.T) {
	t.Run("older than a dated Like", func(t *testing.T) {
		l := newRecentLab(t)
		l.batch(nil, "13")
		l.deliver("13")
		l.runRecent(false, "13=import")
		l.batch([]string{"13", "12"}, "12")
		l.deliver("12")
		l.receipts(l.runRecent(false, "12=not_reserved", "13=imported"), "13")
	})
	t.Run("already in the collection", func(t *testing.T) {
		l := newRecentLab(t)
		l.batch(nil, "11")
		l.deliver("11")
		l.addRow("50", filepath.Join(l.music, "11.mp3"), "2026-03-01T10:00:00.900Z")
		l.receipts(l.runRecent(false, "11=not_reserved"))
	})
	t.Run("later window reorders", func(t *testing.T) {
		l := newRecentLab(t)
		l.batch(nil, "12", "11")
		l.runRecent(false, "11=waiting", "12=waiting")
		l.batch([]string{"13", "11", "12"}, "13")
		l.deliver("11", "13")
		l.runRecent(false, "11=refused", "12=waiting", "13=import")
	})
	t.Run("changed bytes", func(t *testing.T) {
		l := newRecentLab(t)
		l.batch(nil, "12", "11")
		l.deliver("11", "12")
		l.write(filepath.Join(l.music, "11.mp3"), "audio 99")
		l.receipts(l.runRecent(false, "11=refused", "12=import"), "12")
		l.write(filepath.Join(l.music, "11.mp3"), "audio 11")
		l.write(filepath.Join(l.music, "12.mp3"), "retagged")
		result := l.runRecent(false, "11=import", "12=imported")
		l.receipts(result, "11")
		if !strings.Contains(strings.Join(result.Plan.Warnings, "\n"), "Like 12 was imported") {
			t.Fatalf("no warning: %v", result.Plan.Warnings)
		}
	})
	t.Run("batch inserted before a reserved one", func(t *testing.T) {
		l := newRecentLab(t)
		l.batch(nil, "11")
		l.runRecent(false, "11=waiting")
		l.batch(nil, "12")
		slices.Reverse(l.batches)
		if _, err := l.tryRecent(false); err == nil || !strings.Contains(err.Error(), "another order") {
			t.Fatal(err)
		}
	})
	t.Run("unlisted batch keeps its dates", func(t *testing.T) {
		l := newRecentLab(t)
		l.batch(nil, "11")
		l.runRecent(false, "11=waiting")
		l.batches = nil
		l.batch(nil, "12")
		l.batches[0].Revision = strings.Repeat("b", 64)
		if result := l.runRecent(false, "12=waiting"); len(result.Plan.Warnings) != 2 || l.slot("12").CreatedAt <= l.slot("11").CreatedAt {
			t.Fatalf("%v", result.Plan.Warnings)
		}
	})
	t.Run("other library", func(t *testing.T) {
		l := newRecentLab(t)
		l.batch(nil, "11")
		l.runRecent(false, "11=waiting")
		l.library = "/srv/other"
		if _, err := l.tryRecent(false); err == nil {
			t.Fatal("accepted another worker library")
		}
	})
	t.Run("Rekordbox open", func(t *testing.T) {
		l := newRecentLab(t)
		l.batch(nil, "11")
		l.deliver("11")
		l.use.CheckClosed = func(context.Context, string) error { return errors.New("open") }
		if _, err := l.tryRecent(false); err == nil || l.backups != 0 {
			t.Fatal(err)
		}
		if _, err := os.Stat(l.ledger()); !os.IsNotExist(err) {
			t.Fatal("refused run reserved dates")
		}
	})
}

// labAnalysis reads the imported rows from the JSON library and records what
// the analysis writes.
type labAnalysis struct {
	*recentLab
	asked    []string
	applied  []bridge.AnalysisApplyRequest
	analysed map[string]bool
	respond  func(bridge.AnalysisApplyRequest) (bridge.AnalysisApplyResponse, error)
}

func (a *labAnalysis) AnalysisInspect(_ context.Context, req bridge.AnalysisInspectRequest) (bridge.AnalysisInspectResponse, error) {
	resp := bridge.AnalysisInspectResponse{KeyNotation: "classic"}
	if req.All || len(req.PathPrefixes) > 0 || req.Playlist != "" {
		return resp, errors.New("analysis is not scoped")
	}
	a.asked = nil
	for _, row := range a.loadDB().Contents {
		id := fmt.Sprint(row["ID"])
		if !slices.Contains(req.ContentIDs, id) {
			continue
		}
		content := bridge.AnalysisContent{ID: id, Path: row["FolderPath"].(string), UUID: row["UUID"].(string)}
		a.asked = append(a.asked, strings.TrimSuffix(filepath.Base(content.Path), ".mp3"))
		if a.analysed[id] {
			content.AnalysisDataPath, content.ANLZExists, content.Analysed = "/PIONEER/USBANLZ/x/ANLZ0000.DAT", true, 105
		}
		resp.Contents = append(resp.Contents, content)
	}
	slices.Sort(a.asked)
	return resp, nil
}

func (a *labAnalysis) AnalysisApply(_ context.Context, req bridge.AnalysisApplyRequest) (bridge.AnalysisApplyResponse, error) {
	a.applied = append(a.applied, req)
	if a.respond != nil {
		return a.respond(req)
	}
	var resp bridge.AnalysisApplyResponse
	for _, row := range req.Rows {
		a.analysed[row.Content.ID] = true
		resp.Rows = append(resp.Rows, bridge.AnalysisAppliedRow{ID: row.Content.ID})
	}
	return resp, nil
}

func newLabAnalysis(t *testing.T) *labAnalysis {
	l := &labAnalysis{recentLab: newRecentLab(t), analysed: map[string]bool{}}
	t.Setenv("UDL_RBL_ANALYSE", "/usr/bin/true")
	if _, err := os.Stat("/usr/bin/true"); err != nil {
		t.Skip("/usr/bin/true")
	}
	l.use.Analysis = RekordboxAnalysisUseCase{Bridge: l, RunAnalyser: func(context.Context, AnalyserCall) (bridge.AnalysisResult, error) {
		return bridge.AnalysisResult{BPM: 128, Key: "Ebm", Mode: "rbxport", AnalyserVersion: "rev", DurationSeconds: 180, Files: []string{"ANLZ0000.DAT", "ANLZ0000.EXT", "ANLZ0000.2EX"}}, nil
	}}
	return l
}

func TestRecentImportAnalysesOnlyItsOwnRowsOnce(t *testing.T) {
	l := newLabAnalysis(t)
	l.batch(nil, "12", "11")
	l.deliver("11")
	result := l.runRecent(true, "11=import", "12=waiting")
	if result.Analysis == nil || result.Analysis.Status != LikesAnalysisComplete || len(l.applied) != 1 || !slices.Equal(l.asked, []string{"11"}) || l.backups != 1 {
		t.Fatalf("%+v %v backups %d", result.Analysis, l.asked, l.backups)
	}
	// The next run asks about both rows but writes only the new one.
	l.deliver("12")
	result = l.runRecent(true, "11=imported", "12=import")
	if len(l.applied) != 2 || len(l.applied[1].Rows) != 1 || filepath.Base(l.applied[1].Rows[0].Content.Path) != "12.mp3" || !slices.Equal(l.asked, []string{"11", "12"}) {
		t.Fatalf("%+v", l.applied)
	}
	l.receipts(result, "11", "12")
	// Nothing is left to do, so no backup is made.
	backups := l.backups
	result = l.runRecent(true, "11=imported", "12=imported")
	if result.Analysis.Status != LikesAnalysisComplete || len(l.applied) != 2 || l.backups != backups || result.BackupPath != "" {
		t.Fatalf("%+v", result)
	}
}

func TestRecentImportRetriesAnalysisAfterAnInterruption(t *testing.T) {
	l := newLabAnalysis(t)
	l.batch(nil, "12", "11")
	l.deliver("11", "12")
	l.respond = func(bridge.AnalysisApplyRequest) (bridge.AnalysisApplyResponse, error) {
		return bridge.AnalysisApplyResponse{}, errors.New("killed")
	}
	result := l.runRecent(true, "11=import", "12=import")
	l.receipts(result, "11", "12") // The import stands on its own.
	if result.Analysis.Status != LikesAnalysisFailed || result.Analysis.Error == "" || result.BackupPrune != nil {
		t.Fatalf("%+v", result.Analysis)
	}
	// One track is analysed, the other fails.
	l.respond = func(req bridge.AnalysisApplyRequest) (bridge.AnalysisApplyResponse, error) {
		l.analysed[req.Rows[0].Content.ID] = true
		return bridge.AnalysisApplyResponse{Rows: []bridge.AnalysisAppliedRow{{ID: req.Rows[0].Content.ID}, {ID: req.Rows[1].Content.ID, Error: "bad audio"}}}, nil
	}
	backups := l.backups
	result = l.runRecent(true, "11=imported", "12=imported")
	l.receipts(result, "11", "12")
	if result.Analysis.Status != LikesAnalysisIncomplete || l.backups != backups+1 || result.BackupPath == "" {
		t.Fatalf("%+v backups %d", result, l.backups)
	}
	l.respond = nil
	result = l.runRecent(true, "11=imported", "12=imported")
	last := l.applied[len(l.applied)-1]
	// A killed publication can leave files at the path derived from the row's
	// own UUID. The library names no analysis, so they may be replaced.
	if result.Analysis.Status != LikesAnalysisComplete || len(last.Rows) != 1 || !last.Reanalyse {
		t.Fatalf("%+v %+v", result.Analysis, last)
	}
}

func TestRecentImportRefusesUnsafeAnalysis(t *testing.T) {
	// The abort names a backup taken before the import, so restoring it removes
	// the new rows but keeps those of earlier runs.
	for name, tc := range map[string]struct {
		again, restore bool
		retry          string
	}{
		"library needs its backup":         {restore: true, retry: "12=import"},
		"backup restored after two aborts": {again: true, restore: true, retry: "12=import"},
		"library kept without its backup":  {retry: "12=recover"},
		"library kept after two aborts":    {again: true, retry: "12=recover"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLabAnalysis(t)
			l.use.CreateBackup = playlistsync.CreateBackup
			l.batch(nil, "12", "11")
			l.deliver("11")
			l.receipts(l.runRecent(true, "11=import", "12=waiting"), "11")

			l.deliver("12")
			l.clock = l.clock.Add(time.Hour)
			l.respond = func(req bridge.AnalysisApplyRequest) (bridge.AnalysisApplyResponse, error) {
				return bridge.AnalysisApplyResponse{Aborted: "recovery failed", Rows: []bridge.AnalysisAppliedRow{{ID: req.Rows[0].Content.ID, Error: "recovery failed"}}}, nil
			}
			abort := func(outcome string) RekordboxLikesImportResult {
				t.Helper()
				result := l.runRecent(true, "11=imported", outcome)
				l.receipts(result)
				if result.Analysis.Status != LikesAnalysisAborted || result.BackupPath == "" || result.BackupPrune != nil {
					t.Fatalf("%+v", result)
				}
				return result
			}
			aborted := abort("12=import")
			bound := l.slot("12")
			if bound.File == nil || bound.RowUUID == "" {
				t.Fatalf("the abort lost the row identity: %+v", bound)
			}
			if tc.again {
				l.clock = l.clock.Add(time.Hour)
				abort("12=recover")
			}
			if tc.restore {
				library := filepath.Dir(l.db)
				if err := errors.Join(os.RemoveAll(library), os.Rename(aborted.BackupPath, library)); err != nil {
					t.Fatal(err)
				}
				l.order("11", "Old")
			}

			l.respond = nil
			l.clock = l.clock.Add(time.Hour)
			result := l.runRecent(true, "11=imported", tc.retry)
			if result.Analysis.Status != LikesAnalysisComplete {
				t.Fatalf("%+v", result.Analysis)
			}
			l.receipts(result, "11", "12")
			l.order("12", "11", "Old")
			after := l.slot("12")
			if after.State != sourceimport.SlotImported || after.RowUUID != bound.RowUUID || *after.File != *bound.File || after.CreatedAt != bound.CreatedAt {
				t.Fatalf("retry changed the identity: %+v %+v", bound, after)
			}
			// A replay reports the same receipts from the saved record.
			replay := l.runRecent(true, "11=imported", "12=imported")
			l.receipts(replay, "11", "12")
			if !slices.Equal(replay.Receipts, result.Receipts) {
				t.Fatalf("receipts changed: %+v %+v", result.Receipts, replay.Receipts)
			}
		})
	}
	t.Run("missing analyser", func(t *testing.T) {
		l := newLabAnalysis(t)
		l.use.Analysis.RunAnalyser = nil
		t.Setenv("UDL_RBL_ANALYSE", filepath.Join(l.root, "missing"))
		l.batch(nil, "11")
		l.deliver("11")
		if _, err := l.tryRecent(true); err == nil || l.backups != 0 || len(l.loadDB().Contents) != 2 {
			t.Fatal("wrote without an analyser", err)
		}
	})
	t.Run("row without a manifest", func(t *testing.T) {
		l := newLabAnalysis(t)
		if _, err := l.use.Plan(context.Background(), RekordboxLikesImportRequest{Config: l.cfg, Analyse: true}); err == nil {
			t.Fatal("analysis without a manifest")
		}
	})
}
