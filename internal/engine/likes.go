package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/jaa/update-downloads/internal/config"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const LikesSourceID = "soundcloud-likes"

type LikesResult struct {
	SourceID string       `json:"sourceId"`
	Tracks   []LikeResult `json:"tracks"`
}

type LikeResult struct {
	SoundCloudID string `json:"soundcloudId"`
	Position     int    `json:"position"`
	Title        string `json:"title"`
	Artist       string `json:"artist"`
	Outcome      string `json:"outcome"`
	Publication  string `json:"publication"`
	Playback     string `json:"playback"`
	Relative     string `json:"-"`
	SHA256       string `json:"-"`
}

type LikesJob struct {
	publication   *likesPublication
	request       *PublicationRequest
	Source        config.Source
	ExpectedCount *int // Independent Likes count. A missing count cannot establish completeness.
	Scratch       string
	State         []byte
	Download      func(context.Context, config.Source) error
	PublishTrack  func(ctx context.Context, scratch, library, sourceID, relative, sha256Hex string) (bool, error)
}

var likesURL = regexp.MustCompile(`^https://soundcloud\.com/[a-zA-Z0-9_-]+/likes/?$`)
var likeURL = regexp.MustCompile(`^https://soundcloud\.com/[a-zA-Z0-9_-]+/[a-zA-Z0-9_-]+/?$`)

