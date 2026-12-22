package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/fileops"
	"github.com/jaa/update-downloads/internal/rekordbox/bridge"
	"github.com/jaa/update-downloads/internal/rekordbox/playlistsync"
	"github.com/jaa/update-downloads/internal/rekordbox/sourceimport"
)

var errReservedReorder = errors.New("cannot reorder Date Added while approved Likes hold reserved dates; import them with udl rekordbox import-likes, or use new-only mode")

// RekordboxLikesImportBridge is separate from the ordinary import bridge, whose
// append-only guard has no exception.
type RekordboxLikesImportBridge interface {
	ReservedImportInspect(ctx context.Context, req bridge.SourceImportInspectRequest) (bridge.ReservedImportInspectResponse, error)
	ReservedImportApply(ctx context.Context, req bridge.ReservedImportApplyRequest) (bridge.SourceImportApplyResponse, error)
}

// RekordboxLikesImportUseCase imports approved SoundCloud Likes at Date Added
// values reserved for the whole batch before its first import. The source,
// folder and library all come from configuration.
type RekordboxLikesImportUseCase struct {
	RekordboxSourceImportUseCase
	LikesBridge RekordboxLikesImportBridge
	// Analysis analyses recent imports. Empty seams use the import's own.
	Analysis RekordboxAnalysisUseCase
}

type RekordboxLikesImportRequest struct {
	Config config.Config
	// ApprovalPath adds a frozen batch. Empty retries the batches already
	// reserved.
	ApprovalPath string
	// RecentManifestPath imports the batches and files of a recent manifest
	// instead. The run then acts on those batches only.
	RecentManifestPath string
	// Analyse also analyses the manifest's imported tracks that have no
	// analysis yet, including those left by an interrupted run.
	Analyse bool
}

type RekordboxLikesImportPlan struct {
	SourceID       string                    `json:"source_id"`
	TargetDir      string                    `json:"target_dir"`
	DBDir          string                    `json:"rekordbox_db_dir"`
	BackupDir      string                    `json:"backup_dir"`
	ApprovalDigest string                    `json:"approval,omitempty"`
	NewBatch       bool                      `json:"new_batch"`
	Rows           []sourceimport.SlotResult `json:"rows"`
	Warnings       []string                  `json:"warnings,omitempty"`

	recent   bool
	verified []LikesImportReceipt // already in the collection, file unchanged
	now      time.Time
	ledger   sourceimport.SlotLedger
	expected []sourceimport.CollectionRow
	windows  []sourceimport.SlotWindow
}

func (p RekordboxLikesImportPlan) Count(outcome string) int {
	n := 0
	for _, row := range p.Rows {
		if row.Outcome == outcome {
			n++
		}
	}
	return n
}

func (p RekordboxLikesImportPlan) HasChanges() bool {
	return p.NewBatch || p.Count(sourceimport.OutcomeImport)+p.Count(sourceimport.OutcomeRecover) > 0
}

type RekordboxLikesImportResult struct {
	Plan        RekordboxLikesImportPlan
	BackupPath  string
	BackupPrune *playlistsync.BackupPruneResult
	Imported    int
	// Receipts and Analysis are set for recent manifests only.
	Receipts []LikesImportReceipt
	Analysis *LikesAnalysisOutcome
}

type likesImportPaths struct {
	source                              config.Source
	url, target, state, ledger, library string
	dbDir, backupFolder                 string
}

