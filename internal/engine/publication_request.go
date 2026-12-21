package engine

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"

	"github.com/jaa/update-downloads/internal/config"
)

// PublicationRequest lives for one locked listing. The revision is a freshness
// check. The caller owns approval and supplies only the IDs the user selected.
type PublicationRequest struct {
	Discover      bool
	RetryPlayback bool
	source        string
	revision      string
	selected      map[string]bool
	seen          map[string]bool
	count         int
	digest        hash.Hash
	events        *json.Encoder
}

type publicationID struct {
	SpotifyID    string `json:"spotifyId,omitempty"`
	SoundCloudID string `json:"soundcloudId,omitempty"`
}

func (r *PublicationRequest) identity(id string) publicationID {
	if r.source == LikesSourceID {
		return publicationID{SoundCloudID: id}
	}
	return publicationID{SpotifyID: id}
}

func NewPublicationRequest(source config.Source, revision string, ids []string, events io.Writer) (*PublicationRequest, error) {
	r := &PublicationRequest{
		Discover: ids == nil && revision == "", source: source.ID, revision: revision,
		selected: map[string]bool{}, seen: map[string]bool{},
		digest: sha256.New(), events: json.NewEncoder(events),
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
		return errors.New("discovery changed, fetch again")
	}
	for id := range r.selected {
		if !r.seen[id] {
			return errors.New("selection contains an ineligible track")
		}
	}
	return nil
}

func (r *PublicationRequest) Selected(id string) bool { return r == nil || r.selected[id] }

func (r *PublicationRequest) Progress(id, phase string) {
	if r == nil {
		return
	}
	// A closed progress stream cannot undo an already published recording.
	_ = r.events.Encode(struct {
		Type   string `json:"type"`
		Source string `json:"sourceId"`
		publicationID
		Phase string `json:"phase"`
	}{"progress", r.source, r.identity(id), phase})
}
