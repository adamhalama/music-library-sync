package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/fileops"
	"github.com/jaa/update-downloads/internal/output"
	"github.com/jaa/update-downloads/internal/rekordbox/bridge"
	"github.com/jaa/update-downloads/internal/rekordbox/playlistsync"
	"github.com/jaa/update-downloads/internal/rekordbox/pyruntime"
	"github.com/jaa/update-downloads/internal/rekordbox/sourceimport"
)

// RekordboxSourceImportBridge is the part of the pyrekordbox bridge the source
// import needs.
type RekordboxSourceImportBridge interface {
	SourceImportInspect(ctx context.Context, req bridge.SourceImportInspectRequest) (bridge.SourceImportInspectResponse, error)
	SourceImportApply(ctx context.Context, req bridge.SourceImportApplyRequest) (bridge.SourceImportApplyResponse, error)
}

// RekordboxSourceImportUseCase imports a udl source's local files into
// the Rekordbox collection with Date Added in the playlist's own order. The CLI
// and the TUI share it; every side effect has a seam for tests.
type RekordboxSourceImportUseCase struct {
	Bridge               RekordboxSourceImportBridge
	FetchOrder           func(ctx context.Context, playlistURL string) ([]engine.SpotifyPlaylistTrack, error)
	LoadState            func(stateFilePath string) (map[string]engine.SpotifyStateEntry, error)
	FetchSoundCloudOrder func(context.Context, config.Source) ([]engine.SoundCloudRemoteTrack, error)
	LoadSoundCloudState  func(string) (map[string]string, error)
	TagReader            sourceimport.TagReader
	FileExists           func(path string) bool
	Now                  func() time.Time
	Location             *time.Location
	CheckClosed          func(context.Context, string) error
	CreateBackup         func(context.Context, string, string, time.Time) (string, error)
	EnsureRuntime        func(context.Context, pyruntime.Request) (pyruntime.Runtime, error)
	Analyse              func(context.Context, RekordboxAnalysisRequest) (RekordboxAnalysisResult, error)
}

type RekordboxSourceImportRequest struct {
	Config             config.Config
	SourceID           string
	PhoneManifest      string
	DBDir              string
	BackupDir          string
	PythonBin          string
	PythonPath         string
	GenreOverride      string
	Step               time.Duration
	Analyse            bool
	AnalysisMode       string
	Analyser           string
	KeyNotation        string
	AllowRunningOnCopy bool
	DryRun             bool
	NewOnly            *bool // nil uses the source setting or the default
}

type RekordboxSourceImportResult struct {
	Plan        sourceimport.Plan
	DryRun      bool
	Applied     bool
	BackupPath  string
	BackupPrune *playlistsync.BackupPruneResult `json:"backup_prune,omitempty"`
	Analysis    *RekordboxAnalysisResult
	AppliedRows []bridge.SourceImportAppliedRow
}

// Plan builds the import plan without writing anything. Rekordbox and RBxport
// may be open.
func (u RekordboxSourceImportUseCase) Plan(ctx context.Context, req RekordboxSourceImportRequest) (sourceimport.Plan, error) {
	plan, _, err := u.plan(ctx, req)
	return plan, err
}