func resolveLikesImport(cfg config.Config) (likesImportPaths, error) {
	var p likesImportPaths
	source, err := findImportSource(cfg, engine.LikesSourceID)
	if err != nil {
		return p, err
	}
	p.source = source
	if p.url, err = engine.LikesURL(source); err != nil {
		return p, err
	}
	if source.Sync.AppendOnly {
		return p, fmt.Errorf("source %q is append-only and cannot use reserved dates", source.ID)
	}
	if p.target, err = absoluteTarget(source); err != nil {
		return p, err
	}
	if p.state, err = config.ResolveStateFile(cfg.Defaults.StateDir, source.StateFile); err != nil {
		return p, err
	}
	if !filepath.IsAbs(p.state) {
		return p, errors.New("reserved dates need an absolute state_file or state_dir")
	}
	if p.state, err = canonicalFile(p.state); err != nil {
		return p, err
	}
	if within(p.target, p.state) {
		return p, errors.New("reserved dates need a state_file outside the music folder")
	}
	for _, other := range cfg.Sources {
		if !other.Sync.AppendOnly {
			continue
		}
		dir, err := absoluteTarget(other)
		if err != nil {
			return p, err
		}
		if within(p.target, dir) || within(dir, p.target) {
			return p, fmt.Errorf("source %q shares a folder with append-only source %q", source.ID, other.ID)
		}
		if within(dir, p.state) {
			return p, fmt.Errorf("state_file of source %q is inside append-only source %q", source.ID, other.ID)
		}
	}
	resolved, err := playlistsync.ResolveOptions(cfg, playlistsync.Options{})
	if err != nil {
		return p, err
	}
	if p.dbDir, err = config.ExpandPath(resolved.RekordboxDBDir); err != nil {
		return p, err
	}
	if p.dbDir, err = fileops.CanonicalDir(p.dbDir); err != nil {
		return p, err
	}
	if p.backupFolder, err = config.ExpandPath(resolved.BackupDir); err != nil {
		return p, err
	}
	p.ledger, p.library, err = reservationPath(p.state, p.dbDir)
	return p, err
}

// absoluteTarget refuses a relative folder. Its meaning depends on where udl
// runs, so an overlap check could miss it.
func absoluteTarget(source config.Source) (string, error) {
	dir, err := config.ExpandPath(source.TargetDir)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("reserved dates need an absolute target_dir for source %q", source.ID)
	}
	return fileops.CanonicalDir(dir)
}

// canonicalFile resolves links but keeps the final name, because the volume can
// report another name for a file that was hard-linked into place.
func canonicalFile(path string) (string, error) {
	path, err := fileops.ResolveRecordPath(path)
	if err != nil {
		return "", err
	}
	dir, err := fileops.CanonicalDir(filepath.Dir(path))
	return filepath.Join(dir, filepath.Base(path)), err
}

