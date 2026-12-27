package recentlikes

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/fileops"
	"golang.org/x/text/unicode/norm"
)

const (
	batchDirName        = "batch"
	selectionsDirName   = "selections"
	committedDirName    = "committed"
	transfersDirName    = "transfers"
	pendingIntentName   = "pending.json"
	pendingTempName     = "pending.tmp"
	recoveryTitlePrefix = "Finish interrupted save · "
	batchSchemaVersion  = 1
	maxFilenameBytes    = 200
)

// commitCrashHook, when non-nil in tests, interrupts a commit at a named step
// so crash recovery can be verified deterministically.
var commitCrashHook func(step string) error

type batchPaths struct {
	holdingDir      string
	priorHoldingDir string
	libraryRoot     string
	stateFile       string
	archiveFile     string
	batchDir        string
	selectionsDir   string
	committedDir    string
	pendingPath     string
	pendingTmpPath  string
}

type claimRecord struct {
	Version      int       `json:"version"`
	SourceID     string    `json:"sourceId"`
	SoundCloudID string    `json:"soundcloudId"`
	Revision     string    `json:"revision"`
	ClaimedAt    time.Time `json:"claimedAt"`
	TransferMode string    `json:"transferMode,omitempty"`
}

type verifiedHolding struct {
	dir       string
	id        string
	audioName string
	audioPath string
	audioInfo os.FileInfo
	ext       string
	sha256    string
	size      int64
}

type frozenBatch struct {
	Version         int         `json:"version"`
	SourceID        string      `json:"sourceId"`
	ProfileURL      string      `json:"profileUrl"`
	UserID          string      `json:"userId"`
	CutoffTrackID   string      `json:"cutoffTrackId"`
	HoldingDir      string      `json:"holdingDir"`
	TransferMode    string      `json:"transferMode"`
	PriorHoldingDir string      `json:"priorHoldingDir,omitempty"`
	Revision        string      `json:"revision"`
	LibraryRoot     string      `json:"libraryRoot"`
	StateFile       string      `json:"stateFile"`
	ArchiveFile     string      `json:"archiveFile"`
	ApprovalFiles   []string    `json:"approvalFiles,omitempty"`
	PreparedAt      time.Time   `json:"preparedAt"`
	Selected        []frozenRow `json:"selected"`
	Window          []string    `json:"window,omitempty"`
}

type frozenBatchRef struct {
	fileName string
	sha256   string
	batch    frozenBatch
}

type frozenRow struct {
	Position int    `json:"position"`
	ID       string `json:"soundcloudId"`
	Title    string `json:"title"`
	Artist   string `json:"artist"`
	Duration int64  `json:"durationMs"`
}

type commitIntent struct {
	Version          int       `json:"version"`
	SourceID         string    `json:"sourceId"`
	SelectionFile    string    `json:"selectionFile"`
	SelectionSHA256  string    `json:"selectionSha256"`
	BatchRevision    string    `json:"batchRevision"`
	SelectedPosition int       `json:"selectedPosition"`
	SoundCloudID     string    `json:"soundcloudId"`
	Title            string    `json:"title"`
	Artist           string    `json:"artist"`
	DurationMS       int64     `json:"durationMs"`
	SourceDir        string    `json:"sourceDir"`
	SourceFile       string    `json:"sourceFile"`
	LibraryRoot      string    `json:"libraryRoot"`
	RelativePath     string    `json:"relativePath"`
	TempName         string    `json:"tempName"`
	StateFile        string    `json:"stateFile"`
	StateTempName    string    `json:"stateTempName"`
	ArchiveFile      string    `json:"archiveFile"`
	ArchiveTempName  string    `json:"archiveTempName"`
	SHA256           string    `json:"sha256"`
	Size             int64     `json:"size"`
	CreatedAt        time.Time `json:"createdAt"`
}

type pendingBatchRecovery struct {
	paths         batchPaths
	intent        commitIntent
	intentSHA256  string
	frozen        frozenBatch
	src           verifiedHolding
	state         intentLiveState
	hasPendingTmp bool
	revision      string
}

func (r *pendingBatchRecovery) discoveryRow() row {
	return row{
		Type:     "row",
		Source:   engine.LikesSourceID,
		ID:       r.intent.SoundCloudID,
		Position: 1,
		Title:    recoveryTitlePrefix + r.intent.Title,
		Artist:   r.intent.Artist,
		Duration: r.intent.DurationMS,
		Status:   "new",
	}
}

func (r *pendingBatchRecovery) publishedResult() result {
	return result{
		Source: engine.LikesSourceID,
		Tracks: []saved{{
			ID:          r.intent.SoundCloudID,
			Position:    1,
			Title:       r.intent.Title,
			Artist:      r.intent.Artist,
			Outcome:     "new",
			Publication: "published",
			Playback:    "unavailable",
			SHA256:      r.intent.SHA256,
		}},
	}
}

func (r *pendingBatchRecovery) matchesApproval(revision string, ids []string) bool {
	return revision == r.revision && len(ids) == 1 && ids[0] == r.intent.SoundCloudID
}

type committedRecord struct {
	Version      int       `json:"version"`
	SourceID     string    `json:"sourceId"`
	SoundCloudID string    `json:"soundcloudId"`
	SourceDir    string    `json:"sourceDir"`
	LibraryRoot  string    `json:"libraryRoot"`
	RelativePath string    `json:"relativePath"`
	StateFile    string    `json:"stateFile"`
	ArchiveFile  string    `json:"archiveFile"`
	SHA256       string    `json:"sha256"`
	Size         int64     `json:"size"`
	CommittedAt  time.Time `json:"committedAt"`
}

func validateBatchConfig(cfg settings) (batchPaths, error) {
	var p batchPaths
	if _, err := effectiveMaxPages(cfg); err != nil {
		return p, err
	}
	if !cfg.Batch {
		return p, errors.New("batch publication is not enabled")
	}
	priorDir := cfg.PriorHoldingDir
	h := cfg.History
	switch {
	case cfg.Version != configVersion:
		return p, fmt.Errorf("version must be %d", configVersion)
	case !profilePattern.MatchString(cfg.ProfileURL):
		return p, errors.New("profileUrl must be https://soundcloud.com/<name>")
	case !idPattern.MatchString(cfg.UserID) || !idPattern.MatchString(cfg.CutoffTrackID):
		return p, errors.New("userId and cutoffTrackId must be numeric provider IDs in quotes")
	case cfg.TransferMode != transferSCDL:
		return p, fmt.Errorf("batch publication requires transferMode %q", transferSCDL)
	case len(h.LibraryRoots) != 1:
		return p, errors.New("batch publication requires exactly one history.libraryRoots entry")
	case !strings.HasSuffix(h.StateFile, ".scdl"):
		return p, errors.New("batch publication requires history.stateFile ending in .scdl")
	case h.ArchiveFile == "":
		return p, errors.New("batch publication requires history.archiveFile")
	case h.VerifiedRecord == nil:
		return p, errors.New("history.verifiedRecord is required")
	case *h.VerifiedRecord:
		return p, errors.New("batch publication does not support history.verifiedRecord")
	}
	if err := canonicalDir(cfg.HoldingDir); err != nil {
		return p, fmt.Errorf("holdingDir: %w", err)
	}
	holdingInfo, err := os.Lstat(cfg.HoldingDir)
	if err != nil || !private(holdingInfo) {
		return p, errors.New("holdingDir must be accessible by its owner only (chmod 700)")
	}
	libRoot := h.LibraryRoots[0]
	if err := canonicalDir(libRoot); err != nil {
		return p, fmt.Errorf("libraryRoot: %w", err)
	}
	stateDir, archiveDir := filepath.Dir(h.StateFile), filepath.Dir(h.ArchiveFile)
	for _, dir := range []string{stateDir, archiveDir} {
		if err := canonicalDir(dir); err != nil {
			return p, fmt.Errorf("history directory: %w", err)
		}
		if within(libRoot, dir) || within(dir, libRoot) {
			return p, errors.New("history.stateFile and history.archiveFile must be separate from the library")
		}
	}
	if fileops.ComparisonKey(filepath.Clean(h.StateFile)) == fileops.ComparisonKey(filepath.Clean(h.ArchiveFile)) {
		return p, errors.New("history.stateFile and history.archiveFile must be separate files")
	}
	if err := checkNoBatchVerifiedRecord(h.StateFile); err != nil {
		return p, err
	}
	separate := []string{libRoot, stateDir, archiveDir}
	for _, file := range h.ApprovalFiles {
		if file != "" {
			separate = append(separate, filepath.Dir(file))
		}
	}
	for _, dir := range separate {
		if within(dir, cfg.HoldingDir) || within(cfg.HoldingDir, dir) {
			return p, errors.New("holdingDir must be separate from the library and every history folder")
		}
	}
	if priorDir != "" {
		if err := canonicalDir(priorDir); err != nil {
			return p, fmt.Errorf("priorHoldingDir: %w", err)
		}
		priorInfo, err := os.Lstat(priorDir)
		if err != nil || !private(priorInfo) {
			return p, errors.New("priorHoldingDir must be accessible by its owner only (chmod 700)")
		}
		for _, dir := range append([]string{cfg.HoldingDir}, separate...) {
			if within(dir, priorDir) || within(priorDir, dir) {
				return p, errors.New("priorHoldingDir must be separate from holdingDir, the library and every history folder")
			}
		}
	}

	batchDir := filepath.Join(cfg.HoldingDir, batchDirName)
	return batchPaths{
		holdingDir:      cfg.HoldingDir,
		priorHoldingDir: priorDir,
		libraryRoot:     libRoot,
		stateFile:       h.StateFile,
		archiveFile:     h.ArchiveFile,
		batchDir:        batchDir,
		selectionsDir:   filepath.Join(batchDir, selectionsDirName),
		committedDir:    filepath.Join(batchDir, committedDirName),
		pendingPath:     filepath.Join(batchDir, pendingIntentName),
		pendingTmpPath:  filepath.Join(batchDir, pendingTempName),
	}, nil
}

