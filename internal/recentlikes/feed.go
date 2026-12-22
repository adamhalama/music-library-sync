package recentlikes

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
)

const (
	apiBase     = "https://api-v2.soundcloud.com"
	guestPage   = "https://soundcloud.com/discover"
	pageSize    = 100
	maxDuration = int64(engine.SoundCloudMaxTrackSeconds) * 1000

	// SoundCloud's two lengths for a complete track differ by some milliseconds.
	durationRounding = 1000
)

// track holds the fields that identify a track and its download permission.
// Two copies must be equal before a transfer.
type track struct {
	Kind             string      `json:"kind"`
	ID               uint64      `json:"id"`
	Title            string      `json:"title"`
	Permalink        string      `json:"permalink_url"`
	Duration         int64       `json:"duration"`
	FullDuration     json.Number `json:"full_duration,omitempty"` // Empty if not provided.
	Downloadable     bool        `json:"downloadable"`
	HasDownloadsLeft bool        `json:"has_downloads_left"`
	Policy           string      `json:"policy"`
	Sharing          string      `json:"sharing"`
	State            string      `json:"state"`
	Streamable       bool        `json:"streamable,omitempty"` // Only read in scdl mode.
	User             struct {
		ID       uint64 `json:"id"`
		Username string `json:"username"`
	} `json:"user"`
}

func (t track) id() string { return strconv.FormatUint(t.ID, 10) }

func (t track) check() error {
	if t.Kind != "track" || !idPattern.MatchString(t.id()) || !permalinkPattern.MatchString(t.Permalink) {
		return errors.New("the Likes page contains an ambiguous track")
	}
	return nil
}

// downloadable reports whether the uploader offers the original file.
func (t track) downloadable() bool {
	return t.Downloadable && t.HasDownloadsLeft &&
		t.Policy != "BLOCK" && t.Policy != "SNIP" &&
		(t.Sharing == "" || t.Sharing == "public") && (t.State == "" || t.State == "finished")
}

// streamable reports whether SoundCloud offers the full track to guests. It
// requires every fact to be stated, because scdl can also save a preview.
func (t track) streamable() bool {
	return t.Streamable && t.Policy == "ALLOW" && t.Sharing == "public" && t.State == "finished" && t.FullDuration != ""
}

func (j *job) offered(t track) bool {
	if j.cfg.TransferMode == transferSCDL {
		return t.streamable()
	}
	return t.downloadable()
}

// forMode drops a field that the default mode does not use, so that it cannot
// change that mode's revisions.
func (j *job) forMode(t *track) {
	if j.cfg.TransferMode != transferSCDL {
		t.Streamable = false
	}
}

// fullDuration returns 0 for a provided value that is not a whole number.
func (t track) fullDuration() int64 {
	if t.FullDuration == "" {
		return t.Duration
	}
	ms, err := t.FullDuration.Int64()
	if err != nil {
		return 0
	}
	return ms
}

type like struct {
	Kind      string `json:"kind"`
	CreatedAt string `json:"created_at"`
	Track     *track `json:"track"`
	Playlist  *struct {
		Kind string          `json:"kind"`
		ID   json.RawMessage `json:"id"`
	} `json:"playlist"`
}

func (j *job) status(h history, t track, claimed bool) string {
	full := t.fullDuration()
	switch {
	case t.Duration > maxDuration, full > maxDuration:
		return "long"
	// A larger difference means that only a preview is available.
	case t.Duration <= 0, full <= 0, max(full-t.Duration, t.Duration-full) > durationRounding, claimed, !j.offered(t), nameKey(t.Title) == "", h.hasFile(t):
		return "unknown"
	}
	return "new"
}

// list validates the newest page of Likes as a whole. The revision covers
// every entry with its real position, the configuration and the history.
func (j *job) list(ctx context.Context) (listing, error) {
	var out listing
	h, err := loadHistory(j.cfg)
	if err != nil {
		return out, err
	}
	var claimed bool
	if j.cfg.Batch {
		if err := checkTransfersRoot(j.cfg); err != nil {
			return out, err
		}
	} else {
		claimed = j.unclaimed() != nil
	}
	if err := j.openGuest(ctx); err != nil {
		return out, err
	}
	var page struct {
		Collection []like `json:"collection"`
		Next       string `json:"next_href"`
	}
	query := url.Values{"limit": {strconv.Itoa(pageSize)}, "linked_partitioning": {"1"}, "offset": {"0"}}
	if err := j.api(ctx, "/users/"+j.cfg.UserID+"/likes", query, &page); err != nil {
		return out, fmt.Errorf("read Likes: %w", err)
	}
	for _, l := range page.Collection {
		if l.Track != nil {
			j.forMode(l.Track)
		}
	}
	cutoff, err := checkPage(page.Collection, j.cfg.CutoffTrackID)
	if err != nil {
		return out, err
	}

	out.tracks, out.history, out.readyDigests = map[string]track{}, h.digest, map[string]string{}
	type readyDigest struct {
		ID     string `json:"soundcloudId"`
		SHA256 string `json:"sha256"`
	}
	var readyList []readyDigest
	if j.cfg.Batch && j.cfg.PriorHoldingDir != "" {
		paths, err := validateBatchConfig(j.cfg)
		if err != nil {
			return out, err
		}
		prior, err := validateHoldingDir(ctx, paths, paths.priorHoldingDir, "", 0, false)
		if err != nil {
			return out, err
		}
		out.priorID = prior.id
		out.readyDigests[prior.id] = prior.sha256
		readyList = append(readyList, readyDigest{ID: prior.id, SHA256: prior.sha256})
	}
	for _, l := range page.Collection[:cutoff] {
		if l.Track == nil || h.ids[l.Track.id()] {
			continue
		}
		t := *l.Track
		out.tracks[t.id()] = t
		trackClaimed := claimed
		if j.cfg.Batch {
			state, readySum, err := inspectTransferDir(ctx, j.cfg, t)
			if err != nil || state == transferDirBlocked || (state == transferDirReady && t.id() == out.priorID) {
				trackClaimed = true
			} else if state == transferDirReady {
				out.readyDigests[t.id()] = readySum
				readyList = append(readyList, readyDigest{ID: t.id(), SHA256: readySum})
			}
		}
		out.rows = append(out.rows, row{
			Type: "row", Source: engine.LikesSourceID, ID: t.id(), Position: len(out.rows) + 1,
			Title: t.Title, Artist: t.User.Username, Duration: max(t.Duration, 0), Status: j.status(h, t, trackClaimed),
		})
	}
	revInput := []any{j.cfg, h.digest, page.Collection, page.Next != "", out.rows}
	if len(readyList) > 0 {
		revInput = append(revInput, readyList)
	}
	data, err := json.Marshal(revInput)
	if err != nil {
		return out, err
	}
	out.revision = fmt.Sprintf("%x", sha256.Sum256(data))
	return out, nil
}