// Apply writes a plan built by Plan: it checks that Rekordbox and RBxport are
// closed, backs up the Rekordbox directory and applies every changing row in
// one transaction. The helper re-checks each row against the state it was
// planned from, so a collection edited since planning aborts the write.
func (u RekordboxSourceImportUseCase) Apply(ctx context.Context, req RekordboxSourceImportRequest, plan sourceimport.Plan) (RekordboxSourceImportResult, error) {
	result := RekordboxSourceImportResult{Plan: plan, DryRun: req.DryRun}
	if err := sourceimport.VerifyTimeline(plan.TimelineRows()); err != nil {
		return result, err
	}
	if req.DryRun || !plan.HasChanges() {
		return result, nil
	}
	locked, release, err := lockReservations(ctx, req.Config, plan)
	if err != nil {
		return result, err
	}
	defer release()
	if req.PhoneManifest != "" {
		src, err := engine.PhoneSource(req.Config, req.SourceID)
		if err != nil {
			return result, err
		}
		state, err := config.ResolveStateFile(req.Config.Defaults.StateDir, src.StateFile)
		if err != nil {
			return result, err
		}
		var unlock func()
		var busy bool
		locked, unlock, busy, err = engine.LockSourceState(locked, state)
		if err != nil || busy {
			return result, errPhoneImport
		}
		defer unlock()
	}
	if err := u.checkImportClosed(ctx, plan.DBDir, req.AllowRunningOnCopy); err != nil {
		return result, err
	}
	applyReq := sourceImportApplyRequest(plan)
	if req.Analyse {
		for _, row := range applyReq.Rows {
			if row.Action != bridge.SourceImportActionImport {
				continue
			}
			if err := req.validateAnalysisOptions(); err != nil {
				return result, err
			}
			if err := checkLibraryLinks(plan.DBDir); err != nil {
				return result, err
			}
			analyser, err := resolveAnalyser(req.Analyser)
			if err != nil {
				return result, fmt.Errorf("resolve analyser: %w", err)
			}
			req.Analyser = analyser
			break
		}
	}
	client, err := u.bridge(ctx, req.Config, req)
	if err != nil {
		return result, err
	}
	backupPath, err := u.createBackup(ctx, plan.DBDir, plan.BackupDir, u.now())
	if err != nil {
		return result, err
	}
	result.BackupPath = backupPath
	if err := u.checkImportClosed(ctx, plan.DBDir, req.AllowRunningOnCopy); err != nil {
		return result, err
	}
	if req.PhoneManifest != "" {
		if err := verifyPhonePlan(req, plan); err != nil {
			return result, err
		}
	}
	resp, err := client.SourceImportApply(locked, applyReq)
	if err != nil {
		return result, fmt.Errorf("apply source import: %w", err)
	}
	if err := verifySourceImport(applyReq, resp); err != nil {
		return result, err
	}
	result.Applied = true
	result.AppliedRows = resp.Rows
	if req.Analyse {
		analysisReq := RekordboxAnalysisRequest{Config: req.Config, DBDir: plan.DBDir, BackupDir: plan.BackupDir, PythonBin: req.PythonBin, PythonPath: req.PythonPath, Mode: req.AnalysisMode, Analyser: req.Analyser, KeyNotation: req.KeyNotation, AllowRunningOnCopy: req.AllowRunningOnCopy, backupTaken: backupPath}
		for i, row := range applyReq.Rows {
			if row.Action == bridge.SourceImportActionImport {
				analysisReq.ContentIDs = append(analysisReq.ContentIDs, resp.Rows[i].ContentID)
			}
		}
		if len(analysisReq.ContentIDs) > 0 {
			var analysed RekordboxAnalysisResult
			if u.Analyse != nil {
				analysed, err = u.Analyse(locked, analysisReq)
			} else {
				use := RekordboxAnalysisUseCase{CheckClosed: u.CheckClosed}
				var planned RekordboxAnalysisResult
				planned, err = use.Plan(locked, analysisReq)
				if err == nil {
					analysed, err = use.Apply(locked, analysisReq, planned)
				}
			}
			result.Analysis = &analysed
			if err != nil {
				return result, fmt.Errorf("import committed; analysis failed: %w", err)
			}
			for _, track := range analysed.Tracks {
				if track.Status == "failed" {
					return result, nil
				}
			}
		}
	}
	prune := playlistsync.PruneBackups(plan.BackupDir, plan.DBDir, backupPath)
	result.BackupPrune = &prune
	return result, nil
}

func sourceImportApplyRequest(plan sourceimport.Plan) bridge.SourceImportApplyRequest {
	applyReq := bridge.SourceImportApplyRequest{DBDir: plan.DBDir, AppendOnly: plan.AppendOnly, FolderPrefix: plan.TargetDir}
	for _, row := range plan.Rows {
		if !row.Changes() || plan.AppendOnly && row.Status != sourceimport.StatusImport {
			continue
		}
		applyRow := bridge.SourceImportApplyRow{
			Key:       row.ID,
			Path:      row.Path,
			CreatedAt: row.NewCreatedAt,
			StockDate: row.NewStockDate,
		}
		switch row.Status {
		case sourceimport.StatusExisting:
			applyRow.Action = bridge.SourceImportActionUpdate
			applyRow.ContentID = row.ContentID
			applyRow.ExpectedCreatedAt = row.OldCreatedAt
		case sourceimport.StatusImport:
			applyRow.Action = bridge.SourceImportActionImport
			applyRow.Tags = bridgeTags(row.Tags)
		}
		applyReq.Rows = append(applyReq.Rows, applyRow)
	}
	return applyReq
}