// checkNoBatchVerifiedRecord refuses batch operations whenever a paired
// <stateFile>.verified.json path exists on disk (including symlinks, dangling
// symlinks, directories, or case/Unicode aliases).
func checkNoBatchVerifiedRecord(stateFile string) error {
	verifiedPath := stateFile + ".verified.json"
	if _, err := os.Lstat(verifiedPath); err == nil {
		return fmt.Errorf("batch mode refuses sources with a paired verified record %q", verifiedPath)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("check paired verified record %q: %w", verifiedPath, err)
	}
	entries, err := os.ReadDir(filepath.Dir(stateFile))
	if err != nil {
		return err
	}
	wantKey := fileops.ComparisonKey(filepath.Base(verifiedPath))
	for _, e := range entries {
		if fileops.ComparisonKey(e.Name()) == wantKey {
			return fmt.Errorf("batch mode refuses sources with a paired verified record %q", filepath.Join(filepath.Dir(stateFile), e.Name()))
		}
	}
	return nil
}

// batchInspectPending strictly read-only inspects holdingDir/batch for an
// unresolved publication transaction. It never modifies the library, history,
// or holding directory. When a verified pending intent exists, it returns the
// recovery handle with its deterministic recovery-only revision. When no
// pending intent exists (including harmless unlinked temporary preparation
// debris), it returns (nil, nil). Any conflict or tampering fails closed.
func batchInspectPending(ctx context.Context, cfg settings) (*pendingBatchRecovery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := validateBatchConfig(cfg)
	if err != nil {
		return nil, err
	}
	hasPending, hasPendingTmp, err := inspectBatchDir(p)
	if err != nil {
		return nil, err
	}
	if !hasPending && !hasPendingTmp {
		return nil, nil
	}
	if !hasPending && hasPendingTmp {
		if err := checkPendingTempDebris(p); err != nil {
			return nil, fmt.Errorf("pending batch preparation conflict: %w", err)
		}
		return nil, nil
	}
	if hasPendingTmp {
		if err := checkPendingTempAlongsideIntent(p); err != nil {
			return nil, fmt.Errorf("pending batch preparation conflict: %w", err)
		}
	}

	intent, intentSHA256, err := readCommitIntentWithHash(p)
	if err != nil {
		return nil, err
	}
	frozen, _, err := verifyIntentFrozenBatch(cfg, p, intent)
	if err != nil {
		return nil, fmt.Errorf("pending publication approval for track %s is invalid: %w", intent.SoundCloudID, err)
	}
	src, err := validateHoldingDir(ctx, p, intent.SourceDir, intent.SoundCloudID, time.Duration(intent.DurationMS)*time.Millisecond, true)
	if err != nil {
		return nil, fmt.Errorf("pending publication source for track %s is inconsistent: %w", intent.SoundCloudID, err)
	}
	if src.audioName != intent.SourceFile || src.sha256 != intent.SHA256 || src.size != intent.Size {
		return nil, fmt.Errorf("pending publication source for track %s differs from recorded intent", intent.SoundCloudID)
	}

	state, err := inspectIntentLiveState(p, intent, src)
	if err != nil {
		return nil, fmt.Errorf("pending batch publication for track %s (%s) has a conflict: %w", intent.SoundCloudID, intent.RelativePath, err)
	}
	if err := checkPendingCommittedReceipt(p, intent, state); err != nil {
		return nil, fmt.Errorf("pending batch publication for track %s (%s) has a conflict: %w", intent.SoundCloudID, intent.RelativePath, err)
	}

	rev, err := batchRecoveryRevision(cfg, intent, intentSHA256)
	if err != nil {
		return nil, err
	}
	return &pendingBatchRecovery{
		paths:         p,
		intent:        intent,
		intentSHA256:  intentSHA256,
		frozen:        frozen,
		src:           src,
		state:         state,
		hasPendingTmp: hasPendingTmp,
		revision:      rev,
	}, nil
}

// batchCompletePending finishes a verified pending publication transaction
// only when presented with its exact recovery-only revision and single track
// ID. Any unrelated, stale, or multi-track approval fails closed without
// modifying live or holding state.
func batchCompletePending(ctx context.Context, cfg settings, revision string, ids []string) (result, error) {
	pending, err := batchInspectPending(ctx, cfg)
	if err != nil {
		return result{}, err
	}
	if pending == nil {
		return result{}, errors.New("no pending batch publication to recover")
	}
	if !pending.matchesApproval(revision, ids) {
		return result{}, fmt.Errorf("pending interrupted save for SoundCloud track %s requires its exact recovery approval: %w", pending.intent.SoundCloudID, engine.ErrDiscoveryChanged)
	}
	if err := finishPendingBatch(ctx, pending); err != nil {
		return result{}, err
	}
	return pending.publishedResult(), nil
}

func finishPendingBatch(ctx context.Context, pending *pendingBatchRecovery) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkNoBatchVerifiedRecord(pending.paths.stateFile); err != nil {
		return err
	}
	if pending.hasPendingTmp {
		if err := cleanPendingTemp(pending.paths); err != nil {
			return err
		}
	}
	return completeCommitIntent(ctx, pending.paths, pending.intent, pending.src, pending.state)
}

