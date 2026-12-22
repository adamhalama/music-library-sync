package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/fileops"
)

const likesApprovalVersion = 1

var syncExistingFn = fileops.SyncExisting

// LikesApproval freezes one validated worker selection before its first
// transfer. It keeps the complete feed, so a selected Like that fails to
// download still has a known position. Digest identifies the batch and detects
// changed contents. It does not prove who created the file.
type LikesApproval struct {
	Version  int    `json:"version"`
	SourceID string `json:"sourceId"`
	URL      string `json:"url"`
	Library  string `json:"library"`
	Revision string `json:"revision"`
	// Feed is the complete listing, newest first. Tracks holds the approved
	// IDs, oldest first, with their one-based positions in Feed.
	Feed   []string       `json:"feed"`
	Tracks []ApprovedLike `json:"tracks"`
	Digest string         `json:"digest"`
}

type ApprovedLike struct {
	SoundCloudID string `json:"soundcloudId"`
	Position     int    `json:"position"`
}

func (a LikesApproval) digest() string {
	a.Digest = ""
	data, _ := json.Marshal(a) // Strings and integers always marshal.
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (a LikesApproval) Validate() error {
	invalid := errors.New("invalid or altered Likes approval")
	if a.Version != likesApprovalVersion || a.SourceID != LikesSourceID || !likesURL.MatchString(a.URL) ||
		!filepath.IsAbs(a.Library) || filepath.Clean(a.Library) != a.Library ||
		len(a.Revision) != 64 || strings.Trim(a.Revision, "0123456789abcdef") != "" ||
		len(a.Tracks) == 0 || a.Digest != a.digest() {
		return invalid
	}
	first := make(map[string]int, len(a.Feed))
	for i, id := range a.Feed {
		if !validLikeID(id) || id[0] == '0' {
			return invalid
		}
		if first[id] == 0 {
			first[id] = i + 1
		}
	}
	previous := len(a.Feed) + 1
	for _, track := range a.Tracks {
		if track.Position <= 0 || track.Position >= previous || first[track.SoundCloudID] != track.Position {
			return invalid
		}
		previous = track.Position
	}
	return nil
}

// ReadLikesApproval accepts only the exact bytes the worker writes, so an
// unknown, repeated or reordered field cannot hide in the file.
func ReadLikesApproval(path string) (LikesApproval, error) {
	var a LikesApproval
	info, err := os.Lstat(path)
	if err != nil {
		return a, err
	}
	if !info.Mode().IsRegular() {
		return a, errors.New("Likes approval must be a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return a, err
	}
	defer f.Close()
	const limit = 16 << 20
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return a, err
	}
	if len(data) > limit || json.Unmarshal(data, &a) != nil {
		return LikesApproval{}, errors.New("invalid or altered Likes approval")
	}
	if canonical, err := json.Marshal(a); err != nil || !bytes.Equal(canonical, data) {
		return LikesApproval{}, errors.New("invalid or altered Likes approval")
	}
	return a, a.Validate()
}

// saveApproval runs under the source lock, after the selection matched a
// complete verified listing and before any selected track is transferred.
func (p *likesPublication) saveApproval(ctx context.Context, r *PublicationRequest) error {
	a := LikesApproval{Version: likesApprovalVersion, SourceID: LikesSourceID, URL: p.url, Library: p.library, Revision: r.revision, Feed: p.feedOrder}
	seen := map[string]bool{}
	for i, id := range p.feedOrder {
		if r.selected[id] && !seen[id] {
			seen[id] = true
			a.Tracks = append([]ApprovedLike{{SoundCloudID: id, Position: i + 1}}, a.Tracks...)
		}
	}
	a.Digest = a.digest()
	if len(a.Tracks) != len(r.selected) {
		return errors.New("selection differs from the Likes listing")
	}
	if err := errors.Join(a.Validate(), ctx.Err()); err != nil {
		return err
	}
	data, err := json.Marshal(a)
	if err != nil {
		return err
	}
	path := p.path + "." + a.Digest + ".approval.json"
	if err := fileops.CreateDurable(path, data); errors.Is(err, os.ErrExist) {
		// The name contains the digest. An earlier interrupted run can only
		// have left these same bytes.
		if saved, err := ReadLikesApproval(path); err != nil || saved.Digest != a.Digest {
			return errors.New("Likes approval path is occupied")
		}
		if err := syncExistingFn(path); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := p.initializeRecord(); err != nil {
		return err
	}
	// The file is authoritative. As with progress, a closed stream is harmless.
	_ = r.events.Encode(map[string]string{"type": "approval", "sourceId": LikesSourceID, "digest": a.Digest})
	return nil
}

// initializeRecord gives a first approval the two files its import needs, even
// when every transfer then fails. It never changes an existing file.
func (p *likesPublication) initializeRecord() error {
	record, err := json.Marshal(likesRecord{URL: p.url, Library: p.library, Files: map[string]VerifiedMedia{}})
	if err != nil {
		return err
	}
	for _, file := range []struct {
		path string
		data []byte
	}{{p.path + ".verified.json", record}, {p.path, nil}} {
		err := fileops.CreateDurable(file.path, file.data)
		if errors.Is(err, os.ErrExist) {
			// load already checked the contents. A dangling link fails here.
			err = syncExistingFn(file.path)
		}
		if err != nil {
			return fmt.Errorf("prepare the Likes publication record: %w", err)
		}
	}
	return nil
}

// LikesURL returns the exact listing address of a Likes source.
func LikesURL(source config.Source) (string, error) {
	address := effectiveSoundCloudListURL(source)
	if source.ID != LikesSourceID || source.Type != config.SourceTypeSoundCloud || source.Adapter.Kind != "scdl" || !likesURL.MatchString(address) {
		return "", fmt.Errorf("source %q must be a SoundCloud Likes source using scdl", LikesSourceID)
	}
	return address, nil
}

// VerifiedLikes is the committed part of a worker's publication record.
type VerifiedLikes struct {
	Files map[string]VerifiedMedia
	Order []string // newest first
}

// LoadVerifiedLikes reads a worker's .scdl state and the verified record
// beside it. It never recovers an intent or writes either file.
func LoadVerifiedLikes(statePath, address, library string) (VerifiedLikes, error) {
	likes := VerifiedLikes{Files: map[string]VerifiedMedia{}}
	if _, err := os.Stat(statePath + ".verified.json"); err != nil {
		return likes, fmt.Errorf("verified Likes record: %w", err)
	}
	p := &likesPublication{library: library, path: statePath, url: address, files: map[string]VerifiedMedia{}}
	if err := p.load(nil); err != nil {
		return likes, err
	}
	committed, err := ParseSoundCloudStateRows(p.state)
	if err != nil {
		return likes, err
	}
	owners := map[string]bool{}
	for id := range committed {
		file := p.files[id]
		key := likePathKey(file.Path)
		if owners[key] {
			return likes, errors.New("multiple SoundCloud IDs for one verified file")
		}
		owners[key] = true
		likes.Files[id] = file
	}
	for _, id := range p.order {
		if _, ok := likes.Files[id]; ok {
			likes.Order = append(likes.Order, id)
		}
	}
	return likes, nil
}

// VerifyIn returns the file's path below root after checking its size and
// digest. No path component below root may be a symlink.
func (m VerifiedMedia) VerifyIn(root string) (string, error) {
	path, err := (downloadStage{dir: root}).regularPath(m.Path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	sum, err := hashVerifiedStageFile(path, m.Path)
	if err != nil {
		return "", err
	}
	if info.Size() != m.Size || sum != m.SHA256 {
		return "", errors.New("file differs from its verified size or digest")
	}
	return path, nil
}
