package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"

	"github.com/jaa/update-downloads/internal/config"
)

var ErrDiscoveryChanged = errors.New("discovery changed, fetch again")

// PublicationRequest lives for one locked listing. The revision is a freshness
// check. The caller owns approval and supplies only the IDs the user selected.
type PublicationRequest struct {
	Discover       bool
	RetryPlayback  bool
	SaveApproval   bool // Record the approved Likes beside the worker state before transferring.
	PhoneKnown     map[string]bool
	PhoneApproved  map[string]bool
	PhoneProtected []string
	phoneApproval  func(map[string]int) error
	positions      map[string]int
	soundCloud     bool
	source         string
	revision       string
	selected       map[string]bool
	seen           map[string]bool
	count          int
	digest         hash.Hash
	events         *json.Encoder
}

type publicationID struct {
	SpotifyID    string `json:"spotifyId,omitempty"`
	SoundCloudID string `json:"soundcloudId,omitempty"`
}

func (r *PublicationRequest) identity(id string) publicationID {
	if r.soundCloud {
		return publicationID{SoundCloudID: id}
	}
	return publicationID{SpotifyID: id}
}

func NewPublicationRequest(source config.Source, revision string, ids []string, events io.Writer) (*PublicationRequest, error) {
	r := &PublicationRequest{
		Discover: ids == nil && revision == "", source: source.ID, revision: revision,
		selected: map[string]bool{}, seen: map[string]bool{}, positions: map[string]int{},
		soundCloud: source.Type == config.SourceTypeSoundCloud || source.ID == LikesSourceID,
		digest:     sha256.New(), events: json.NewEncoder(events),
	}
	if !r.Discover && (len(ids) == 0 || len(revision) != 64 || strings.Trim(revision, "0123456789abcdef") != "") {
		return nil, errors.New("expected a revision and selected tracks")
	}
	for _, id := range ids {
		if id == "" || r.selected[id] {
			return nil, errors.New("expected unique selected track IDs")
		}
		r.selected[id] = true
	}
	json.NewEncoder(r.digest).Encode([]string{source.ID, source.URL, source.TargetDir, source.StateFile})
	return r, nil
}

func (r *PublicationRequest) Observe(id, title, artist string, durationMs int, status string) error {
	r.count++
	if _, ok := r.seen[id]; ok {
		status = "repeat"
	} else {
		if r.selected[id] {
			r.positions[id] = r.count
		}
		r.seen[id] = (!r.RetryPlayback && status == "new") || (r.RetryPlayback && status == "present")
	}
	row := struct {
		Type   string `json:"type"`
		Source string `json:"sourceId"`
		publicationID
		Position int    `json:"position"`
		Title    string `json:"title"`
		Artist   string `json:"artist"`
		Duration int    `json:"durationMs"`
		Status   string `json:"status"`
	}{"row", r.source, r.identity(id), r.count, title, artist, durationMs, status}
	json.NewEncoder(r.digest).Encode(row)
	if r.Discover {
		return r.events.Encode(row)
	}
	return nil
}

func (r *PublicationRequest) Validate() error {
	revision := fmt.Sprintf("%x", r.digest.Sum(nil))
	if r.Discover {
		return r.events.Encode(map[string]any{"type": "complete", "sourceId": r.source, "count": r.count, "revision": revision})
	}
	if r.revision != revision {
		return ErrDiscoveryChanged
	}
	for id := range r.selected {
		if !r.seen[id] {
			return errors.New("selection contains an ineligible track")
		}
	}
	if r.phoneApproval != nil {
		return r.phoneApproval(r.positions)
	}
	return nil
}

func (r *PublicationRequest) ValidPhoneSource(id string) bool {
	return r != nil && r.source == id && r.PhoneKnown != nil && !r.RetryPlayback && !r.SaveApproval && (r.Discover == (len(r.selected) == 0))
}

func (r *PublicationRequest) Selected(id string) bool { return r == nil || r.selected[id] }

// Each selected ID has one sequential transfer, even if the playlist repeats
// it. The watcher stops and joins before verification or the next event.
type transferProgress struct {
	request   *PublicationRequest
	id        string
	bytes     int64
	attempted bool
}

func (r *PublicationRequest) startTransfer(id string) *transferProgress {
	// Keep progress lines below 64 KiB even with six-byte JSON escapes.
	if r == nil || len(r.source)+len(id) > 8192 {
		return nil
	}
	p := &transferProgress{request: r, id: id}
	p.emit("starting", "", 0)
	return p
}

func (p *transferProgress) watch(ctx context.Context, dir string) func() {
	if p == nil {
		return func() {}
	}
	p.attempted = true
	return watchStageGrowth(ctx, dir, func(size int64) {
		p.bytes = size
		p.emit("downloading", "", 0)
	})
}

func (p *transferProgress) finish(outcome string, verifiedSize int64) {
	if p == nil {
		return
	}
	var total int64
	if outcome == "success" && !p.attempted {
		outcome = "present"
	}
	if outcome == "success" && p.bytes == verifiedSize {
		total = verifiedSize
	}
	p.emit("finished", outcome, total)
}

func (p *transferProgress) emit(phase, outcome string, total int64) {
	// Only projected fields are safe to send. A closed progress stream cannot
	// undo a verified recording.
	_ = p.request.events.Encode(struct {
		Type   string `json:"type"`
		Source string `json:"sourceId"`
		publicationID
		Phase   string `json:"phase"`
		Outcome string `json:"outcome,omitempty"`
		Bytes   int64  `json:"bytes,omitempty"`
		Total   int64  `json:"totalBytes,omitempty"`
	}{"progress", p.request.source, p.request.identity(p.id), phase, outcome, p.bytes, total})
}