func within(root, path string) bool {
	// Reject aliases on case-insensitive volumes even when the last directory
	// does not exist yet.
	fold := cases.Fold()
	rel, err := filepath.Rel(norm.NFC.String(fold.String(root)), norm.NFC.String(fold.String(path)))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Plan previews the run. It writes nothing, and Rekordbox may be open.
func (u RekordboxLikesImportUseCase) Plan(ctx context.Context, req RekordboxLikesImportRequest) (RekordboxLikesImportPlan, error) {
	return u.planAt(ctx, req, u.now())
}

func (u RekordboxLikesImportUseCase) planAt(ctx context.Context, req RekordboxLikesImportRequest, now time.Time) (RekordboxLikesImportPlan, error) {
	paths, err := resolveLikesImport(req.Config)
	if err != nil {
		return RekordboxLikesImportPlan{}, err
	}
	if req.RecentManifestPath == "" && req.Analyse || req.RecentManifestPath != "" && req.ApprovalPath != "" {
		return RekordboxLikesImportPlan{}, errors.New("analysis needs a recent manifest, which cannot be combined with an approval")
	}
	plan := RekordboxLikesImportPlan{SourceID: paths.source.ID, TargetDir: paths.target, DBDir: paths.dbDir, BackupDir: paths.backupFolder, now: now, recent: req.RecentManifestPath != ""}
	ledger, err := sourceimport.ReadSlotLedger(paths.ledger, paths.library)
	if err != nil {
		return plan, err
	}
	var approval engine.LikesApproval
	var manifest engine.RecentManifest
	if plan.recent {
		if manifest, err = engine.ReadRecentManifest(req.RecentManifestPath); err != nil {
			return plan, err
		}
		if manifest.URL != paths.url {
			return plan, errors.New("recent manifest belongs to another source")
		}
	} else if req.ApprovalPath != "" {
		if approval, err = engine.ReadLikesApproval(req.ApprovalPath); err != nil {
			return plan, err
		}
		if approval.URL != paths.url {
			return plan, errors.New("Likes approval belongs to another source")
		}
		plan.ApprovalDigest = approval.Digest
	} else if ledger == nil || !slices.ContainsFunc(ledger.Batches, isApprovalBatch) {
		return plan, errors.New("no approved reserved dates for this library; provide --approval")
	}
	client, err := u.likesBridge(ctx, req.Config)
	if err != nil {
		return plan, err
	}
	inspect, err := client.ReservedImportInspect(ctx, bridge.SourceImportInspectRequest{DBDir: paths.dbDir, FolderPrefix: paths.target})
	if err != nil {
		return plan, err
	}
	collection := sourceimport.Collection{LibraryID: inspect.LibraryID, Taken: inspect.Taken, UUIDs: inspect.UUIDs}
	for _, row := range inspect.Contents {
		collection.Rows = append(collection.Rows, sourceimport.CollectionRow{ContentID: row.ID, UUID: row.UUID, Path: row.FolderPath, CreatedAt: row.CreatedAt, StockDate: row.StockDate})
	}
	if ledger == nil {
		library := approval.Library
		if plan.recent {
			library = manifest.Library
		}
		ledger = &sourceimport.SlotLedger{Version: 1, SourceID: paths.source.ID, URL: paths.url, Library: library, TargetDir: paths.target, DBDir: paths.library, LibraryID: collection.LibraryID}
	}
	if ledger.URL != paths.url || ledger.TargetDir != paths.target || ledger.LibraryID != collection.LibraryID {
		return plan, errors.New("reserved dates belong to another source, music folder or Rekordbox library")
	}
	var likes engine.VerifiedLikes
	inScope := isApprovalBatch
	batches := len(ledger.Batches)
	if plan.recent {
		likes = manifest.Likes()
		if err := ledger.ReserveRecent(manifest, collection, now, u.Location); err != nil {
			return plan, err
		}
		listed := map[string]bool{}
		for _, batch := range manifest.Batches {
			listed[batch.Digest(manifest.URL, manifest.Library)] = true
		}
		inScope = func(b sourceimport.SlotBatch) bool { return b.Recent != nil && listed[ledger.Digest(b)] }
		plan.Warnings = append(plan.Warnings, unlistedBatchWarnings(ledger, inScope)...)
	} else {
		if likes, err = engine.LoadVerifiedLikes(paths.state, ledger.URL, ledger.Library); err != nil {
			return plan, fmt.Errorf("read the worker's publication record: %w", err)
		}
		if req.ApprovalPath != "" {
			if err := ledger.Reserve(approval, collection, likes, now, u.Location); err != nil {
				return plan, err
			}
		}
	}
	plan.NewBatch = len(ledger.Batches) > batches
	if plan.NewBatch {
		known := map[string]bool{}
		for _, file := range likes.Files {
			known[filepath.Join(paths.target, file.Path)] = true
		}
		unknown := 0
		for _, row := range collection.Rows {
			if resolved, err := fileops.ResolveSymlinks(row.Path); err != nil || !known[resolved] {
				unknown++
			}
		}
		if unknown > 0 {
			plan.Warnings = append(plan.Warnings, fmt.Sprintf("%d existing tracks have no verified SoundCloud ID; reserved dates follow them, but their Likes order is unknown", unknown))
		}
	}
	checked, err := ledger.Evaluate(ctx, collection, likes, u.tagReader(), inScope)
	if err != nil {
		return plan, err
	}
	scope := map[string]bool{}
	for _, batch := range ledger.Batches {
		scope[ledger.Digest(batch)] = inScope(batch)
	}
	for _, row := range checked.Results {
		// Report a missing slot only for the selection in hand, and not when
		// an earlier batch this run also handles already reserved one.
		if row.Outcome == sourceimport.OutcomeNotReserved && (!plan.recent && row.Approval != plan.ApprovalDigest || scope[ledger.Owner(row.SoundCloudID)]) {
			continue
		}
		plan.Rows = append(plan.Rows, row)
	}
	plan.ledger, plan.expected, plan.windows = *ledger, checked.Expected, checked.Windows
	if plan.recent {
		return plan, plan.verifyImported(likes)
	}
	return plan, nil
}

// Apply repeats the plan under the reservation lock and stops if anything
// changed. The ledger is durable before the first collection write.
func (u RekordboxLikesImportUseCase) Apply(ctx context.Context, req RekordboxLikesImportRequest, plan RekordboxLikesImportPlan) (RekordboxLikesImportResult, error) {
	result := RekordboxLikesImportResult{Plan: plan}
	if !plan.HasChanges() && !plan.recent {
		return result, nil
	}
	paths, err := resolveLikesImport(req.Config)
	if err != nil {
		return result, err
	}
	locked, release, err := lockLedger(ctx, paths.ledger)
	if err != nil {
		return result, err
	}
	defer release()
	if plan.HasChanges() {
		if err := u.checkImportClosed(ctx, paths.dbDir, false); err != nil {
			return result, err
		}
	}
	current, err := u.planAt(ctx, req, plan.now)
	if err != nil {
		return result, err
	}
	before, err := json.Marshal(plan)
	if err != nil {
		return result, err
	}
	after, err := json.Marshal(current)
	if err != nil {
		return result, err
	}
	if !bytes.Equal(before, after) || plan.ledger.Sum() != current.ledger.Sum() {
		return result, errors.New("the collection, reserved dates or files changed since planning; run the import again")
	}
	if !current.HasChanges() {
		return u.finishRecent(locked, req, paths, current, result)
	}
	ledger := current.ledger
	apply := bridge.ReservedImportApplyRequest{DBDir: paths.dbDir, LibraryID: ledger.LibraryID, FolderPrefix: paths.target}
	for _, row := range current.expected {
		apply.Expected = append(apply.Expected, bridge.SourceImportContent{ID: row.ContentID, UUID: row.UUID, FolderPath: row.Path, CreatedAt: row.CreatedAt, StockDate: row.StockDate})
	}
	for _, window := range current.windows {
		apply.Windows = append(apply.Windows, bridge.ReservedImportWindow(window))
	}
	// Content IDs of the rows this run finds or writes, by SoundCloud ID.
	landed := map[string]string{}
	for _, row := range current.Rows {
		switch row.Outcome {
		case sourceimport.OutcomeRecover:
			landed[row.SoundCloudID] = row.ContentID
		case sourceimport.OutcomeImport:
			slot := ledger.Find(row.SoundCloudID)
			if err := slot.Bind(*row.File); err != nil {
				return result, err
			}
			apply.Rows = append(apply.Rows, bridge.ReservedImportRow{Key: row.SoundCloudID, UUID: slot.RowUUID, Path: row.Path, SHA256: row.File.SHA256, Size: row.File.Size, CreatedAt: row.CreatedAt, StockDate: row.StockDate, Tags: bridgeTags(row.Tags)})
		}
	}
	if err := checkLibraryLinks(paths.dbDir); err != nil {
		return result, err
	}
	if req.Analyse && len(apply.Rows) > 0 {
		// Find a broken analysis setup before anything is written.
		if err := (RekordboxSourceImportRequest{Config: req.Config}).validateAnalysisOptions(); err != nil {
			return result, err
		}
		if u.Analysis.RunAnalyser == nil {
			if _, err := resolveAnalyser(""); err != nil {
				return result, err
			}
		}
	}
	if err := ledger.Save(paths.ledger); err != nil {
		return result, fmt.Errorf("save reserved dates: %w", err)
	}
	current.ledger = ledger
	if len(apply.Rows) == 0 {
		return u.finishImport(locked, req, paths, current, result, landed)
	}
	client, err := u.likesBridge(ctx, req.Config)
	if err != nil {
		return result, err
	}
	if result.BackupPath, err = u.createBackup(ctx, paths.dbDir, paths.backupFolder, u.now()); err != nil {
		return result, err
	}
	if err := u.checkImportClosed(ctx, paths.dbDir, false); err != nil {
		return result, err
	}
	if err := checkLibraryLinks(paths.dbDir); err != nil {
		return result, err
	}
	resp, err := client.ReservedImportApply(locked, apply)
	if err != nil {
		return result, fmt.Errorf("apply reserved import: %w", err)
	}
	var sent bridge.SourceImportApplyRequest
	for _, row := range apply.Rows {
		sent.Rows = append(sent.Rows, bridge.SourceImportApplyRow{Key: row.Key, Path: row.Path, CreatedAt: row.CreatedAt, StockDate: row.StockDate})
	}
	if err := verifySourceImport(sent, resp); err != nil {
		return result, err
	}
	for i, row := range resp.Rows {
		if row.UUID != apply.Rows[i].UUID || row.ContentID == "" {
			return result, fmt.Errorf("post-apply verification failed: %s has another row identity", row.Path)
		}
	}
	result.Imported = len(resp.Rows)
	for _, row := range resp.Rows {
		landed[row.Key] = row.ContentID
	}
	if result, err = u.finishImport(locked, req, paths, current, result, landed); err != nil || !result.Analysis.keepsLibrary() {
		return result, err // Keep every older backup.
	}
	prune := playlistsync.PruneBackups(paths.backupFolder, paths.dbDir, result.BackupPath)
	result.BackupPrune = &prune
	return result, nil
}

// finishImport records the landed rows as imported, then finishes a recent run.
// With analysis the record waits: an aborted analysis can need the backup from
// before the import, which removes the rows. Their slots then stay reserved with
// their file and UUID, so the next run imports them again or recovers them.
func (u RekordboxLikesImportUseCase) finishImport(ctx context.Context, req RekordboxLikesImportRequest, paths likesImportPaths, plan RekordboxLikesImportPlan, result RekordboxLikesImportResult, landed map[string]string) (RekordboxLikesImportResult, error) {
	for id, contentID := range landed {
		slot := plan.ledger.Find(id)
		slot.State, slot.ContentID = sourceimport.SlotImported, contentID
	}
	save := func() error {
		if len(landed) == 0 {
			return nil
		}
		if err := plan.ledger.Save(paths.ledger); err != nil {
			return fmt.Errorf("import committed; the next run will recover its record: %w", err)
		}
		return nil
	}
	if !req.Analyse {
		if err := save(); err != nil {
			return result, err
		}
	}
	result, err := u.finishRecent(ctx, req, paths, plan, result)
	if err != nil || !req.Analyse || result.Analysis.Status == LikesAnalysisAborted {
		return result, err
	}
	if err := save(); err != nil {
		result.Receipts = nil // Nothing durable backs them yet.
		return result, err
	}
	return result, nil
}

// SetSkipped pauses or resumes one reserved Like. Its slot stays reserved
// either way and the collection is not opened.
func (u RekordboxLikesImportUseCase) SetSkipped(cfg config.Config, id string, skip, dryRun bool) error {
	paths, err := resolveLikesImport(cfg)
	if err != nil {
		return err
	}
	if !dryRun {
		_, release, err := lockLedger(context.Background(), paths.ledger)
		if err != nil {
			return err
		}
		defer release()
	}
	ledger, err := sourceimport.ReadSlotLedger(paths.ledger, paths.library)
	if err != nil {
		return err
	}
	if ledger != nil && (ledger.URL != paths.url || ledger.TargetDir != paths.target) {
		return errors.New("reserved dates belong to another source or music folder")
	}
	slot := ledger.Find(id)
	if slot == nil {
		return fmt.Errorf("SoundCloud Like %q has no reserved date", id)
	}
	from, to := sourceimport.SlotSkipped, sourceimport.SlotReserved
	if skip {
		from, to = to, from
	}
	if slot.State == to {
		return nil
	}
	if slot.State != from {
		return fmt.Errorf("SoundCloud Like %s is already %s", id, slot.State)
	}
	slot.State = to
	if dryRun {
		return nil
	}
	return ledger.Save(paths.ledger)
}

func (u RekordboxLikesImportUseCase) likesBridge(ctx context.Context, cfg config.Config) (RekordboxLikesImportBridge, error) {
	if u.LikesBridge != nil {
		return u.LikesBridge, nil
	}
	client, err := u.bridge(ctx, cfg, RekordboxSourceImportRequest{})
	if err != nil {
		return nil, err
	}
	likes, ok := client.(RekordboxLikesImportBridge)
	if !ok {
		return nil, errors.New("Rekordbox bridge does not support reserved dates")
	}
	return likes, nil
}

// lockLedger returns a context that hands the lock to the Rekordbox writer. If
// udl is killed, the lock lasts until that writer exits.
func lockLedger(ctx context.Context, path string) (context.Context, func(), error) {
	locked, release, busy, err := engine.LockSourceState(ctx, path)
	if busy {
		return ctx, nil, errors.New("another import is using this source's reserved dates")
	}
	return locked, release, err
}

// sourceReservations returns nil for every source except the Likes source.
func sourceReservations(source config.Source, statePath, dbDir string) (*sourceimport.SlotLedger, error) {
	if source.ID != engine.LikesSourceID || source.Type != config.SourceTypeSoundCloud {
		return nil, nil
	}
	path, dir, err := reservationPath(statePath, dbDir)
	if err != nil {
		return nil, err
	}
	return sourceimport.ReadSlotLedger(path, dir)
}

// reservationPath names the ledger by the folder that really holds master.db, so
// no alias of the state or library can hide a pending reservation.
func reservationPath(statePath, dbDir string) (string, string, error) {
	state, err := canonicalFile(statePath)
	if err != nil {
		return "", "", err
	}
	master, err := canonicalFile(filepath.Join(dbDir, "master.db"))
	library := filepath.Dir(master)
	return sourceimport.SlotLedgerPath(state, library), library, err
}

// lockReservations keeps an ordinary Likes import and a reserved one apart, and
// checks that no slot was reserved after the ordinary plan was made.
func lockReservations(ctx context.Context, cfg config.Config, plan sourceimport.Plan) (context.Context, func(), error) {
	if plan.SourceID != engine.LikesSourceID || plan.SourceType != string(config.SourceTypeSoundCloud) {
		return ctx, func() {}, nil
	}
	source, err := findImportSource(cfg, plan.SourceID)
	if err != nil {
		return ctx, nil, err
	}
	statePath, err := config.ResolveStateFile(cfg.Defaults.StateDir, source.StateFile)
	if err != nil {
		return ctx, nil, err
	}
	path, _, err := reservationPath(statePath, plan.DBDir)
	if err != nil {
		return ctx, nil, err
	}
	locked, release, err := lockLedger(ctx, path)
	if err != nil {
		return ctx, nil, err
	}
	err = func() error {
		ledger, err := sourceReservations(source, statePath, plan.DBDir)
		if err != nil {
			return err
		}
		held := ledger.Held()
		if !plan.AppendOnly && len(held) > 0 {
			return errReservedReorder
		}
		for _, row := range plan.Rows {
			if row.Status != sourceimport.StatusImport {
				continue
			}
			created, err := sourceimport.ParseTimestamp(row.NewCreatedAt)
			if err != nil {
				return err
			}
			if held[row.ID] || plan.AppendOnly && !created.After(ledger.Newest()) {
				return errors.New("Likes dates were reserved since planning; run the import again")
			}
		}
		return nil
	}()
	if err != nil {
		release()
		return ctx, nil, err
	}
	return locked, release, nil
}