func (u RekordboxSourceImportUseCase) plan(ctx context.Context, req RekordboxSourceImportRequest) (sourceimport.Plan, RekordboxSourceImportBridge, error) {
	if req.Analyse {
		if err := req.validateAnalysisOptions(); err != nil {
			return sourceimport.Plan{}, nil, err
		}
	}
	cfg := req.Config
	source, err := findImportSource(cfg, req.SourceID)
	if err != nil {
		return sourceimport.Plan{}, nil, err
	}
	targetDir, err := config.ResolveTargetDir(source.TargetDir)
	if err != nil {
		return sourceimport.Plan{}, nil, fmt.Errorf("resolve target_dir for %s: %w", source.ID, err)
	}
	statePath, err := config.ResolveStateFile(cfg.Defaults.StateDir, source.StateFile)
	if err != nil {
		return sourceimport.Plan{}, nil, fmt.Errorf("resolve state_file for %s: %w", source.ID, err)
	}

	resolved, err := playlistsync.ResolveOptions(cfg, playlistsync.Options{
		RekordboxDBDir: req.DBDir,
		PythonBin:      req.PythonBin,
		PythonPath:     req.PythonPath,
		BackupDir:      req.BackupDir,
	})
	if err != nil {
		return sourceimport.Plan{}, nil, err
	}
	dbDir, err := config.ExpandPath(firstNonEmptyString(req.DBDir, resolved.RekordboxDBDir))
	if err != nil {
		return sourceimport.Plan{}, nil, fmt.Errorf("resolve Rekordbox db dir: %w", err)
	}
	backupDir, err := config.ExpandPath(resolved.BackupDir)
	if err != nil {
		return sourceimport.Plan{}, nil, fmt.Errorf("resolve backup dir: %w", err)
	}

	client, err := u.bridge(ctx, cfg, req)
	if err != nil {
		return sourceimport.Plan{}, nil, err
	}

	var tracks []sourceimport.SourceTrack
	var localNotRemote int
	if req.PhoneManifest != "" {
		tracks, err = phoneImportTracks(req, targetDir)
	} else {
		tracks, localNotRemote, err = u.sourceTracks(ctx, source, statePath, targetDir)
	}
	if err != nil {
		return sourceimport.Plan{}, nil, err
	}

	inspect, err := client.SourceImportInspect(ctx, bridge.SourceImportInspectRequest{DBDir: dbDir, FolderPrefix: targetDir})
	if err != nil {
		return sourceimport.Plan{}, nil, err
	}
	contents := make([]sourceimport.Content, 0, len(inspect.Contents))
	for _, row := range inspect.Contents {
		created, err := sourceimport.ParseTimestamp(row.CreatedAt)
		if err != nil {
			return sourceimport.Plan{}, nil, fmt.Errorf("Rekordbox track %s: %w", row.ID, err)
		}
		contents = append(contents, sourceimport.Content{
			ID:         row.ID,
			FolderPath: row.FolderPath,
			CreatedAt:  created,
			StockDate:  row.StockDate,
		})
	}

	step := req.Step
	if step == 0 {
		step = time.Second
	}
	newOnly, modeReason := true, "default"
	switch {
	case req.PhoneManifest != "":
		modeReason = "verified phone files"
	case source.Sync.AppendOnly:
		modeReason = "sync.append_only=true"
	case req.NewOnly != nil:
		newOnly, modeReason = *req.NewOnly, fmt.Sprintf("--new-only=%t", *req.NewOnly)
	case source.RekordboxImport.NewOnly != nil:
		newOnly = *source.RekordboxImport.NewOnly
		modeReason = fmt.Sprintf("rekordbox_import.new_only=%t", newOnly)
	}
	ledger, err := sourceReservations(source, statePath, dbDir)
	if err != nil {
		return sourceimport.Plan{}, nil, err
	}
	if !newOnly && len(ledger.Held()) > 0 {
		return sourceimport.Plan{}, nil, errReservedReorder
	}
	plan, err := sourceimport.BuildPlan(ctx, sourceimport.Input{
		SourceID:       source.ID,
		SourceType:     string(source.Type),
		AppendOnly:     newOnly,
		LocalNotRemote: localNotRemote,
		PlaylistURL:    output.DisplayURL(source.URL),
		TargetDir:      targetDir,
		DBDir:          dbDir,
		BackupDir:      backupDir,
		Tracks:         tracks,
		Contents:       contents,
		Reserved:       ledger.Held(), ReservedThrough: ledger.Newest(),
		ImportTime:    u.now(),
		Step:          step,
		Location:      u.Location,
		GenreOverride: req.GenreOverride,
		FileExists:    u.fileExists(),
		TagReader:     u.tagReader(),
	})
	if err != nil {
		return sourceimport.Plan{}, nil, err
	}
	plan.ModeReason = modeReason
	if req.PhoneManifest != "" {
		plan.PlaylistURL = ""
		if err := verifyPhonePlan(req, plan); err != nil {
			return sourceimport.Plan{}, nil, err
		}
	}
	if err := sourceimport.VerifyTimeline(plan.TimelineRows()); err != nil {
		return sourceimport.Plan{}, nil, fmt.Errorf("internal planning error: %w", err)
	}
	return plan, client, nil
}

