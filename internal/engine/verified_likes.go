package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/config"
)

// ErrLikeDestinationConflict means a different file or filename alias
// occupies an uncommitted Like's destination.
var ErrLikeDestinationConflict = errors.New("Likes destination contains different bytes")

type likesPublication struct {
	library, path, url string
	files              map[string]VerifiedMedia
	state              []byte
	recoverFile        func(context.Context, VerifiedMedia) error
	fatal              error
	recovered          bool
}

type likesRecord struct {
	URL     string                   `json:"url"`
	Library string                   `json:"library"`
	Files   map[string]VerifiedMedia `json:"files"`
}

// WithVerifiedLikes holds the normal scdl lock through the scan. The configured
// target is private scratch. State paths are relative to the published source.
func (s *Syncer) WithVerifiedLikes(ctx context.Context, cfg config.Config, source config.Source, request *PublicationRequest,
	publish func(context.Context, string, string, string, string, string) (bool, error),
	recoverFile func(context.Context, string, string, string) error, finish func(LikesResult, map[string]VerifiedMedia) error) error {
	if cfg.LibrarySync == nil || cfg.LibrarySync.Root == "" || recoverFile == nil || source.ID != LikesSourceID || cfg.LibrarySync.PublishSource != source.ID {
		return errors.New("unexpected Likes publication destination")
	}
	library := cfg.LibrarySync.Root
	adapter := s.Registry["scdl"]
	if adapter == nil || s.Runner == nil || !soundCloudSignInStillAnonymous(source) {
		return errors.New("Likes publication requires guest scdl")
	}
	path, err := resolveStageStatePath(source, cfg.Defaults)
	if err != nil || path != filepath.Join(cfg.Defaults.StateDir, source.StateFile) {
		return errors.New("invalid Likes state path")
	}
	lock, busy, err := trySourceLock(path + ".lock")
	if busy {
		return errors.New("source is already syncing")
	}
	if err != nil {
		return err
	}
	defer lock.release()
	if lock.inherited != nil {
		ctx = context.WithValue(ctx, sourceLockContextKey{}, lock.inherited)
	}
	p := &likesPublication{library: library, path: path, url: effectiveSoundCloudListURL(source), files: map[string]VerifiedMedia{}}
	job := LikesJob{Source: source, Scratch: source.TargetDir, PublishTrack: publish, publication: p, request: request}
	job.Source.TargetDir = filepath.Join(library, source.ID)
	var loadRecover func(VerifiedMedia) error
	if request == nil {
		loadRecover = func(file VerifiedMedia) error { return recoverFile(ctx, library, file.Path, file.SHA256) }
	} else {
		p.recoverFile = func(ctx context.Context, file VerifiedMedia) error { return recoverFile(ctx, library, file.Path, file.SHA256) }
	}
	if err := p.load(loadRecover); err != nil {
		return err
	}
	job.State = p.state
	job.Download = func(ctx context.Context, track config.Source) error {
		if !soundCloudSignInStillAnonymous(track) {
			return errors.New("unexpected scdl sign-in")
		}
		track.Adapter.SCDLNames = source.Adapter.SCDLNames
		spec, err := adapter.BuildExecSpec(track, cfg.Defaults, time.Duration(cfg.Defaults.CommandTimeoutSeconds)*time.Second)
		if err != nil {
			return err
		}
		result := s.Runner.Run(ctx, spec)
		if result.Interrupted {
			return ErrInterrupted
		}
		if result.Err != nil || result.ExitCode != 0 || result.TimedOut {
			return errors.New("scdl failed")
		}
		return nil
	}
	result, err := job.Run(ctx)
	if p.fatal != nil {
		return p.fatal
	}
	if result.SourceID == "" || isLikeInterruptErr(err) {
		return err
	}
	// A complete listing has a row for each individual failure.
	if p.recovered {
		if err := savePublicationFile(p.path, p.state); err != nil {
			return err
		}
	}
	return finish(result, p.files)
}