// checkPage returns the index of the cutoff track.
func checkPage(likes []like, cutoff string) (int, error) {
	if len(likes) > pageSize {
		return 0, errors.New("the Likes page is larger than requested")
	}
	seen := map[uint64]bool{}
	found := -1
	var previous time.Time
	for i, l := range likes {
		at, err := time.Parse(time.RFC3339, l.CreatedAt)
		if err != nil || i > 0 && at.After(previous) {
			return 0, errors.New("the Likes page is not ordered newest first")
		}
		tied := i > 0 && at.Equal(previous)
		previous = at
		if l.Kind != "like" || (l.Track == nil) == (l.Playlist == nil) {
			return 0, errors.New("the Likes page contains an unknown entry")
		}
		if l.Playlist != nil {
			if l.Playlist.Kind != "playlist" {
				return 0, errors.New("the Likes page contains an unknown entry")
			}
			continue
		}
		if err := l.Track.check(); err != nil {
			return 0, err
		}
		if seen[l.Track.ID] {
			return 0, errors.New("the Likes page repeats a track")
		}
		seen[l.Track.ID] = true
		if l.Track.id() == cutoff {
			if tied {
				return 0, errors.New("another Like has the same time as the cutoff track")
			}
			found = i
		}
	}
	if found < 0 {
		return 0, errors.New("the cutoff track is not in the newest page of Likes")
	}
	return found, nil
}

// openGuest takes the public web client ID and checks that the configured
// profile address and user ID name the same account.
func (j *job) openGuest(ctx context.Context) error {
	body, err := j.get(ctx, guestPage)
	if err != nil {
		return fmt.Errorf("open a guest session: %w", err)
	}
	var items []struct {
		Name string          `json:"hydratable"`
		Data json.RawMessage `json:"data"`
	}
	_, payload, ok := strings.Cut(string(body), "window.__sc_hydration = ")
	if !ok || json.NewDecoder(strings.NewReader(payload)).Decode(&items) != nil {
		return errors.New("SoundCloud did not provide a guest session")
	}
	for _, item := range items {
		var client struct {
			ID string `json:"id"`
		}
		if item.Name == "apiClient" && json.Unmarshal(item.Data, &client) == nil {
			j.clientID = client.ID
		}
	}
	if j.clientID == "" {
		return errors.New("SoundCloud did not provide a guest session")
	}
	var user struct {
		Kind      string `json:"kind"`
		ID        uint64 `json:"id"`
		Permalink string `json:"permalink_url"`
	}
	if err := j.api(ctx, "/resolve", url.Values{"url": {j.cfg.ProfileURL}}, &user); err != nil {
		return fmt.Errorf("read the profile: %w", err)
	}
	if user.Kind != "user" || strconv.FormatUint(user.ID, 10) != j.cfg.UserID || user.Permalink != j.cfg.ProfileURL {
		return errors.New("profileUrl and userId do not name the same public profile")
	}
	return nil
}

// confirm looks the track up by address, independently of the Likes page.
func (j *job) confirm(ctx context.Context, want track) error {
	var got track
	if err := j.api(ctx, "/resolve", url.Values{"url": {want.Permalink}}, &got); err != nil {
		return fmt.Errorf("check the selected track: %w", err)
	}
	j.forMode(&got)
	if got != want {
		return engine.ErrDiscoveryChanged
	}
	return nil
}

func (j *job) api(ctx context.Context, path string, query url.Values, into any) error {
	query.Set("client_id", j.clientID)
	body, err := j.get(ctx, apiBase+path+"?"+query.Encode())
	if err != nil {
		return err
	}
	if json.Unmarshal(body, into) != nil {
		return errors.New("unexpected response")
	}
	return nil
}

func (j *job) get(ctx context.Context, address string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := j.open(ctx, address)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	const limit = 16 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit {
		return nil, errors.New("incomplete response")
	}
	return body, nil
}

type statusError int

func (e statusError) Error() string { return fmt.Sprintf("HTTP %d", int(e)) }

// open sends a guest request without cookies or authorization. It never
// follows a redirect, and errors omit the address because it can be signed.
func (j *job) open(ctx context.Context, address string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, errors.New("invalid request")
	}
	req.Header.Set("User-Agent", "udl")
	client := http.Client{Transport: j.transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("request failed")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, statusError(resp.StatusCode)
	}
	return resp, nil
}