func (u RekordboxSourceImportUseCase) sourceTracks(ctx context.Context, source config.Source, statePath, targetDir string) ([]sourceimport.SourceTrack, int, error) {
	var tracks []sourceimport.SourceTrack
	paths := map[string]string{}
	switch source.Type {
	case config.SourceTypeSpotify:
		order, err := u.fetchOrder(ctx, source.URL)
		if err != nil {
			return nil, 0, fmt.Errorf("read Spotify playlist order: %w", err)
		}
		state, err := u.loadState(statePath)
		if err != nil {
			return nil, 0, fmt.Errorf("read sync state: %w", err)
		}
		for id, entry := range state {
			paths[id] = entry.LocalPath
		}
		for _, item := range order {
			tracks = append(tracks, sourceimport.SourceTrack{Position: item.Position, ID: item.ID, Title: item.Title, Artist: item.Artist})
		}
	case config.SourceTypeSoundCloud:
		fetch := u.FetchSoundCloudOrder
		if fetch == nil {
			fetch = engine.FetchSoundCloudOrder
		}
		order, err := fetch(ctx, source)
		if err != nil {
			return nil, 0, fmt.Errorf("read SoundCloud order: %w", err)
		}
		load := u.LoadSoundCloudState
		if load == nil {
			load = engine.LoadSoundCloudStatePaths
		}
		paths, err = load(statePath)
		if err != nil {
			return nil, 0, fmt.Errorf("read sync state: %w", err)
		}
		for i, item := range engine.OrderSoundCloudTracks(source, order, engine.DownloadOrderOldestFirst) {
			title := item.Title
			if title == "NA" {
				title = ""
			}
			tracks = append(tracks, sourceimport.SourceTrack{Position: i + 1, ID: item.ID, Title: title})
		}
	}
	resolve := func(path string) string {
		if strings.TrimSpace(path) == "" {
			return ""
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(targetDir, path)
		}
		if fileops.IsInStagingDir(path) {
			return ""
		}
		if resolved, err := fileops.ResolveSymlinks(path); err == nil {
			if fileops.IsInStagingDir(resolved) {
				return ""
			}
			return resolved
		}
		return path
	}
	remote := map[string]bool{}
	for i := range tracks {
		remote[tracks[i].ID] = true
		tracks[i].Path = resolve(paths[tracks[i].ID])
	}
	absent := []string{}
	for id, path := range paths {
		path = resolve(path)
		if remote[id] || path == "" || !u.fileExists()(path) {
			continue
		}
		duplicate := false
		for _, seen := range absent {
			if sourceimport.SamePath(path, seen) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			absent = append(absent, path)
		}
	}
	return tracks, len(absent), nil
}

func findImportSource(cfg config.Config, id string) (config.Source, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return config.Source{}, fmt.Errorf("source id is required")
	}
	for _, source := range cfg.Sources {
		if source.ID != id {
			continue
		}
		if source.Type != config.SourceTypeSpotify && source.Type != config.SourceTypeSoundCloud {
			return config.Source{}, fmt.Errorf("source %q is %s; only Spotify and SoundCloud sources can be imported", id, source.Type)
		}
		if source.Type == config.SourceTypeSoundCloud && source.Adapter.Kind != "scdl" {
			return config.Source{}, fmt.Errorf("source %q requires adapter.kind=scdl for import; scdl-freedl capture state does not guarantee an ID-to-file mapping", id)
		}
		if strings.TrimSpace(source.StateFile) == "" {
			return config.Source{}, fmt.Errorf("source %q has no state_file", id)
		}
		return source, nil
	}
	return config.Source{}, fmt.Errorf("source %q not found in config", id)
}

