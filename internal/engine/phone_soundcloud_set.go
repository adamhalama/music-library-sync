package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	phoneSetURL    = regexp.MustCompile(`^(https://soundcloud\.com/[A-Za-z0-9_-]+/sets/[A-Za-z0-9_-]+)(?:/(s-[A-Za-z0-9_-]+))?/?$`)
	phoneSetSecret = regexp.MustCompile(`^s-[A-Za-z0-9_-]+$`)
	errSetListing  = errors.New("could not verify the complete SoundCloud set")
)

type phoneSetTrack struct {
	ID           uint64 `json:"id"`
	Kind         string `json:"kind"`
	Title        string `json:"title"`
	Duration     int    `json:"duration"`
	FullDuration int    `json:"full_duration"`
	Sharing      string `json:"sharing"`
	Secret       string `json:"secret_token"`
	State        string `json:"state"`
	Policy       string `json:"policy"`
	Streamable   bool   `json:"streamable"`
	User         struct {
		Name string `json:"username"`
	} `json:"user"`
}

func (t phoneSetTrack) id() string { return strconv.FormatUint(t.ID, 10) }

func (t phoneSetTrack) status() string {
	switch {
	case t.Duration > SoundCloudMaxTrackSeconds*1000 || t.FullDuration > SoundCloudMaxTrackSeconds*1000:
		return "long"
	case t.Duration <= 0 || t.FullDuration <= 0 || t.Duration-t.FullDuration > 1000 || t.FullDuration-t.Duration > 1000,
		t.Kind != "track" || strings.TrimSpace(t.Title) == "" || !t.Streamable || t.State != "finished",
		t.Policy != "ALLOW" && t.Policy != "MONETIZE",
		t.Sharing != "public" && !(t.Sharing == "private" && phoneSetSecret.MatchString(t.Secret)):
		return "unknown"
	}
	return "new"
}

// Resolve establishes membership and order. The tracks endpoint supplies
// metadata even when the playlist contains only provider IDs.
func phoneSetListing(ctx context.Context, address, clientID string) ([]phoneSetTrack, error) {
	match := phoneSetURL.FindStringSubmatch(address)
	if match == nil {
		return nil, errSetListing
	}
	client := soundCloudMembershipClient(20 * time.Second)
	get := func(path string, query url.Values, dest any) error {
		query.Set("client_id", clientID)
		body, err := fetchSoundCloudMembershipResource(ctx, client, "https://api-v2.soundcloud.com/"+path+"?"+query.Encode())
		if err != nil || json.Unmarshal(body, dest) != nil {
			return errSetListing
		}
		return nil
	}
	var set struct {
		ID        uint64                      `json:"id"`
		Kind      string                      `json:"kind"`
		Permalink string                      `json:"permalink_url"`
		Secret    string                      `json:"secret_token"`
		Count     *int                        `json:"track_count"`
		Tracks    []soundCloudMembershipTrack `json:"tracks"`
	}
	if get("resolve", url.Values{"url": {strings.TrimSuffix(address, "/")}}, &set) != nil ||
		set.ID == 0 || set.Kind != "playlist" || set.Secret != "" && set.Secret != match[2] ||
		(strings.TrimSuffix(set.Permalink, "/") != strings.TrimSuffix(address, "/") &&
			!(strings.TrimSuffix(set.Permalink, "/") == match[1] && set.Secret == match[2])) ||
		set.Tracks == nil || set.Count == nil || *set.Count != len(set.Tracks) {
		return nil, errSetListing
	}
	metadata := make(map[uint64]phoneSetTrack)
	var ids []string
	for _, member := range set.Tracks {
		if member.ID == 0 || member.Kind != "" && member.Kind != "track" {
			return nil, errSetListing
		}
		if _, seen := metadata[member.ID]; !seen {
			metadata[member.ID] = phoneSetTrack{ID: member.ID}
			ids = append(ids, strconv.FormatUint(member.ID, 10))
		}
	}
	for len(ids) != 0 {
		n := min(50, len(ids))
		query := url.Values{"ids": {strings.Join(ids[:n], ",")}}
		if match[2] != "" {
			query.Set("playlistId", strconv.FormatUint(set.ID, 10))
			query.Set("playlistSecretToken", match[2])
		}
		var tracks []phoneSetTrack
		if get("tracks", query, &tracks) != nil || tracks == nil || len(tracks) > n {
			return nil, errSetListing
		}
		pending := make(map[string]bool, n)
		for _, id := range ids[:n] {
			pending[id] = true
		}
		for _, track := range tracks {
			if !pending[track.id()] || track.Kind != "track" {
				return nil, errSetListing
			}
			delete(pending, track.id())
			metadata[track.ID] = track
		}
		ids = ids[n:]
	}
	rows := make([]phoneSetTrack, 0, len(set.Tracks))
	for _, member := range set.Tracks {
		t := metadata[member.ID]
		for _, field := range []string{t.Title, t.User.Name} {
			if strings.Contains(field, clientID) || match[2] != "" && strings.Contains(field, match[2]) ||
				t.Secret != "" && strings.Contains(field, t.Secret) || strings.Contains(strings.ToLower(field), "soundcloud.com/") {
				return nil, errSetListing
			}
		}
		rows = append(rows, t)
	}
	return rows, nil
}