func batchRecoveryRevision(cfg settings, intent commitIntent, intentSHA256 string) (string, error) {
	data, err := json.Marshal(struct {
		Kind            string   `json:"kind"`
		Config          settings `json:"config"`
		IntentSHA256    string   `json:"intentSha256"`
		SelectionFile   string   `json:"selectionFile"`
		SelectionSHA256 string   `json:"selectionSha256"`
		BatchRevision   string   `json:"batchRevision"`
		TrackID         string   `json:"soundcloudId"`
		Position        int      `json:"selectedPosition"`
		Title           string   `json:"title"`
		Artist          string   `json:"artist"`
		DurationMS      int64    `json:"durationMs"`
		RelativePath    string   `json:"relativePath"`
		AudioSHA256     string   `json:"audioSha256"`
		AudioSize       int64    `json:"audioSize"`
	}{
		Kind:            "udl-recent-likes:batch-recovery:v1",
		Config:          cfg,
		IntentSHA256:    intentSHA256,
		SelectionFile:   intent.SelectionFile,
		SelectionSHA256: intent.SelectionSHA256,
		BatchRevision:   intent.BatchRevision,
		TrackID:         intent.SoundCloudID,
		Position:        intent.SelectedPosition,
		Title:           intent.Title,
		Artist:          intent.Artist,
		DurationMS:      intent.DurationMS,
		RelativePath:    intent.RelativePath,
		AudioSHA256:     intent.SHA256,
		AudioSize:       intent.Size,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// batchPrepare durably freezes the approved track positions, IDs and revision
// privately under holdingDir before any transfer starts, preserving failed
// slots without touching global verified or order files.
func batchPrepare(cfg settings, revision string, selected []row) (frozenBatchRef, error) {
	return prepareWindow(cfg, revision, selected, nil)
}

func prepareWindow(cfg settings, revision string, selected []row, window []string) (frozenBatchRef, error) {
	var ref frozenBatchRef
	p, err := validateBatchConfig(cfg)
	if err != nil {
		return ref, err
	}
	if !revisionPattern.MatchString(revision) {
		return ref, errors.New("batch selection requires a valid revision")
	}
	if len(selected) == 0 {
		return ref, errors.New("batch selection must include at least one track")
	}

	frozen := make([]frozenRow, 0, len(selected))
	seen := make(map[string]bool, len(selected))
	prevPos := 0
	for _, r := range selected {
		if r.Type != "" && r.Type != "row" {
			return ref, fmt.Errorf("unexpected row type %q in batch selection", r.Type)
		}
		if r.Source != "" && r.Source != engine.LikesSourceID {
			return ref, fmt.Errorf("unexpected source %q in batch selection", r.Source)
		}
		if !idPattern.MatchString(r.ID) {
			return ref, fmt.Errorf("invalid track ID %q in batch selection", r.ID)
		}
		if r.Position <= 0 || r.Position <= prevPos {
			return ref, errors.New("selected tracks must be in strictly increasing source order")
		}
		if seen[r.ID] {
			return ref, fmt.Errorf("duplicate track ID %s in batch selection", r.ID)
		}
		if r.Status != "new" {
			return ref, fmt.Errorf("selected track %s is not eligible (status %q)", r.ID, r.Status)
		}
		if r.Duration < 0 {
			return ref, fmt.Errorf("selected track %s has invalid duration", r.ID)
		}
		seen[r.ID] = true
		prevPos = r.Position
		frozen = append(frozen, frozenRow{
			Position: r.Position,
			ID:       r.ID,
			Title:    r.Title,
			Artist:   r.Artist,
			Duration: r.Duration,
		})
	}

	hasPending, hasPendingTmp, err := inspectBatchDir(p)
	if err != nil {
		return ref, err
	}
	if hasPending {
		return ref, errors.New("cannot prepare a new batch while a pending publication transaction is unresolved")
	}
	if hasPendingTmp {
		if err := checkPendingTempDebris(p); err != nil {
			return ref, fmt.Errorf("pending batch preparation conflict: %w", err)
		}
		if err := removeAndSyncDir(p.pendingTmpPath); err != nil {
			return ref, fmt.Errorf("clean interrupted batch commit preparation: %w", err)
		}
	}

	if err := ensurePrivateDir(p.batchDir); err != nil {
		return ref, err
	}
	if err := ensurePrivateDir(p.selectionsDir); err != nil {
		return ref, err
	}

	selDigest, err := windowDigest(revision, frozen, window)
	if err != nil {
		return ref, err
	}
	fileName := revision + "-" + selDigest[:16] + ".json"
	path := filepath.Join(p.selectionsDir, fileName)
	record := frozenBatch{
		Version:         batchSchemaVersion,
		SourceID:        engine.LikesSourceID,
		ProfileURL:      cfg.ProfileURL,
		UserID:          cfg.UserID,
		CutoffTrackID:   cfg.CutoffTrackID,
		HoldingDir:      p.holdingDir,
		TransferMode:    cfg.TransferMode,
		PriorHoldingDir: p.priorHoldingDir,
		Revision:        revision,
		LibraryRoot:     p.libraryRoot,
		StateFile:       p.stateFile,
		ArchiveFile:     p.archiveFile,
		ApprovalFiles:   slices.Clone(cfg.History.ApprovalFiles),
		PreparedAt:      time.Now().UTC(),
		Selected:        frozen,
		Window:          slices.Clone(window),
	}

	if _, err := os.Lstat(path); err == nil {
		existing, gotHash, err := readFrozenBatchWithHash(path)
		if err != nil {
			return ref, fmt.Errorf("existing frozen batch selection is unreadable: %w", err)
		}
		if !sameFrozenBatch(existing, record) {
			return ref, errors.New("conflicting frozen batch selection already exists for this revision")
		}
		return frozenBatchRef{fileName: fileName, sha256: gotHash, batch: existing}, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return ref, err
	}

	data, err := json.Marshal(record)
	if err != nil {
		return ref, err
	}
	if err := fileops.CreateDurable(path, data); err != nil {
		return ref, fmt.Errorf("freeze batch selection: %w", err)
	}
	sum := sha256.Sum256(data)
	return frozenBatchRef{fileName: fileName, sha256: hex.EncodeToString(sum[:]), batch: record}, nil
}

// batchPrior validates an optional configured prior single-track holding
// directory. It returns that directory when its verified track matches t, an
// empty string when it holds another verified track or is unset, and an error
// whenever a configured prior holding directory is incomplete or inconsistent.
func batchPrior(ctx context.Context, cfg settings, t track) (dir string, err error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	p, err := validateBatchConfig(cfg)
	if err != nil {
		return "", err
	}
	if err := t.check(); err != nil {
		return "", err
	}
	if p.priorHoldingDir == "" {
		return "", nil
	}

	// Validate the prior holding directory unconditionally so an inconsistent
	// previous success can never silently fall through to a fresh transfer.
	vh, err := validateHoldingDir(ctx, p, p.priorHoldingDir, "", 0, false)
	if err != nil {
		return "", fmt.Errorf("prior holding directory: %w", err)
	}
	if vh.id != t.id() {
		return "", nil
	}
	if t.Duration <= 0 {
		return "", errors.New("track duration must be positive")
	}
	ext, err := verifyAudio(ctx, vh.audioPath, time.Duration(t.Duration)*time.Millisecond)
	if err != nil {
		return "", fmt.Errorf("prior holding directory audio verification: %w", err)
	}
	if ext != vh.ext {
		return "", fmt.Errorf("prior holding directory audio format %s does not match file extension %s", ext, vh.ext)
	}
	return p.priorHoldingDir, nil
}

// batchCommit verifies a completed private one-track holding directory,
// publishes a fresh independent copy into the single library root, and durably
// appends missing exact records to the .scdl state and archive files. Each
// commit intent is bound to the exact durable frozen batch selection.
func batchCommit(ctx context.Context, cfg settings, selRef frozenBatchRef, t track, dir, expectedSHA string) (digest string, err error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	p, err := validateBatchConfig(cfg)
	if err != nil {
		return "", err
	}
	if err := t.check(); err != nil {
		return "", err
	}
	if t.Duration <= 0 {
		return "", errors.New("track duration must be positive")
	}

	hasPending, hasPendingTmp, err := inspectBatchDir(p)
	if err != nil {
		return "", err
	}
	if hasPending || hasPendingTmp {
		return "", errors.New("cannot commit while a pending publication transaction is unresolved; recover first")
	}

	frozen, selectedRow, err := verifySelectionRefForTrack(cfg, p, selRef, t)
	if err != nil {
		return "", err
	}

	src, err := validateHoldingDir(ctx, p, dir, t.id(), time.Duration(t.Duration)*time.Millisecond, true)
	if err != nil {
		return "", err
	}

	if src.sha256 != expectedSHA {
		return "", engine.ErrDiscoveryChanged
	}

	// Idempotent path when this exact track was already committed by a prior
	// batchCommit call and every live record still matches unmodified.
	committedPath := filepath.Join(p.committedDir, t.id()+".json")
	if _, err := os.Lstat(committedPath); err == nil {
		rec, err := readCommittedRecord(committedPath)
		if err != nil {
			return "", fmt.Errorf("committed record for track %s: %w", t.id(), err)
		}
		if err := verifyCommittedMatch(p, rec, src); err != nil {
			return "", err
		}
		return rec.SHA256, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	// Fresh commit: refuse any pre-existing history or library match rather
	// than adopting or overwriting existing media or records.
	hist, err := loadHistory(cfg)
	if err != nil {
		return "", err
	}
	if hist.ids[t.id()] {
		return "", fmt.Errorf("SoundCloud track %s already exists in download history", t.id())
	}
	if hist.hasFile(t) {
		return "", fmt.Errorf("a matching file for SoundCloud track %s already exists in the library", t.id())
	}

	rel, err := publishedFilename(t, src.ext)
	if err != nil {
		return "", err
	}
	if err := guardFreshDestination(p, t.id(), rel); err != nil {
		return "", err
	}

	nonce, err := randomHex(12)
	if err != nil {
		return "", err
	}
	intent := commitIntent{
		Version:          batchSchemaVersion,
		SourceID:         engine.LikesSourceID,
		SelectionFile:    selRef.fileName,
		SelectionSHA256:  selRef.sha256,
		BatchRevision:    frozen.Revision,
		SelectedPosition: selectedRow.Position,
		SoundCloudID:     t.id(),
		Title:            selectedRow.Title,
		Artist:           selectedRow.Artist,
		DurationMS:       selectedRow.Duration,
		SourceDir:        src.dir,
		SourceFile:       src.audioName,
		LibraryRoot:      p.libraryRoot,
		RelativePath:     rel,
		TempName:         fmt.Sprintf(".udl-like-pub-%s-%s.tmp", t.id(), nonce),
		StateFile:        p.stateFile,
		StateTempName:    fmt.Sprintf(".udl-like-state-%s-%s.tmp", t.id(), nonce),
		ArchiveFile:      p.archiveFile,
		ArchiveTempName:  fmt.Sprintf(".udl-like-archive-%s-%s.tmp", t.id(), nonce),
		SHA256:           src.sha256,
		Size:             src.size,
		CreatedAt:        time.Now().UTC(),
	}

	if err := ensurePrivateDir(p.batchDir); err != nil {
		return "", err
	}
	if err := ensurePrivateDir(p.committedDir); err != nil {
		return "", err
	}
	if err := writePendingIntent(p, intent); err != nil {
		return "", err
	}
	if err := maybeInterrupt("after_intent"); err != nil {
		return "", err
	}

	state, err := inspectIntentLiveState(p, intent, src)
	if err != nil {
		return "", err
	}
	if err := completeCommitIntent(ctx, p, intent, src, state); err != nil {
		return "", err
	}
	return intent.SHA256, nil
}

type intentLiveState struct {
	destPresent    bool
	destInfo       os.FileInfo
	tmpPresent     bool
	tmpInfo        os.FileInfo
	statePresent   bool
	stateData      []byte
	stateInfo      os.FileInfo
	archivePresent bool
	archiveData    []byte
	archiveInfo    os.FileInfo
}

func inspectIntentLiveState(p batchPaths, intent commitIntent, src verifiedHolding) (intentLiveState, error) {
	var st intentLiveState

	if err := checkNoBatchVerifiedRecord(p.stateFile); err != nil {
		return st, err
	}

	// Verify library root has no unfinished downloads or out-of-root symlinks
	// and no duplicate track ID in another file.
	if err := guardLibraryForIntent(p.libraryRoot, intent.SoundCloudID, intent.RelativePath, intent.TempName); err != nil {
		return st, err
	}

	destPresent, destInfo, err := inspectPublishedFile(p.libraryRoot, intent.RelativePath, intent.SHA256, intent.Size, src.audioInfo)
	if err != nil {
		return st, err
	}
	st.destPresent, st.destInfo = destPresent, destInfo

	tmpPath := filepath.Join(p.libraryRoot, intent.TempName)
	if info, err := os.Lstat(tmpPath); err == nil {
		if !info.Mode().IsRegular() {
			return st, fmt.Errorf("publication temp path %q is not a regular file", intent.TempName)
		}
		if os.SameFile(src.audioInfo, info) {
			return st, errors.New("publication temp path is hard-linked to holding source")
		}
		st.tmpPresent, st.tmpInfo = true, info
	} else if !errors.Is(err, fs.ErrNotExist) {
		return st, err
	}

	// Cross-check dest and tmp link invariants.
	if st.destPresent && st.tmpPresent {
		if !os.SameFile(st.tmpInfo, st.destInfo) {
			return st, errors.New("published destination and temp file refer to different files")
		}
	} else if !st.destPresent && st.tmpPresent {
		if n, ok := fileLinkCount(st.tmpInfo); ok && n != 1 {
			return st, errors.New("publication temp file has unexpected hard links")
		}
	} else if st.destPresent && !st.tmpPresent {
		if n, ok := fileLinkCount(st.destInfo); ok && n != 1 {
			return st, errors.New("published library file has unexpected hard links")
		}
	}

	// Inspect .scdl state file.
	statePresent, stateData, stateInfo, err := inspectStateFile(p.stateFile, p.libraryRoot, intent.SoundCloudID, intent.RelativePath)
	if err != nil {
		return st, err
	}
	st.statePresent, st.stateData, st.stateInfo = statePresent, stateData, stateInfo

	// Inspect archive file.
	archivePresent, archiveData, archiveInfo, err := inspectArchiveFile(p.archiveFile, intent.SoundCloudID)
	if err != nil {
		return st, err
	}
	if os.SameFile(stateInfo, archiveInfo) {
		return st, errors.New("history.stateFile and history.archiveFile refer to the same file")
	}
	st.archivePresent, st.archiveData, st.archiveInfo = archivePresent, archiveData, archiveInfo

	// Enforce monotonic commit order: dest -> state -> archive.
	if !st.destPresent && (st.statePresent || st.archivePresent) {
		return st, errors.New("history records track before published library file exists")
	}
	if !st.statePresent && st.archivePresent {
		return st, errors.New("archive records track before .scdl state does")
	}
	return st, nil
}

func completeCommitIntent(ctx context.Context, p batchPaths, intent commitIntent, src verifiedHolding, st intentLiveState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	destPath := filepath.Join(p.libraryRoot, intent.RelativePath)
	tmpPath := filepath.Join(p.libraryRoot, intent.TempName)

	// Step 1: Publish a fresh independent copy to destPath if not yet present.
	if !st.destPresent {
		if st.tmpPresent {
			if err := removeAndSyncDir(tmpPath); err != nil {
				return fmt.Errorf("remove interrupted publication temp file: %w", err)
			}
		}
		if err := copyFreshToTemp(ctx, src.audioPath, tmpPath, intent.SHA256, intent.Size); err != nil {
			return err
		}
		if err := maybeInterrupt("after_tmp_write"); err != nil {
			return err
		}
		if err := os.Link(tmpPath, destPath); err != nil {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("publish library file without overwrite: %w", err)
		}
		if err := syncDir(p.libraryRoot); err != nil {
			return err
		}
		if err := maybeInterrupt("after_link_dest"); err != nil {
			return err
		}
		if err := removeAndSyncDir(tmpPath); err != nil {
			return fmt.Errorf("remove publication temp file: %w", err)
		}
	} else if st.tmpPresent {
		if err := removeAndSyncDir(tmpPath); err != nil {
			return fmt.Errorf("remove leftover publication temp file: %w", err)
		}
	}

	// Re-verify published file is durable, independent, exact spelling and digest.
	if err := fileops.SyncExisting(destPath); err != nil {
		return err
	}
	present, destInfo, err := inspectPublishedFile(p.libraryRoot, intent.RelativePath, intent.SHA256, intent.Size, src.audioInfo)
	if err != nil || !present {
		return fmt.Errorf("verify published library file: %w", err)
	}
	if n, ok := fileLinkCount(destInfo); ok && n != 1 {
		return errors.New("published library file has unexpected hard links")
	}
	if err := maybeInterrupt("after_publish_file"); err != nil {
		return err
	}

	// Step 2: Durably append missing exact line to .scdl state file.
	if err := cleanupNamedTemp(filepath.Dir(p.stateFile), intent.StateTempName, st.stateInfo, st.archiveInfo); err != nil {
		return err
	}
	if !st.statePresent {
		// scdl resolves a relative path against its own working directory.
		line := fmt.Sprintf("soundcloud %s %s\n", intent.SoundCloudID, destPath)
		if err := appendDurablePreservingMode(p.stateFile, st.stateData, st.stateInfo, line, intent.StateTempName); err != nil {
			return fmt.Errorf("append .scdl state: %w", err)
		}
	}
	if err := maybeInterrupt("after_state_append"); err != nil {
		return err
	}

	// Step 3: Durably append missing exact line to archive file.
	if err := cleanupNamedTemp(filepath.Dir(p.archiveFile), intent.ArchiveTempName, st.stateInfo, st.archiveInfo); err != nil {
		return err
	}
	if !st.archivePresent {
		line := fmt.Sprintf("soundcloud %s\n", intent.SoundCloudID)
		if err := appendDurablePreservingMode(p.archiveFile, st.archiveData, st.archiveInfo, line, intent.ArchiveTempName); err != nil {
			return fmt.Errorf("append download archive: %w", err)
		}
	}
	if err := maybeInterrupt("after_archive_append"); err != nil {
		return err
	}

	// Step 4: Write private immutable committed receipt.
	if err := ensurePrivateDir(p.committedDir); err != nil {
		return err
	}
	rec := committedRecord{
		Version:      batchSchemaVersion,
		SourceID:     engine.LikesSourceID,
		SoundCloudID: intent.SoundCloudID,
		SourceDir:    intent.SourceDir,
		LibraryRoot:  intent.LibraryRoot,
		RelativePath: intent.RelativePath,
		StateFile:    intent.StateFile,
		ArchiveFile:  intent.ArchiveFile,
		SHA256:       intent.SHA256,
		Size:         intent.Size,
		CommittedAt:  time.Now().UTC(),
	}
	committedPath := filepath.Join(p.committedDir, intent.SoundCloudID+".json")
	if _, err := os.Lstat(committedPath); err == nil {
		existing, err := readCommittedRecord(committedPath)
		if err != nil {
			return fmt.Errorf("existing committed record for track %s: %w", intent.SoundCloudID, err)
		}
		if !sameCommittedRecord(existing, rec) {
			return fmt.Errorf("existing committed record for track %s differs from intent", intent.SoundCloudID)
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		data, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if err := fileops.CreateDurable(committedPath, data); err != nil {
			return fmt.Errorf("write committed receipt: %w", err)
		}
	} else {
		return err
	}
	if err := maybeInterrupt("after_committed_receipt"); err != nil {
		return err
	}

	// Step 5: Remove pending intent so recovery sees a clean slate.
	if err := removeAndSyncDir(p.pendingPath); err != nil {
		return fmt.Errorf("clear pending publication intent: %w", err)
	}
	return nil
}

func validateHoldingDir(ctx context.Context, p batchPaths, dir, wantID string, wantDuration time.Duration, checkDuration bool) (verifiedHolding, error) {
	var out verifiedHolding
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if err := canonicalDir(dir); err != nil {
		return out, fmt.Errorf("holding directory: %w", err)
	}
	dirInfo, err := os.Lstat(dir)
	if err != nil || !private(dirInfo) {
		return out, errors.New("holding directory must be accessible by its owner only (chmod 700)")
	}

	isPrior := p.priorHoldingDir != "" && dir == p.priorHoldingDir
	if !isPrior {
		if wantID == "" {
			return out, errors.New("holding directory is not the configured priorHoldingDir")
		}
		transfersRoot := filepath.Join(p.holdingDir, transfersDirName)
		expected := filepath.Join(transfersRoot, wantID)
		if dir != expected {
			return out, fmt.Errorf("holding directory %q must be %q or priorHoldingDir", dir, expected)
		}
		if err := canonicalDir(transfersRoot); err != nil {
			return out, fmt.Errorf("transfers directory: %w", err)
		}
		trInfo, err := os.Lstat(transfersRoot)
		if err != nil || !private(trInfo) {
			return out, errors.New("transfers directory must be accessible by its owner only (chmod 700)")
		}
	}

	claimData, claimInfo, err := readCanonical(filepath.Join(dir, claimName), 64<<10)
	if err != nil {
		return out, fmt.Errorf("read %s: %w", claimName, err)
	}
	if !private(claimInfo) {
		return out, fmt.Errorf("%s must be private to its owner", claimName)
	}
	var claim claimRecord
	if err := decodeStrict(claimData, &claim); err != nil {
		return out, fmt.Errorf("parse %s: %w", claimName, err)
	}
	if claim.Version != 1 || claim.SourceID != engine.LikesSourceID || !idPattern.MatchString(claim.SoundCloudID) ||
		!revisionPattern.MatchString(claim.Revision) || claim.ClaimedAt.IsZero() {
		return out, fmt.Errorf("%s is incomplete or invalid", claimName)
	}
	if isPrior {
		if claim.TransferMode != "" && claim.TransferMode != transferSCDL {
			return out, fmt.Errorf("%s has unsupported transferMode %q", claimName, claim.TransferMode)
		}
	} else if claim.TransferMode != transferSCDL {
		return out, fmt.Errorf("%s must record transferMode %q", claimName, transferSCDL)
	}
	if wantID != "" && claim.SoundCloudID != wantID {
		return out, fmt.Errorf("%s is for track %s, not %s", claimName, claim.SoundCloudID, wantID)
	}

	receiptData, receiptInfo, err := readCanonical(filepath.Join(dir, receiptName), 64<<10)
	if err != nil {
		return out, fmt.Errorf("read %s: %w", receiptName, err)
	}
	if !private(receiptInfo) {
		return out, fmt.Errorf("%s must be private to its owner", receiptName)
	}
	var rec result
	if err := decodeStrict(receiptData, &rec); err != nil {
		return out, fmt.Errorf("parse %s: %w", receiptName, err)
	}
	if rec.Source != engine.LikesSourceID || len(rec.Tracks) != 1 {
		return out, fmt.Errorf("%s must describe one saved Likes track", receiptName)
	}
	savedTrack := rec.Tracks[0]
	if savedTrack.ID != claim.SoundCloudID || savedTrack.Position <= 0 ||
		savedTrack.Outcome != "new" || savedTrack.Publication != "published" ||
		!revisionPattern.MatchString(savedTrack.SHA256) {
		return out, fmt.Errorf("%s is inconsistent with %s", receiptName, claimName)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return out, err
	}
	prefix := "soundcloud-" + claim.SoundCloudID
	var audioName, audioExt string
	for _, e := range entries {
		name := e.Name()
		switch name {
		case claimName, receiptName, ".DS_Store", ".localized":
			continue
		}
		if e.Type()&fs.ModeSymlink != 0 || e.IsDir() {
			return out, fmt.Errorf("holding directory contains unexpected entry %q", name)
		}
		ext := filepath.Ext(name)
		if name != prefix+ext || !isSupportedAudioExt(ext) {
			return out, fmt.Errorf("holding directory contains unexpected entry %q", name)
		}
		if audioName != "" {
			return out, errors.New("holding directory contains more than one audio file")
		}
		audioName, audioExt = name, ext
	}
	if audioName == "" {
		return out, errors.New("holding directory is missing its saved audio file")
	}

	audioPath := filepath.Join(dir, audioName)
	audioInfo, gotSum, gotSize, err := hashRegularFile(audioPath, maxBytes)
	if err != nil {
		return out, fmt.Errorf("read saved audio: %w", err)
	}
	if !private(audioInfo) {
		return out, errors.New("saved audio file must be private to its owner")
	}
	if gotSize <= 0 || gotSum != savedTrack.SHA256 {
		return out, errors.New("saved audio bytes do not match receipt digest")
	}

	var detectedExt string
	if checkDuration {
		detectedExt, err = verifyAudio(ctx, audioPath, wantDuration)
	} else {
		detectedExt, err = verifyAudioComplete(ctx, audioPath)
	}
	if err != nil {
		return out, fmt.Errorf("verify saved audio: %w", err)
	}
	if detectedExt != audioExt {
		return out, fmt.Errorf("saved audio format %s does not match file extension %s", detectedExt, audioExt)
	}

	return verifiedHolding{
		dir:       dir,
		id:        claim.SoundCloudID,
		audioName: audioName,
		audioPath: audioPath,
		audioInfo: audioInfo,
		ext:       audioExt,
		sha256:    gotSum,
		size:      gotSize,
	}, nil
}

func isSupportedAudioExt(ext string) bool {
	for _, allowed := range audioExtensions {
		if ext == allowed {
			return true
		}
	}
	return false
}

// verifyAudioComplete decodes an audio file in full without checking against a
// target track duration, used when validating a configured prior holding
// directory that holds a different track ID.
func verifyAudioComplete(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	input := []string{"-v", "error", "-protocol_whitelist", "file", "-format_whitelist", "mp3,flac,wav,aiff,mov"}
	out, err := exec.CommandContext(ctx, "ffprobe", append(input,
		"-show_entries", "format=format_name:stream=codec_type,codec_name:stream_disposition=attached_pic", "-of", "json", "-i", path)...).Output()
	var probe struct {
		Format struct {
			Name string `json:"format_name"`
		} `json:"format"`
		Streams []struct {
			Type        string `json:"codec_type"`
			Codec       string `json:"codec_name"`
			Disposition struct {
				Cover int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
	}
	if err != nil || json.Unmarshal(out, &probe) != nil {
		return "", errors.New("the saved file is not supported audio")
	}
	format, _, _ := strings.Cut(probe.Format.Name, ",")
	ext, audio := audioExtensions[format], 0
	for _, s := range probe.Streams {
		switch {
		case s.Type == "audio" && (format != "mov" || s.Codec == "aac" || s.Codec == "alac"):
			audio++
		case s.Type == "video" && s.Disposition.Cover == 1:
		default:
			ext = ""
		}
	}
	if ext == "" || audio != 1 {
		return "", errors.New("the saved file is not supported audio")
	}
	var samples decodedBytes
	cmd := exec.CommandContext(ctx, "ffmpeg", append(append([]string{"-nostdin"}, input...),
		"-xerror", "-i", path, "-map", "0:a:0", "-ac", "1", "-ar", "8000", "-f", "s16le", "-")...)
	cmd.Stdout = &samples
	if err := cmd.Run(); err != nil {
		return "", errors.New("the saved audio is damaged")
	}
	if samples == 0 {
		return "", errors.New("the saved audio is empty")
	}
	return ext, nil
}

// publishedFilename formats a filesystem-safe, human-readable filename
// containing the track title and SoundCloud provider ID.
func publishedFilename(t track, ext string) (string, error) {
	if !idPattern.MatchString(t.id()) || !isSupportedAudioExt(ext) {
		return "", errors.New("invalid track ID or audio extension")
	}
	clean := sanitizeTitle(t.Title)
	if nameKey(clean) == "" {
		return "", errors.New("track title has no readable characters")
	}
	suffix := " [" + t.id() + "]" + ext
	budget := maxFilenameBytes - len(suffix)
	if budget < 1 {
		return "", errors.New("track identifier is too long for a filename")
	}
	clean = truncateFilenamePart(clean, budget, 255-len(norm.NFD.String(suffix)))
	clean = strings.TrimRight(clean, " .")
	if nameKey(clean) == "" {
		return "", errors.New("track title has no readable characters after truncation")
	}
	rel := clean + suffix
	if !validPublishedFilename(rel, t.id(), ext) {
		return "", fmt.Errorf("unsafe published filename %q", rel)
	}
	return rel, nil
}

func sanitizeTitle(raw string) string {
	normalized := norm.NFC.String(raw)
	var b strings.Builder
	prevSpace := false
	for _, r := range normalized {
		switch {
		case r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' || r == 0:
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
		case unicode.IsControl(r) || unicode.IsSpace(r):
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
		default:
			b.WriteRune(r)
			prevSpace = false
		}
	}
	return strings.Trim(b.String(), " .")
}

func truncateFilenamePart(s string, maxUTF8, maxNFD int) string {
	var b strings.Builder
	nfdLen := 0
	for _, r := range s {
		rs := string(r)
		nfdRune := len(norm.NFD.String(rs))
		if b.Len()+len(rs) > maxUTF8 || nfdLen+nfdRune > maxNFD {
			break
		}
		b.WriteString(rs)
		nfdLen += nfdRune
	}
	return b.String()
}

func validPublishedFilename(rel, id, ext string) bool {
	if rel == "" || filepath.Base(rel) != rel || filepath.Clean(rel) != rel {
		return false
	}
	if strings.HasPrefix(rel, ".") || strings.TrimSpace(rel) != rel {
		return false
	}
	if strings.ContainsAny(rel, "/\\:*?\"<>|\x00") {
		return false
	}
	if strings.ContainsFunc(rel, func(r rune) bool { return unicode.IsControl(r) || (unicode.IsSpace(r) && r != ' ') }) {
		return false
	}
	if !isSupportedAudioExt(ext) || !strings.HasSuffix(rel, " ["+id+"]"+ext) {
		return false
	}
	stem := strings.TrimSuffix(rel, " ["+id+"]"+ext)
	if nameKey(stem) == "" {
		return false
	}
	return len(rel) <= 255 && len(norm.NFD.String(rel)) <= 255
}

func guardFreshDestination(p batchPaths, id, rel string) error {
	if err := guardLibraryForIntent(p.libraryRoot, id, rel, ""); err != nil {
		return err
	}
	entries, err := os.ReadDir(p.libraryRoot)
	if err != nil {
		return err
	}
	wantKey := fileops.ComparisonKey(rel)
	for _, e := range entries {
		if e.Name() == rel || fileops.ComparisonKey(e.Name()) == wantKey {
			return fmt.Errorf("library destination %q already exists or collides with %q", rel, e.Name())
		}
	}
	if _, err := os.Lstat(filepath.Join(p.libraryRoot, rel)); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("library destination %q is occupied", rel)
	}
	statePresent, _, _, err := inspectStateFile(p.stateFile, p.libraryRoot, id, rel)
	if err != nil {
		return err
	}
	if statePresent {
		return fmt.Errorf("SoundCloud track %s already exists in .scdl state", id)
	}
	archivePresent, _, _, err := inspectArchiveFile(p.archiveFile, id)
	if err != nil {
		return err
	}
	if archivePresent {
		return fmt.Errorf("SoundCloud track %s already exists in download archive", id)
	}
	return nil
}

func guardLibraryForIntent(libRoot, id, rel, allowedTemp string) error {
	if err := canonicalDir(libRoot); err != nil {
		return fmt.Errorf("libraryRoot: %w", err)
	}
	wantKey := fileops.ComparisonKey(rel)
	return filepath.WalkDir(libRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == libRoot {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if strings.HasPrefix(name, ".udl-stage-") || strings.HasPrefix(name, ".udl-append-") {
				return fmt.Errorf("unfinished download %q in library", path)
			}
			if filepath.Dir(path) == libRoot && (name == rel || fileops.ComparisonKey(name) == wantKey) {
				return fmt.Errorf("directory %q occupies library destination %q", name, rel)
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if filepath.Dir(path) == libRoot && (name == rel || fileops.ComparisonKey(name) == wantKey) {
				return fmt.Errorf("symlink %q occupies library destination %q", name, rel)
			}
			target, err := filepath.EvalSymlinks(path)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err == nil {
				if info, err := os.Stat(target); err != nil {
					return err
				} else if info.IsDir() && !within(libRoot, target) {
					return fmt.Errorf("linked folder %q leads outside libraryRoots", path)
				}
			}
			return nil
		}
		if filepath.Dir(path) == libRoot {
			if name == rel || (allowedTemp != "" && name == allowedTemp) {
				return nil
			}
			if fileops.ComparisonKey(name) == wantKey {
				return fmt.Errorf("library filename %q collides with %q", name, rel)
			}
		}
		if slices.Contains(mediaExtensions, strings.ToLower(filepath.Ext(name))) {
			stem := strings.TrimSuffix(name, filepath.Ext(name))
			for _, digits := range strings.FieldsFunc(stem, func(r rune) bool { return r < '0' || r > '9' }) {
				if digits == id {
					return fmt.Errorf("another library file %q already carries SoundCloud ID %s", name, id)
				}
			}
		}
		return nil
	})
}

func inspectPublishedFile(libRoot, rel, wantSHA256 string, wantSize int64, srcInfo os.FileInfo) (bool, os.FileInfo, error) {
	entries, err := os.ReadDir(libRoot)
	if err != nil {
		return false, nil, err
	}
	wantKey := fileops.ComparisonKey(rel)
	exactFound := false
	for _, e := range entries {
		if e.Name() == rel {
			exactFound = true
			continue
		}
		if fileops.ComparisonKey(e.Name()) == wantKey {
			return false, nil, fmt.Errorf("library filename alias %q collides with %q", e.Name(), rel)
		}
	}
	destPath := filepath.Join(libRoot, rel)
	if !exactFound {
		if _, err := os.Lstat(destPath); errors.Is(err, fs.ErrNotExist) {
			return false, nil, nil
		} else if err != nil {
			return false, nil, err
		}
		return false, nil, fmt.Errorf("library destination %q has mismatched spelling", rel)
	}

	info, sum, size, err := hashRegularFile(destPath, maxBytes)
	if err != nil {
		return false, nil, fmt.Errorf("published library file %q: %w", rel, err)
	}
	if srcInfo != nil && os.SameFile(srcInfo, info) {
		return false, nil, errors.New("published library file is hard-linked to holding source")
	}
	if size != wantSize || sum != wantSHA256 {
		return false, nil, errors.New("published library file bytes do not match verified download")
	}
	return true, info, nil
}

func inspectStateFile(stateFile, root, id, rel string) (present bool, data []byte, info os.FileInfo, err error) {
	data, info, err = readCanonical(stateFile, historyLimit)
	if err != nil {
		return false, nil, nil, fmt.Errorf("read .scdl state: %w", err)
	}
	if err := completeLines(data); err != nil {
		return false, nil, nil, err
	}
	rows, err := engine.ParseSoundCloudStateRows(data)
	if err != nil {
		return false, nil, nil, err
	}
	parsed := 0
	wantKey := fileops.ComparisonKey(rel)
	for otherID, paths := range rows {
		parsed += len(paths)
		if !idPattern.MatchString(otherID) {
			return false, nil, nil, errors.New("the .scdl state contains an invalid track ID")
		}
		if otherID == id {
			continue
		}
		for _, p := range paths {
			if p == "" {
				continue
			}
			if fileops.ComparisonKey(p) == wantKey || fileops.ComparisonKey(filepath.Base(p)) == wantKey {
				return false, nil, nil, fmt.Errorf(".scdl state already maps track %s to %q, which collides with %q", otherID, p, rel)
			}
		}
	}
	if parsed == 0 || parsed != countRecords(data) {
		return false, nil, nil, errors.New("the .scdl state is empty or has an unreadable row")
	}

	idPaths := rows[id]
	switch len(idPaths) {
	case 0:
		return false, data, info, nil
	case 1:
		absolute := filepath.Join(root, rel)
		wantLine := "soundcloud " + id + " " + absolute
		exactCount := 0
		for _, raw := range strings.Split(string(data), "\n") {
			if raw == wantLine {
				exactCount++
			}
		}
		if idPaths[0] != absolute || exactCount != 1 {
			return false, nil, nil, fmt.Errorf(".scdl state has a conflicting row for track %s", id)
		}
		return true, data, info, nil
	default:
		return false, nil, nil, fmt.Errorf(".scdl state has duplicate rows for track %s", id)
	}
}

func inspectArchiveFile(archiveFile, id string) (present bool, data []byte, info os.FileInfo, err error) {
	data, info, err = readCanonical(archiveFile, historyLimit)
	if err != nil {
		return false, nil, nil, fmt.Errorf("read download archive: %w", err)
	}
	if err := completeLines(data); err != nil {
		return false, nil, nil, err
	}
	wantLine := "soundcloud " + id
	matchedID := 0
	exactLine := 0
	for _, raw := range bytes.Split(data, []byte("\n")) {
		fields := bytes.Fields(raw)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return false, nil, nil, errors.New("the download archive has an unreadable row")
		}
		if string(fields[0]) == "soundcloud" {
			if !idPattern.MatchString(string(fields[1])) {
				return false, nil, nil, errors.New("the download archive contains an invalid track ID")
			}
			if string(fields[1]) == id {
				matchedID++
				if string(raw) == wantLine {
					exactLine++
				}
			}
		}
	}
	switch matchedID {
	case 0:
		return false, data, info, nil
	case 1:
		if exactLine != 1 {
			return false, nil, nil, fmt.Errorf("download archive has a non-canonical row for track %s", id)
		}
		return true, data, info, nil
	default:
		return false, nil, nil, fmt.Errorf("download archive has duplicate rows for track %s", id)
	}
}

func copyFreshToTemp(ctx context.Context, srcPath, tmpPath, wantSHA256 string, wantSize int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	srcBefore, err := os.Lstat(srcPath)
	if err != nil {
		return err
	}
	if !srcBefore.Mode().IsRegular() {
		return errors.New("source audio is not a regular file")
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	srcAfter, err := in.Stat()
	if err != nil {
		return err
	}
	if !srcAfter.Mode().IsRegular() || !os.SameFile(srcBefore, srcAfter) || srcAfter.Size() != wantSize {
		return errors.New("source audio changed before publication")
	}

	out, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create publication temp file: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = out.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(in, wantSize+1))
	if err != nil {
		return fmt.Errorf("copy audio to library: %w", err)
	}
	if n != wantSize || hex.EncodeToString(h.Sum(nil)) != wantSHA256 {
		return errors.New("copied audio digest does not match verified download")
	}
	if err := out.Chmod(0o644); err != nil {
		return err
	}
	if err := errors.Join(out.Sync(), out.Close()); err != nil {
		return err
	}
	// Verify the temp file was created as an independent inode.
	tmpInfo, err := os.Lstat(tmpPath)
	if err != nil {
		return err
	}
	if !tmpInfo.Mode().IsRegular() || os.SameFile(srcAfter, tmpInfo) {
		return errors.New("publication copy is not independent from source")
	}
	ok = true
	return nil
}

func appendDurablePreservingMode(targetPath string, origData []byte, origInfo os.FileInfo, line, tempName string) error {
	if !validTempBase(tempName) {
		return fmt.Errorf("invalid temp filename %q", tempName)
	}
	dir := filepath.Dir(targetPath)
	tempPath := filepath.Join(dir, tempName)
	next := make([]byte, 0, len(origData)+len(line))
	next = append(next, origData...)
	next = append(next, line...)

	f, err := os.OpenFile(tempPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(tempPath)
		}
	}()
	if _, err := f.Write(next); err != nil {
		return err
	}
	if err := f.Chmod(origInfo.Mode().Perm()); err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}

	// Refuse replacement if the target changed concurrently under lock.
	cur, err := os.Lstat(targetPath)
	if err != nil {
		return err
	}
	if !cur.Mode().IsRegular() || !os.SameFile(origInfo, cur) ||
		cur.Size() != origInfo.Size() || !cur.ModTime().Equal(origInfo.ModTime()) ||
		cur.Mode().Perm() != origInfo.Mode().Perm() {
		return fmt.Errorf("%q changed before append could commit", targetPath)
	}
	if err := os.Rename(tempPath, targetPath); err != nil {
		return err
	}
	ok = true
	return syncDir(dir)
}

func hashRegularFile(path string, limit int64) (os.FileInfo, string, int64, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, "", 0, err
	}
	if !before.Mode().IsRegular() {
		return nil, "", 0, fmt.Errorf("%q must be a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, "", 0, err
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil {
		return nil, "", 0, err
	}
	if !after.Mode().IsRegular() || !os.SameFile(before, after) {
		return nil, "", 0, fmt.Errorf("%q changed while it was opened", path)
	}
	if after.Size() > limit {
		return nil, "", 0, fmt.Errorf("%q exceeds maximum size", path)
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, limit+1))
	if err != nil {
		return nil, "", 0, err
	}
	if n > limit || n != after.Size() {
		return nil, "", 0, fmt.Errorf("%q changed while it was read", path)
	}
	return after, hex.EncodeToString(h.Sum(nil)), n, nil
}

func inspectBatchDir(p batchPaths) (hasPending, hasPendingTmp bool, err error) {
	info, err := os.Lstat(p.batchDir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if err := canonicalDir(p.batchDir); err != nil {
		return false, false, fmt.Errorf("batch state directory: %w", err)
	}
	if !private(info) {
		return false, false, errors.New("batch state directory must be accessible by its owner only (chmod 700)")
	}
	entries, err := os.ReadDir(p.batchDir)
	if err != nil {
		return false, false, err
	}
	for _, e := range entries {
		switch e.Name() {
		case pendingIntentName:
			hasPending = true
		case pendingTempName:
			hasPendingTmp = true
		case selectionsDirName, committedDirName:
			if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
				return false, false, fmt.Errorf("batch state entry %q must be a private directory", e.Name())
			}
			sub := filepath.Join(p.batchDir, e.Name())
			subInfo, err := os.Lstat(sub)
			if err != nil || !private(subInfo) {
				return false, false, fmt.Errorf("batch state directory %q must be accessible by its owner only (chmod 700)", e.Name())
			}
		case ".DS_Store", ".localized":
		default:
			return false, false, fmt.Errorf("unexpected entry %q in batch state directory", e.Name())
		}
	}
	return hasPending, hasPendingTmp, nil
}

func writePendingIntent(p batchPaths, intent commitIntent) error {
	data, err := json.Marshal(intent)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(p.pendingTmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create pending intent temp file: %w", err)
	}
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		_ = os.Remove(p.pendingTmpPath)
		return fmt.Errorf("write pending intent: %w", err)
	}
	if err := os.Link(p.pendingTmpPath, p.pendingPath); err != nil {
		_ = os.Remove(p.pendingTmpPath)
		return fmt.Errorf("commit pending intent: %w", err)
	}
	if err := syncDir(p.batchDir); err != nil {
		return err
	}
	if err := maybeInterrupt("after_intent_link"); err != nil {
		return err
	}
	return removeAndSyncDir(p.pendingTmpPath)
}

func readCommitIntent(p batchPaths) (commitIntent, error) {
	intent, _, err := readCommitIntentWithHash(p)
	return intent, err
}

func readCommitIntentWithHash(p batchPaths) (commitIntent, string, error) {
	var intent commitIntent
	data, info, err := readCanonical(p.pendingPath, 64<<10)
	if err != nil {
		return intent, "", fmt.Errorf("read pending publication intent: %w", err)
	}
	if !private(info) {
		return intent, "", errors.New("pending publication intent must be private to its owner")
	}
	if err := decodeStrict(data, &intent); err != nil {
		return intent, "", fmt.Errorf("parse pending publication intent: %w", err)
	}
	if intent.Version != batchSchemaVersion ||
		intent.SourceID != engine.LikesSourceID ||
		!revisionPattern.MatchString(intent.BatchRevision) ||
		!revisionPattern.MatchString(intent.SelectionSHA256) ||
		!validSelectionFileName(intent.SelectionFile, intent.BatchRevision) ||
		intent.SelectedPosition <= 0 ||
		!idPattern.MatchString(intent.SoundCloudID) ||
		intent.DurationMS <= 0 ||
		intent.LibraryRoot != p.libraryRoot ||
		intent.StateFile != p.stateFile ||
		intent.ArchiveFile != p.archiveFile ||
		!revisionPattern.MatchString(intent.SHA256) ||
		intent.Size <= 0 ||
		intent.Size > maxBytes ||
		intent.CreatedAt.IsZero() ||
		!validTempBase(intent.TempName) ||
		!validTempBase(intent.StateTempName) ||
		!validTempBase(intent.ArchiveTempName) {
		return intent, "", errors.New("pending publication intent is invalid or does not match configuration")
	}
	ext := filepath.Ext(intent.SourceFile)
	if intent.SourceFile != "soundcloud-"+intent.SoundCloudID+ext || !isSupportedAudioExt(ext) {
		return intent, "", errors.New("pending publication intent has an invalid source audio filename")
	}
	if !validPublishedFilename(intent.RelativePath, intent.SoundCloudID, ext) {
		return intent, "", errors.New("pending publication intent has an unsafe destination filename")
	}
	idNum, err := strconv.ParseUint(intent.SoundCloudID, 10, 64)
	if err != nil {
		return intent, "", errors.New("pending publication intent has an invalid track ID")
	}
	wantRel, err := publishedFilename(track{ID: idNum, Title: intent.Title}, ext)
	if err != nil || intent.RelativePath != wantRel {
		return intent, "", errors.New("pending publication intent filename does not match track metadata")
	}
	expectedTransfer := filepath.Join(p.holdingDir, transfersDirName, intent.SoundCloudID)
	if intent.SourceDir != expectedTransfer && (p.priorHoldingDir == "" || intent.SourceDir != p.priorHoldingDir) {
		return intent, "", errors.New("pending publication intent names an untrusted source directory")
	}
	sum := sha256.Sum256(data)
	return intent, hex.EncodeToString(sum[:]), nil
}

func validSelectionFileName(name, revision string) bool {
	if name == "" || filepath.Base(name) != name || filepath.Clean(name) != name || !revisionPattern.MatchString(revision) {
		return false
	}
	prefix := revision + "-"
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") {
		return false
	}
	mid := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".json")
	if len(mid) != 16 {
		return false
	}
	for _, r := range mid {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func verifySelectionRefForTrack(cfg settings, p batchPaths, selRef frozenBatchRef, t track) (frozenBatch, frozenRow, error) {
	var zero frozenBatch
	var zeroRow frozenRow
	if !revisionPattern.MatchString(selRef.sha256) || !validSelectionFileName(selRef.fileName, selRef.batch.Revision) {
		return zero, zeroRow, errors.New("commit requires a valid prepared batch selection")
	}
	path := filepath.Join(p.selectionsDir, selRef.fileName)
	frozen, gotHash, err := readFrozenBatchWithHash(path)
	if err != nil {
		return zero, zeroRow, fmt.Errorf("read frozen batch selection: %w", err)
	}
	if gotHash != selRef.sha256 {
		return zero, zeroRow, errors.New("frozen batch selection changed on disk")
	}
	if err := validateFrozenBatchForConfig(frozen, selRef.fileName, cfg, p); err != nil {
		return zero, zeroRow, err
	}
	for _, r := range frozen.Selected {
		if r.ID == t.id() {
			if r.Position <= 0 || r.Title != t.Title || r.Artist != t.User.Username || r.Duration != t.Duration {
				return zero, zeroRow, fmt.Errorf("track %s metadata does not match frozen batch selection", t.id())
			}
			return frozen, r, nil
		}
	}
	return zero, zeroRow, fmt.Errorf("track %s is not in the prepared batch selection", t.id())
}

func verifyIntentFrozenBatch(cfg settings, p batchPaths, intent commitIntent) (frozenBatch, frozenRow, error) {
	var zero frozenBatch
	var zeroRow frozenRow
	path := filepath.Join(p.selectionsDir, intent.SelectionFile)
	frozen, gotHash, err := readFrozenBatchWithHash(path)
	if err != nil {
		return zero, zeroRow, fmt.Errorf("read bound frozen batch selection: %w", err)
	}
	if gotHash != intent.SelectionSHA256 {
		return zero, zeroRow, errors.New("bound frozen batch selection digest mismatch")
	}
	if frozen.Revision != intent.BatchRevision {
		return zero, zeroRow, errors.New("bound frozen batch revision mismatch")
	}
	if err := validateFrozenBatchForConfig(frozen, intent.SelectionFile, cfg, p); err != nil {
		return zero, zeroRow, err
	}
	for _, r := range frozen.Selected {
		if r.ID == intent.SoundCloudID {
			if r.Position != intent.SelectedPosition ||
				r.Title != intent.Title ||
				r.Artist != intent.Artist ||
				r.Duration != intent.DurationMS {
				return zero, zeroRow, fmt.Errorf("pending intent metadata for track %s does not match frozen batch selection", intent.SoundCloudID)
			}
			return frozen, r, nil
		}
	}
	return zero, zeroRow, fmt.Errorf("pending intent track %s is not in its bound frozen batch selection", intent.SoundCloudID)
}

func validateFrozenBatchForConfig(b frozenBatch, fileName string, cfg settings, p batchPaths) error {
	if b.Version != batchSchemaVersion ||
		b.SourceID != engine.LikesSourceID ||
		b.ProfileURL != cfg.ProfileURL ||
		b.UserID != cfg.UserID ||
		b.CutoffTrackID != cfg.CutoffTrackID ||
		b.HoldingDir != p.holdingDir ||
		b.TransferMode != cfg.TransferMode ||
		b.PriorHoldingDir != p.priorHoldingDir ||
		!revisionPattern.MatchString(b.Revision) ||
		b.LibraryRoot != p.libraryRoot ||
		b.StateFile != p.stateFile ||
		b.ArchiveFile != p.archiveFile ||
		!slices.Equal(b.ApprovalFiles, cfg.History.ApprovalFiles) ||
		b.PreparedAt.IsZero() ||
		len(b.Selected) == 0 {
		return errors.New("frozen batch selection does not match current configuration")
	}
	seen := make(map[string]bool, len(b.Selected))
	prevPos := 0
	for _, r := range b.Selected {
		if !idPattern.MatchString(r.ID) || seen[r.ID] || r.Position <= 0 || r.Position <= prevPos || r.Duration < 0 {
			return errors.New("frozen batch selection contains invalid rows")
		}
		seen[r.ID] = true
		prevPos = r.Position
	}
	selDigest, err := windowDigest(b.Revision, b.Selected, b.Window)
	if err != nil {
		return err
	}
	if fileName != b.Revision+"-"+selDigest[:16]+".json" {
		return errors.New("frozen batch selection filename does not match its contents")
	}
	return nil
}

func checkPendingCommittedReceipt(p batchPaths, intent commitIntent, st intentLiveState) error {
	committedPath := filepath.Join(p.committedDir, intent.SoundCloudID+".json")
	if _, err := os.Lstat(committedPath); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if !st.destPresent || !st.statePresent || !st.archivePresent {
		return fmt.Errorf("committed receipt for track %s exists before live publication completed", intent.SoundCloudID)
	}
	existing, err := readCommittedRecord(committedPath)
	if err != nil {
		return fmt.Errorf("existing committed record for track %s: %w", intent.SoundCloudID, err)
	}
	want := committedRecord{
		Version:      batchSchemaVersion,
		SourceID:     engine.LikesSourceID,
		SoundCloudID: intent.SoundCloudID,
		SourceDir:    intent.SourceDir,
		LibraryRoot:  intent.LibraryRoot,
		RelativePath: intent.RelativePath,
		StateFile:    intent.StateFile,
		ArchiveFile:  intent.ArchiveFile,
		SHA256:       intent.SHA256,
		Size:         intent.Size,
	}
	if !sameCommittedRecord(existing, want) {
		return fmt.Errorf("existing committed record for track %s differs from pending intent", intent.SoundCloudID)
	}
	return nil
}

func checkPendingTempAlongsideIntent(p batchPaths) error {
	pendingInfo, err := os.Lstat(p.pendingPath)
	if err != nil {
		return err
	}
	tmpInfo, err := os.Lstat(p.pendingTmpPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !tmpInfo.Mode().IsRegular() || !private(tmpInfo) {
		return errors.New("pending intent temp entry must be a private regular file")
	}
	if !os.SameFile(pendingInfo, tmpInfo) {
		if n, ok := fileLinkCount(tmpInfo); ok && n != 1 {
			return errors.New("pending intent temp file has unexpected hard links")
		}
	}
	return nil
}

// checkPendingTempDebris validates an unlinked pending.tmp when no pending.json
// exists. It fails closed on symlinks, non-private files, hard links, or any
// evidence that live publication artifacts already exist for a parsed intent.
func checkPendingTempDebris(p batchPaths) error {
	data, info, err := readCanonical(p.pendingTmpPath, 64<<10)
	if err != nil {
		return err
	}
	if !private(info) {
		return errors.New("pending intent temp file must be private to its owner")
	}
	if n, ok := fileLinkCount(info); ok && n != 1 {
		return errors.New("pending intent temp file has unexpected hard links")
	}
	var maybe commitIntent
	if len(data) > 0 && decodeStrict(data, &maybe) == nil {
		// If the temp file contains a parseable intent, verify no live
		// artifacts exist for it without a corresponding pending.json.
		candidates := []struct {
			dir  string
			name string
		}{
			{p.libraryRoot, maybe.RelativePath},
			{p.libraryRoot, maybe.TempName},
			{filepath.Dir(p.stateFile), maybe.StateTempName},
			{filepath.Dir(p.archiveFile), maybe.ArchiveTempName},
		}
		for _, c := range candidates {
			if c.name == "" || filepath.Base(c.name) != c.name || filepath.Clean(c.name) != c.name {
				continue
			}
			path := filepath.Join(c.dir, c.name)
			if _, err := os.Lstat(path); err == nil || !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("interrupted preparation temp conflicts with existing artifact %q", path)
			}
		}
		if idPattern.MatchString(maybe.SoundCloudID) {
			if _, err := os.Lstat(filepath.Join(p.committedDir, maybe.SoundCloudID+".json")); err == nil || !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("interrupted preparation temp conflicts with committed record for track %s", maybe.SoundCloudID)
			}
			if archivePresent, _, _, err := inspectArchiveFile(p.archiveFile, maybe.SoundCloudID); err != nil || archivePresent {
				return fmt.Errorf("interrupted preparation temp conflicts with archive record for track %s", maybe.SoundCloudID)
			}
			ext := filepath.Ext(maybe.SourceFile)
			if validPublishedFilename(maybe.RelativePath, maybe.SoundCloudID, ext) {
				if statePresent, _, _, err := inspectStateFile(p.stateFile, p.libraryRoot, maybe.SoundCloudID, maybe.RelativePath); err != nil || statePresent {
					return fmt.Errorf("interrupted preparation temp conflicts with .scdl state for track %s", maybe.SoundCloudID)
				}
			}
		}
	}
	return nil
}

func cleanPendingTemp(p batchPaths) error {
	if err := checkPendingTempAlongsideIntent(p); err != nil {
		return err
	}
	if _, err := os.Lstat(p.pendingTmpPath); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return removeAndSyncDir(p.pendingTmpPath)
}

func readFrozenBatch(path string) (frozenBatch, error) {
	b, _, err := readFrozenBatchWithHash(path)
	return b, err
}

func readFrozenBatchWithHash(path string) (frozenBatch, string, error) {
	var b frozenBatch
	data, info, err := readCanonical(path, 16<<20)
	if err != nil {
		return b, "", err
	}
	if !private(info) {
		return b, "", errors.New("frozen batch selection must be private to its owner")
	}
	if err := decodeStrict(data, &b); err != nil {
		return b, "", err
	}
	sum := sha256.Sum256(data)
	return b, hex.EncodeToString(sum[:]), nil
}

func sameFrozenBatch(a, b frozenBatch) bool {
	return a.Version == b.Version &&
		a.SourceID == b.SourceID &&
		a.ProfileURL == b.ProfileURL &&
		a.UserID == b.UserID &&
		a.CutoffTrackID == b.CutoffTrackID &&
		a.HoldingDir == b.HoldingDir &&
		a.TransferMode == b.TransferMode &&
		a.PriorHoldingDir == b.PriorHoldingDir &&
		a.Revision == b.Revision &&
		a.LibraryRoot == b.LibraryRoot &&
		a.StateFile == b.StateFile &&
		a.ArchiveFile == b.ArchiveFile &&
		slices.Equal(a.ApprovalFiles, b.ApprovalFiles) &&
		slices.Equal(a.Window, b.Window) && slices.Equal(a.Selected, b.Selected)
}

func selectionDigest(revision string, selected []frozenRow) (string, error) {
	return windowDigest(revision, selected, nil)
}
func windowDigest(revision string, selected []frozenRow, window []string) (string, error) {
	values := []any{revision, selected}
	if len(window) > 0 {
		values = append(values, window)
	}
	data, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func readCommittedRecord(path string) (committedRecord, error) {
	var rec committedRecord
	data, info, err := readCanonical(path, 64<<10)
	if err != nil {
		return rec, err
	}
	if !private(info) {
		return rec, errors.New("committed receipt must be private to its owner")
	}
	if err := decodeStrict(data, &rec); err != nil {
		return rec, err
	}
	if rec.Version != batchSchemaVersion || rec.SourceID != engine.LikesSourceID ||
		!idPattern.MatchString(rec.SoundCloudID) || !revisionPattern.MatchString(rec.SHA256) ||
		rec.Size <= 0 || rec.CommittedAt.IsZero() {
		return rec, errors.New("committed receipt is invalid")
	}
	return rec, nil
}

func sameCommittedRecord(a, b committedRecord) bool {
	return a.Version == b.Version &&
		a.SourceID == b.SourceID &&
		a.SoundCloudID == b.SoundCloudID &&
		a.SourceDir == b.SourceDir &&
		a.LibraryRoot == b.LibraryRoot &&
		a.RelativePath == b.RelativePath &&
		a.StateFile == b.StateFile &&
		a.ArchiveFile == b.ArchiveFile &&
		a.SHA256 == b.SHA256 &&
		a.Size == b.Size
}

func verifyCommittedMatch(p batchPaths, rec committedRecord, src verifiedHolding) error {
	if rec.SoundCloudID != src.id || rec.LibraryRoot != p.libraryRoot ||
		rec.StateFile != p.stateFile || rec.ArchiveFile != p.archiveFile ||
		rec.SHA256 != src.sha256 || rec.Size != src.size {
		return fmt.Errorf("committed receipt for track %s does not match current source or configuration", src.id)
	}
	if !validPublishedFilename(rec.RelativePath, src.id, src.ext) {
		return fmt.Errorf("committed receipt for track %s has an invalid filename", src.id)
	}
	present, destInfo, err := inspectPublishedFile(p.libraryRoot, rec.RelativePath, rec.SHA256, rec.Size, src.audioInfo)
	if err != nil {
		return err
	}
	if !present {
		return fmt.Errorf("committed library file %q for track %s is missing", rec.RelativePath, src.id)
	}
	if n, ok := fileLinkCount(destInfo); ok && n != 1 {
		return errors.New("committed library file has unexpected hard links")
	}
	statePresent, _, _, err := inspectStateFile(p.stateFile, p.libraryRoot, src.id, rec.RelativePath)
	if err != nil {
		return err
	}
	if !statePresent {
		return fmt.Errorf("committed .scdl state row for track %s is missing", src.id)
	}
	archivePresent, _, _, err := inspectArchiveFile(p.archiveFile, src.id)
	if err != nil {
		return err
	}
	if !archivePresent {
		return fmt.Errorf("committed download archive row for track %s is missing", src.id)
	}
	return nil
}

func ensurePrivateDir(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.Mkdir(path, 0o700); err != nil {
			return err
		}
		return syncDir(filepath.Dir(path))
	}
	if err != nil {
		return err
	}
	if err := canonicalDir(path); err != nil {
		return err
	}
	if !private(info) {
		return fmt.Errorf("%q must be accessible by its owner only (chmod 700)", path)
	}
	return nil
}

func validTempBase(name string) bool {
	return name != "" && filepath.Base(name) == name &&
		strings.HasPrefix(name, ".udl-like-") && strings.HasSuffix(name, ".tmp") &&
		!strings.ContainsAny(name, "/\\\x00")
}

func cleanupNamedTemp(dir, tempName string, protected ...os.FileInfo) error {
	if !validTempBase(tempName) {
		return fmt.Errorf("invalid temp filename %q", tempName)
	}
	path := filepath.Join(dir, tempName)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("temp path %q is not a regular file", path)
	}
	for _, prot := range protected {
		if prot != nil && os.SameFile(info, prot) {
			return fmt.Errorf("temp path %q refers to a live history file", path)
		}
	}
	if n, ok := fileLinkCount(info); ok && n != 1 {
		return fmt.Errorf("temp path %q has unexpected hard links", path)
	}
	return removeAndSyncDir(path)
}

func removeAndSyncDir(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func maybeInterrupt(step string) error {
	if commitCrashHook != nil {
		return commitCrashHook(step)
	}
	return nil
}
