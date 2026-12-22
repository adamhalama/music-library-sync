package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/rekordbox/sourceimport"
)

// LikesImportReceipt proves that one verified file is in the collection.
type LikesImportReceipt struct {
	SoundCloudID string `json:"soundcloudId"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	Path         string `json:"path"`
	// ContentKey is the lowercase hex SHA-256 of the row's exact UUID text.
	ContentKey string `json:"contentKey"`

	contentID, uuid string
}

func newLikesImportReceipt(target string, slot *sourceimport.Slot) LikesImportReceipt {
	return LikesImportReceipt{SoundCloudID: slot.SoundCloudID, SHA256: slot.File.SHA256, Size: slot.File.Size,
		Path: filepath.Join(target, slot.File.Path), ContentKey: fmt.Sprintf("%x", sha256.Sum256([]byte(slot.RowUUID))),
		contentID: slot.ContentID, uuid: slot.RowUUID}
}

// Receipts returns the tracks that were in the collection before this run.
func (p RekordboxLikesImportPlan) Receipts() []LikesImportReceipt {
	return append([]LikesImportReceipt{}, p.verified...)
}

// Analysis states of a recent import. None of them undoes the import.
const (
	LikesAnalysisComplete   = "complete"   // every track is analysed or was skipped
	LikesAnalysisIncomplete = "incomplete" // some tracks failed
	LikesAnalysisFailed     = "failed"     // the step stopped before finishing
	LikesAnalysisAborted    = "aborted"    // the library needs its backup restored
)

// LikesAnalysisOutcome reports analysis apart from the import it follows.
type LikesAnalysisOutcome struct {
	Status string                `json:"status"`
	Error  string                `json:"error,omitempty"`
	Tracks []AnalysisTrackResult `json:"tracks"`
}

// keepsLibrary reports whether older backups can be pruned.
func (o *LikesAnalysisOutcome) keepsLibrary() bool {
	return o == nil || o.Status == LikesAnalysisComplete
}

func isApprovalBatch(b sourceimport.SlotBatch) bool { return b.Recent == nil }

func unlistedBatchWarnings(ledger *sourceimport.SlotLedger, inScope func(sourceimport.SlotBatch) bool) []string {
	pending := 0
	for _, batch := range ledger.Batches {
		if batch.Recent == nil || inScope(batch) {
			continue
		}
		for _, slot := range batch.Slots {
			if slot.Refusal == "" && slot.State == sourceimport.SlotReserved {
				pending++
			}
		}
	}
	if pending == 0 {
		return nil
	}
	return []string{fmt.Sprintf("%d Likes keep reserved dates from batches this manifest does not list", pending)}
}

// verifyImported collects the tracks that are already in the collection and
// whose file still matches the bytes that were imported.
func (p *RekordboxLikesImportPlan) verifyImported(likes engine.VerifiedLikes) error {
	for _, row := range p.Rows {
		if row.Outcome != sourceimport.OutcomeImported {
			continue
		}
		slot := p.ledger.Find(row.SoundCloudID)
		if slot == nil || slot.File == nil {
			return errors.New("internal error: imported Like has no reserved row")
		}
		_, err := slot.File.VerifyIn(p.TargetDir)
		if file, listed := likes.Files[row.SoundCloudID]; err == nil && listed && file != *slot.File {
			err = errors.New("the manifest describes another file")
		}
		if err != nil {
			p.Warnings = append(p.Warnings, fmt.Sprintf("Like %s was imported, but its file can no longer be verified, so it has no receipt: %v", row.SoundCloudID, err))
			continue
		}
		p.verified = append(p.verified, newLikesImportReceipt(p.TargetDir, slot))
	}
	return nil
}

// finishRecent adds receipts and the optional analysis after the import is
// committed. ctx carries the reservation lock.
func (u RekordboxLikesImportUseCase) finishRecent(ctx context.Context, req RekordboxLikesImportRequest, paths likesImportPaths, plan RekordboxLikesImportPlan, result RekordboxLikesImportResult) (RekordboxLikesImportResult, error) {
	if !plan.recent {
		return result, nil
	}
	receipts := plan.Receipts()
	for _, row := range plan.Rows {
		// Both were checked against their files, during planning or by the
		// helper before it committed.
		if row.Outcome == sourceimport.OutcomeImport || row.Outcome == sourceimport.OutcomeRecover {
			receipts = append(receipts, newLikesImportReceipt(paths.target, plan.ledger.Find(row.SoundCloudID)))
		}
	}
	result.Receipts = receipts
	if !req.Analyse {
		return result, nil
	}
	analysed, err := u.analyseReceipts(ctx, req, paths, receipts, result.BackupPath)
	if result.BackupPath == "" {
		result.BackupPath, result.BackupPrune = analysed.BackupPath, analysed.BackupPrune
	}
	outcome := &LikesAnalysisOutcome{Status: LikesAnalysisComplete, Tracks: analysed.Tracks}
	if outcome.Tracks == nil {
		outcome.Tracks = []AnalysisTrackResult{}
	}
	for _, track := range outcome.Tracks {
		if track.Status != "analysed" && track.Status != "skipped" {
			outcome.Status = LikesAnalysisIncomplete
		}
	}
	if err != nil {
		outcome.Status, outcome.Error = LikesAnalysisFailed, err.Error()
		if errors.Is(err, errAnalysisStopped) {
			// Restoring the backup can remove the rows, so prove nothing.
			outcome.Status, result.Receipts = LikesAnalysisAborted, []LikesImportReceipt{}
		}
	}
	result.Analysis = outcome
	return result, nil
}

// analyseReceipts runs the ordinary scoped analysis on exactly these rows. It
// skips tracks that already have an analysis, so a repeated run only finishes
// what an earlier one left.
func (u RekordboxLikesImportUseCase) analyseReceipts(ctx context.Context, req RekordboxLikesImportRequest, paths likesImportPaths, receipts []LikesImportReceipt, backup string) (RekordboxAnalysisResult, error) {
	if len(receipts) == 0 {
		return RekordboxAnalysisResult{}, nil
	}
	use := u.Analysis
	if use.CheckClosed == nil {
		use.CheckClosed = u.CheckClosed
	}
	if use.CreateBackup == nil {
		use.CreateBackup = u.CreateBackup
	}
	if use.Now == nil {
		use.Now = u.Now
	}
	analysis := RekordboxAnalysisRequest{Config: req.Config, DBDir: paths.dbDir, BackupDir: paths.backupFolder, backupTaken: backup}
	rows := map[string]LikesImportReceipt{}
	for _, receipt := range receipts {
		rows[receipt.contentID] = receipt
		analysis.ContentIDs = append(analysis.ContentIDs, receipt.contentID)
	}
	planned, err := use.Plan(ctx, analysis)
	if err != nil {
		return planned, err
	}
	// A killed run can leave analysis files that the library does not mention.
	// Their folder is named by the random UUID this import gave the row, so they
	// can be replaced. Never do that when the library names an analysis.
	leftovers := true
	for _, track := range planned.Tracks {
		row, ok := rows[track.Content.ID]
		if !ok || row.uuid != track.Content.UUID || !sourceimport.SamePath(row.Path, track.Content.Path) {
			return RekordboxAnalysisResult{}, fmt.Errorf("Rekordbox track %s is not the imported row", track.Content.ID)
		}
		delete(rows, track.Content.ID)
		if track.Status == "ready" && (track.Content.AnalysisDataPath != "" || track.Content.Analysed != 0) {
			leftovers = false
		}
	}
	if len(rows) > 0 {
		return RekordboxAnalysisResult{}, errors.New("an imported track is missing from the collection")
	}
	analysis.Reanalyse = leftovers
	return use.Apply(ctx, analysis, planned)
}