func (p *likesPublication) load(recoverFile func(VerifiedMedia) error) error {
	data, err := os.ReadFile(p.path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		return errors.New("incomplete Likes state")
	}
	p.state = data
	rows, err := ParseSoundCloudStateRows(data)
	if err != nil {
		return err
	}
	invalid := errors.New("invalid or unrelated Likes publication state")
	recordData, err := os.ReadFile(p.path + ".verified.json")
	if err == nil {
		var r likesRecord
		if json.Unmarshal(recordData, &r) != nil || r.URL != p.url || r.Library != p.library || r.Files == nil {
			return invalid
		}
		p.files = r.Files
	} else if !os.IsNotExist(err) {
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		id := parseSoundCloudArchiveLineID(line)
		if id == "" || len(rows[id]) != 1 || line != "soundcloud "+id+" "+p.files[id].Path {
			return invalid
		}
	}
	for id, file := range p.files {
		if id == "" || strings.Trim(id, "0123456789") != "" || !validLikesPath(file.Path) || len(file.SHA256) != 64 || strings.Trim(file.SHA256, "0123456789abcdef") != "" || file.Size <= 0 {
			return invalid
		}
	}
	if recoverFile == nil {
		return nil
	}
	for id, file := range p.files {
		if len(rows[id]) != 0 {
			continue
		}
		// The intent was synced before linking. Recover a link only when its
		// published bytes match. A failed install never claims another file.
		if err := recoverFile(file); err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrLikeDestinationConflict) {
				delete(p.files, id)
				continue
			}
			return err
		}
		p.recovered = true
		p.state = fmt.Appendf(p.state, "soundcloud %s %s\n", id, file.Path)
	}
	return nil
}

func (j LikesJob) recoverVerifiedLike(ctx context.Context, id string, owners idSet, row *LikeResult) (bool, error) {
	p := j.publication
	if p == nil || p.recoverFile == nil {
		return false, nil
	}
	file, ok := p.files[id]
	if !ok {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	key := likePathKey(file.Path)
	if _, owned := owners[key]; owned {
		delete(p.files, id)
		if saveErr := p.saveRecord(); saveErr != nil {
			p.fatal = saveErr
			return false, ErrInterrupted
		}
		return false, nil
	}
	if err := p.recoverFile(ctx, file); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrLikeDestinationConflict) {
			delete(p.files, id)
			if saveErr := p.saveRecord(); saveErr != nil {
				p.fatal = saveErr
				return false, ErrInterrupted
			}
			return false, nil
		}
		if isLikeInterruptErr(err) {
			return false, err
		}
		p.fatal = err
		return false, ErrInterrupted
	}
	actual, err := presentLike(j.Source.TargetDir, file.Path)
	if err != nil || actual != file.SHA256 {
		p.fatal = errors.New("published Like changed")
		return false, ErrInterrupted
	}
	p.state = fmt.Appendf(p.state, "soundcloud %s %s\n", id, file.Path)
	if err := savePublicationFile(p.path, p.state); err != nil {
		p.fatal = err
		return false, ErrInterrupted
	}
	owners[key] = struct{}{}
	row.Relative, row.SHA256 = file.Path, file.SHA256
	row.Outcome, row.Publication, row.Playback = "present", "published", "pending"
	return true, nil
}

func validLikesPath(rel string) bool {
	return validPublicationPath(rel) || (strings.EqualFold(filepath.Ext(rel), ".m4a") && safePublicationPath(rel))
}

func (j LikesJob) publishVerifiedLike(ctx context.Context, id, dir, rel, sum string, seconds float64) (bool, error) {
	p := j.publication
	if !validLikesPath(rel) {
		return false, errors.New("unsupported Likes media")
	}
	var file VerifiedMedia
	var err error
	stage := downloadStage{dir: dir}
	duration := time.Duration(seconds * float64(time.Second))
	if strings.EqualFold(filepath.Ext(rel), ".m4a") {
		file, err = verifyLikesM4A(ctx, stage, rel, duration)
	} else {
		file, err = verifyAudio(ctx, stage, rel, duration, func(spotifyMigrationLocal) bool { return true })
	}
	if err != nil || file.SHA256 != sum {
		return false, errors.New("invalid Likes audio")
	}
	p.files[id] = file
	if err := p.saveRecord(); err != nil {
		p.fatal = err
		return false, ErrInterrupted
	}
	added, err := j.PublishTrack(ctx, dir, p.library, j.Source.ID, rel, sum)
	if err != nil {
		if added {
			p.fatal = errors.New("interrupted Likes publication")
			return false, ErrInterrupted
		}
		delete(p.files, id)
		if saveErr := p.saveRecord(); saveErr != nil {
			p.fatal = saveErr
			return false, ErrInterrupted
		}
		return false, err
	}
	p.state = fmt.Appendf(p.state, "soundcloud %s %s\n", id, rel)
	if err := savePublicationFile(p.path, p.state); err != nil {
		p.fatal = err
		return false, ErrInterrupted
	}
	p.recovered = false
	return added, nil
}

func (p *likesPublication) saveRecord() error {
	data, err := json.Marshal(likesRecord{URL: p.url, Library: p.library, Files: p.files})
	if err != nil {
		return err
	}
	return savePublicationFile(p.path+".verified.json", data)
}