// verifySourceImport checks the helper's read-back against what was sent:
// every row landed, at the planned Date Added.
func verifySourceImport(req bridge.SourceImportApplyRequest, resp bridge.SourceImportApplyResponse) error {
	if len(resp.Rows) != len(req.Rows) {
		return fmt.Errorf("post-apply verification failed: %d rows written, %d planned", len(resp.Rows), len(req.Rows))
	}
	for i, sent := range req.Rows {
		got := resp.Rows[i]
		if got.Key != sent.Key || !sourceimport.SamePath(got.Path, sent.Path) {
			return fmt.Errorf("post-apply verification failed: row %d is %s, planned %s", i+1, got.Path, sent.Path)
		}
		if got.CreatedAt != sent.CreatedAt || got.StockDate != sent.StockDate {
			return fmt.Errorf("post-apply verification failed: %s has Date Added %s/%s, planned %s/%s", got.Path, got.StockDate, got.CreatedAt, sent.StockDate, sent.CreatedAt)
		}
	}
	return nil
}

func bridgeTags(tags *sourceimport.Tags) *bridge.SourceImportTags {
	if tags == nil {
		return nil
	}
	return &bridge.SourceImportTags{
		Title:       tags.Title,
		Artist:      tags.Artist,
		Album:       tags.Album,
		Genre:       tags.Genre,
		Label:       tags.Label,
		Comment:     tags.Comment,
		Year:        tags.Year,
		TrackNo:     tags.TrackNo,
		DiscNo:      tags.DiscNo,
		DurationSec: tags.DurationSec,
		BitRateKbps: tags.BitRateKbps,
		SampleRate:  tags.SampleRate,
		BitDepth:    tags.BitDepth,
	}
}

func (u RekordboxSourceImportUseCase) bridge(ctx context.Context, cfg config.Config, req RekordboxSourceImportRequest) (RekordboxSourceImportBridge, error) {
	if u.Bridge != nil {
		return u.Bridge, nil
	}
	runtimeReq := pyruntime.Request{
		Config:         cfg,
		PythonBin:      req.PythonBin,
		PythonPath:     req.PythonPath,
		ExplicitPython: req.PythonBin != "" || req.PythonPath != "",
	}
	ensure := u.EnsureRuntime
	if ensure == nil {
		ensure = (pyruntime.Resolver{}).Ensure
	}
	rt, err := ensure(ctx, runtimeReq)
	if err != nil {
		return nil, err
	}
	return bridge.Client{PythonBin: rt.PythonBin, PythonPath: rt.PythonPath}, nil
}

func (u RekordboxSourceImportUseCase) fetchOrder(ctx context.Context, playlistURL string) ([]engine.SpotifyPlaylistTrack, error) {
	if u.FetchOrder != nil {
		return u.FetchOrder(ctx, playlistURL)
	}
	return engine.FetchSpotifyPlaylistOrder(ctx, playlistURL)
}

func (u RekordboxSourceImportUseCase) loadState(path string) (map[string]engine.SpotifyStateEntry, error) {
	if u.LoadState != nil {
		return u.LoadState(path)
	}
	return engine.LoadSpotifyStateEntries(path)
}

func (u RekordboxSourceImportUseCase) tagReader() sourceimport.TagReader {
	if u.TagReader != nil {
		return u.TagReader
	}
	return sourceimport.FFProbeTagReader{}
}

func (u RekordboxSourceImportUseCase) fileExists() func(string) bool {
	if u.FileExists != nil {
		return u.FileExists
	}
	return func(path string) bool {
		info, err := os.Stat(path)
		return err == nil && info.Mode().IsRegular()
	}
}

func (u RekordboxSourceImportUseCase) now() time.Time {
	if u.Now != nil {
		return u.Now()
	}
	return time.Now()
}

func (req RekordboxSourceImportRequest) validateAnalysisOptions() error {
	if req.AnalysisMode != "" && req.AnalysisMode != "rbxport" && req.AnalysisMode != "rekordbox" {
		return fmt.Errorf("--analysis-mode must be rbxport or rekordbox")
	}
	if req.KeyNotation != "" && req.KeyNotation != "auto" && req.KeyNotation != "classic" && req.KeyNotation != "alphanumeric" {
		return fmt.Errorf("invalid key notation")
	}
	return config.ValidateAnalysisBPMRange(req.Config.AnalysisBPMRange())
}

func (u RekordboxSourceImportUseCase) createBackup(ctx context.Context, dbDir, backupRoot string, now time.Time) (string, error) {
	if u.CreateBackup != nil {
		return u.CreateBackup(ctx, dbDir, backupRoot, now)
	}
	return playlistsync.CreateBackup(ctx, dbDir, backupRoot, now)
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func (u RekordboxSourceImportUseCase) checkImportClosed(ctx context.Context, dbDir string, allowCopy bool) error {
	if u.CheckClosed != nil {
		return u.CheckClosed(ctx, dbDir)
	}
	return playlistsync.CheckRekordboxClosedForCopy(ctx, dbDir, allowCopy)
}