// Run requires the source lock from before the scdl state snapshot through
// recording published identities. Download operates only on the supplied
// disposable source. PublishTrack verifies an existing destination on a no-op.
func (j LikesJob) Run(ctx context.Context) (LikesResult, error) {
	s := j.Source
	args := s.Adapter.ExtraArgs
	likesMode := len(args) == 0 || len(args) == 1 && args[0] == "-f"
	if s.ID != LikesSourceID || !s.Enabled || s.Type != config.SourceTypeSoundCloud ||
		s.Adapter.Kind != "scdl" || s.Sync.AppendOnly || !likesMode ||
		!likesURL.MatchString(effectiveSoundCloudListURL(s)) || j.Download == nil || j.PublishTrack == nil {
		return LikesResult{}, errors.New("expected an enabled SoundCloud Likes source and isolated downloader and publisher")
	}
	root := s.TargetDir
	if j.publication != nil {
		root = j.publication.library
		if s.TargetDir != filepath.Join(root, s.ID) {
			return LikesResult{}, errors.New("invalid Likes publication root")
		}
	}
	if err := checkLikesRoots(j.Scratch, root); err != nil {
		return LikesResult{}, err
	}
	state, err := ParseSoundCloudStateRows(j.State)
	if err != nil {
		return LikesResult{}, err
	}
	owners := map[string]string{}
	for id, paths := range state {
		if len(paths) != 1 {
			return LikesResult{}, errors.New("ambiguous SoundCloud state")
		}
		rel, err := likeRelative(s.TargetDir, paths[0])
		if err != nil {
			return LikesResult{}, err
		}
		key := likePathKey(rel)
		if _, ok := owners[key]; ok {
			return LikesResult{}, errors.New("multiple SoundCloud IDs for one file")
		}
		owners[key] = id
		paths[0] = rel
	}
	// A guest listing must not pick up a local scdl sign-in.
	ctx = context.WithValue(ctx, soundCloudSignInKey{}, soundCloudSignIn{})
	ctx = context.WithValue(ctx, completeSoundCloudListKey{}, true)
	tracks, err := enumerateSoundCloudTracks(ctx, s)
	if err != nil {
		return LikesResult{}, err
	}
	if j.publication != nil {
		if err := verifySoundCloudMembership(ctx, effectiveSoundCloudListURL(s), tracks); err != nil {
			return LikesResult{}, err
		}
	} else if j.ExpectedCount == nil || len(tracks) != *j.ExpectedCount {
		return LikesResult{}, errIncompleteSoundCloudList
	}
	if j.publication != nil || j.request != nil {
		for _, t := range tracks {
			if err := validateStageLikeTrack(t); err != nil && t.URL != "" && t.URL != "NA" {
				return LikesResult{}, err
			}
		}
	}
	var probed map[string]float64
	if j.request != nil {
		if j.publication != nil {
			// A pending intent can own a name even before its final link exists.
			for id, file := range j.publication.files {
				key := likePathKey(file.Path)
				if owner := owners[key]; owner != "" && owner != id {
					return LikesResult{}, errors.New("ambiguous pending Likes path")
				}
				owners[key] = id
			}
		}
		probed, err = j.observeLikes(ctx, tracks, state)
		if err != nil || j.request.Discover {
			return LikesResult{}, err
		}
	}
	if j.publication != nil && (j.request == nil || !j.request.RetryPlayback) {
		j.publication.setFeedOrder(OrderSoundCloudTracks(s, tracks, DownloadOrderNewestFirst))
		if j.request == nil {
			if err := ctx.Err(); err != nil {
				return LikesResult{}, err
			}
			if err := j.publication.reconcileFull(); err != nil {
				return LikesResult{}, err
			}
		}
		if j.request != nil && j.request.SaveApproval {
			if err := j.publication.saveApproval(ctx, j.request); err != nil {
				return LikesResult{}, err
			}
		}
	}
	result := LikesResult{SourceID: s.ID, Tracks: make([]LikeResult, 0, len(tracks))}
	positions := make(map[string]int, len(tracks))
	for i, t := range tracks {
		if !j.request.Selected(t.ID) {
			continue
		}
		positions[t.ID] = len(result.Tracks)
		result.Tracks = append(result.Tracks, LikeResult{
			SoundCloudID: t.ID, Position: i + 1, Title: t.Title, Artist: t.Artist,
			Outcome: "failed", Publication: "unpublished", Playback: "unavailable",
		})
	}
	var failures []error
	for _, track := range OrderSoundCloudTracks(s, tracks, DownloadOrderOldestFirst) {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if !j.request.Selected(track.ID) {
			continue
		}
		row := &result.Tracks[positions[track.ID]]
		if j.request != nil && j.request.RetryPlayback {
			file := j.publication.files[track.ID]
			if err := j.publication.recoverFile(file); err != nil {
				return LikesResult{}, err
			}
			row.Relative, row.SHA256 = file.Path, file.SHA256
			row.Outcome, row.Publication, row.Playback = "present", "published", "pending"
			continue
		}
		progress := j.request.startTransfer(track.ID)
		err := j.process(ctx, track, state[track.ID], owners, row, probed[track.ID], progress)
		outcome := row.Outcome
		var verifiedSize int64
		if outcome == "new" || outcome == "present" {
			outcome = "success"
			if j.publication != nil {
				verifiedSize = j.publication.files[track.ID].Size
			}
		}
		progress.finish(outcome, verifiedSize)
		if err != nil {
			failures = append(failures, fmt.Errorf("SoundCloud Like %s: %w", track.ID, err))
			if isLikeInterruptErr(err) {
				break
			}
		}
	}
	return result, errors.Join(append(failures, ctx.Err())...)
}

func (j LikesJob) observeLikes(ctx context.Context, tracks []SoundCloudRemoteTrack, state map[string][]string) (map[string]float64, error) {
	durations := make(map[string]float64, len(tracks))
	for i := range tracks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		t := &tracks[i]
		status, ms := "present", 0
		if t.URL == "" || t.URL == "NA" {
			status = "unknown"
		} else if len(state[t.ID]) == 0 {
			seconds, title := lookupSoundCloudTrackDurationFn(ctx, *t)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if title != "" && title != "NA" {
				t.Title = title
			}
			status = "unknown"
			if seconds > 0 && seconds <= float64(math.MaxInt32)/1000 {
				ms = int(math.Ceil(seconds * 1000))
				status = "new"
				if seconds > SoundCloudMaxTrackSeconds {
					status = "long"
				}
			}
			durations[t.ID] = seconds
		}
		if err := j.request.Observe(t.ID, t.Title, t.Artist, ms, status); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return durations, j.request.Validate()
}

