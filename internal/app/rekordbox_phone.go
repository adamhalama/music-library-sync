package app

import (
	"errors"
	"path/filepath"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/rekordbox/sourceimport"
)

var errPhoneImport = errors.New("phone import is restricted to verified new recordings")

func phoneImportTracks(req RekordboxSourceImportRequest, target string) ([]sourceimport.SourceTrack, error) {
	if req.AllowRunningOnCopy || req.GenreOverride != "" || !req.Analyse || req.NewOnly != nil && !*req.NewOnly {
		return nil, errPhoneImport
	}
	source, err := engine.PhoneSource(req.Config, req.SourceID)
	if err != nil {
		return nil, err
	}
	root, err := config.ResolveTargetDir(source.TargetDir)
	if err != nil || root != target {
		return nil, errPhoneImport
	}
	files, err := engine.VerifiedPhoneImports(req.Config, source, req.PhoneManifest)
	if err != nil {
		return nil, err
	}
	tracks := make([]sourceimport.SourceTrack, 0, len(files))
	for _, f := range files {
		tracks = append(tracks, sourceimport.SourceTrack{Position: f.Position, ID: f.ID, Path: filepath.Join(target, f.Path)})
	}
	return tracks, nil
}

// Recheck the file bindings after taking the backup. A second plan built
// from changed input must never authorize the original plan's writes.
func verifyPhonePlan(req RekordboxSourceImportRequest, plan sourceimport.Plan) error {
	tracks, err := phoneImportTracks(req, plan.TargetDir)
	if err != nil || !plan.AppendOnly || plan.SourceID != req.SourceID || len(tracks) != len(plan.Rows) || plan.Summary.DateChanges != 0 {
		return errPhoneImport
	}
	paths := map[string]string{}
	for _, t := range tracks {
		paths[t.ID] = t.Path
	}
	for _, r := range plan.Rows {
		if r.Path == "" || r.Path != paths[r.ID] || !(r.Status == sourceimport.StatusImport || r.Status == sourceimport.StatusExisting && !r.Changes()) {
			return errPhoneImport
		}
		delete(paths, r.ID)
	}
	return nil
}