func (j LikesJob) process(ctx context.Context, t SoundCloudRemoteTrack, paths []string, owners map[string]string, row *LikeResult, duration float64, progress *transferProgress) error {
	if len(paths) > 0 {
		rel := paths[0]
		sum, err := presentLike(j.Source.TargetDir, rel)
		if err != nil {
			return err
		}
		if j.publication != nil && j.publication.files[t.ID].SHA256 != sum {
			return errors.New("published Like changed")
		}
		row.Relative, row.SHA256 = rel, sum
		row.Outcome, row.Publication, row.Playback = "present", "published", "pending"
		return nil
	}
	if err := validateStageLikeTrack(t); err != nil {
		return err
	}
	if j.request == nil {
		var title string
		duration, title = lookupSoundCloudTrackDurationFn(ctx, t)
		if title != "" && title != "NA" {
			row.Title = title
		}
	}
	if duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) {
		return errors.New("could not verify SoundCloud duration")
	}
	if duration > SoundCloudMaxTrackSeconds {
		row.Outcome = "skipped"
		return nil
	}
	if j.request != nil {
		recovered, err := j.recoverVerifiedLike(ctx, t.ID, owners, row)
		if err != nil || recovered {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(j.Scratch, stagePrefix(j.Source.ID))
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	rel, sum, err := stageLike(ctx, dir, t, func(ctx context.Context, source config.Source) error {
		stop := progress.watch(ctx, dir)
		defer stop()
		return j.Download(ctx, source)
	})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key := likePathKey(rel)
	if owner := owners[key]; owner != "" && owner != t.ID {
		return errors.New("SoundCloud filename already belongs to another ID")
	}
	var added bool
	if j.publication != nil {
		previous := likePathKey(j.publication.files[t.ID].Path)
		added, err = j.publishVerifiedLike(ctx, t.ID, dir, rel, sum, duration)
		if err == nil && previous != key && owners[previous] == t.ID {
			delete(owners, previous)
		}
	} else {
		added, err = j.PublishTrack(ctx, dir, j.Source.TargetDir, j.Source.ID, rel, sum)
	}
	if err != nil {
		return err
	}
	actual, err := presentLike(j.Source.TargetDir, rel)
	if err != nil || actual != sum {
		return errors.New("published SoundCloud media does not match staged bytes")
	}
	row.Relative, row.SHA256 = rel, sum
	row.Outcome, row.Publication, row.Playback = "present", "published", "pending"
	owners[key] = t.ID
	if added {
		row.Outcome = "new"
	}
	return nil
}

func likePathKey(rel string) string { return norm.NFC.String(cases.Fold().String(rel)) }

func likeRelative(root, path string) (string, error) {
	if hasParentTraversal(path) || filepath.Clean(path) != path || !isMediaExt(strings.ToLower(filepath.Ext(path))) || strings.Contains(path, "\\") {
		return "", errors.New("invalid SoundCloud media path")
	}
	if filepath.IsAbs(path) {
		var err error
		path, err = filepath.Rel(root, path)
		if err != nil {
			return "", err
		}
	}
	if !validStagePath(path) {
		return "", errors.New("unsafe SoundCloud media path")
	}
	return path, nil
}

func presentLike(root, rel string) (string, error) {
	name, err := (downloadStage{dir: root}).regularPath(rel)
	if err != nil {
		return "", err
	}
	return hashVerifiedStageFile(name, rel)
}

func checkLikesRoots(scratch, library string) error {
	for _, root := range []string{scratch, library} {
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil || !filepath.IsAbs(root) || resolved != root {
			return errors.New("expected absolute, canonical Likes directories")
		}
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			return errors.New("invalid Likes directory")
		}
	}
	for _, pair := range [][2]string{{scratch, library}, {library, scratch}} {
		root, err := os.Stat(pair[0])
		if err != nil {
			return err
		}
		for p := pair[1]; ; p = filepath.Dir(p) {
			info, err := os.Stat(p)
			if err != nil {
				return err
			}
			if os.SameFile(root, info) {
				return errors.New("overlapping Likes directories")
			}
			if p == filepath.Dir(p) {
				break
			}
		}
	}
	return nil
}
