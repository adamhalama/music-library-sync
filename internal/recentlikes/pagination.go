package recentlikes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	apiHost        = "api-v2.soundcloud.com"
	maxNextHrefLen = 2048
	maxOffsetLen   = 512
)

type likesPageResponse struct {
	Collection *[]like         `json:"collection"`
	NextHref   json.RawMessage `json:"next_href"`
}

// observedPage records one validated Likes page for revision binding and
// head-of-feed consistency checks.
type observedPage struct {
	Collection []like `json:"collection"`
	HasNext    bool   `json:"hasNext"`
	NextOffset string `json:"nextOffset,omitempty"`
}

type fetchedLikes struct {
	pages  []observedPage
	all    []like
	cutoff int
}

// effectiveMaxPages validates cfg.MaxPages and returns the page limit to use.
// Zero or omitted preserves single-page behavior (1).
func effectiveMaxPages(cfg settings) (int, error) {
	if cfg.MaxPages == 0 {
		return 1, nil
	}
	if cfg.MaxPages < minMaxPages || cfg.MaxPages > maxMaxPages {
		return 0, fmt.Errorf("maxPages must be between %d and %d", minMaxPages, maxMaxPages)
	}
	if !cfg.Batch || cfg.TransferMode != transferSCDL {
		return 0, fmt.Errorf("maxPages requires batch: true and transferMode %q", transferSCDL)
	}
	return cfg.MaxPages, nil
}

func likesPageQuery(offset string) url.Values {
	return url.Values{
		"limit":               {strconv.Itoa(pageSize)},
		"linked_partitioning": {"1"},
		"offset":              {offset},
	}
}

func decodeNextHref(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	var next string
	if err := json.Unmarshal(trimmed, &next); err != nil {
		return "", errors.New("the Likes response has an invalid pagination link")
	}
	return next, nil
}

// parseNextLikesOffset validates a SoundCloud Likes next_href for the same
// guest API host and user, returning only the validated offset cursor so the
// next request is rebuilt from scratch with fixed pagination parameters.
// Diagnostics never include URLs, parameters or credentials.
func parseNextLikesOffset(nextHref, userID string) (string, error) {
	if nextHref == "" || len(nextHref) > maxNextHrefLen {
		return "", errors.New("the Likes pagination link is invalid")
	}
	if strings.ContainsAny(nextHref, "\\#") || strings.ContainsFunc(nextHref, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}) {
		return "", errors.New("the Likes pagination link is invalid")
	}
	u, err := url.Parse(nextHref)
	if err != nil {
		return "", errors.New("the Likes pagination link is invalid")
	}
	expectedPath := "/users/" + userID + "/likes"
	if !u.IsAbs() || u.Scheme != "https" || u.Opaque != "" || u.User != nil ||
		u.Host != apiHost || u.Port() != "" || u.Path != expectedPath ||
		u.RawPath != "" || u.Fragment != "" || u.RawFragment != "" ||
		u.ForceQuery || u.RawQuery == "" {
		return "", errors.New("the Likes pagination link points to an unexpected destination")
	}
	if strings.ContainsRune(u.RawQuery, ';') {
		return "", errors.New("the Likes pagination link has invalid pagination parameters")
	}

	seen := map[string]bool{}
	var offset string
	hasOffset := false
	for _, part := range strings.Split(u.RawQuery, "&") {
		if part == "" {
			return "", errors.New("the Likes pagination link has invalid pagination parameters")
		}
		rawKey, rawVal, ok := strings.Cut(part, "=")
		if !ok || rawKey == "" {
			return "", errors.New("the Likes pagination link has invalid pagination parameters")
		}
		key, err := url.QueryUnescape(rawKey)
		if err != nil {
			return "", errors.New("the Likes pagination link has invalid pagination parameters")
		}
		val, err := url.QueryUnescape(rawVal)
		if err != nil {
			return "", errors.New("the Likes pagination link has invalid pagination parameters")
		}
		if seen[key] {
			return "", errors.New("the Likes pagination link has invalid pagination parameters")
		}
		seen[key] = true

		switch key {
		case "offset":
			if !validLikesOffset(val) {
				return "", errors.New("the Likes pagination link has invalid pagination parameters")
			}
			offset = val
			hasOffset = true
		case "limit":
			n, err := strconv.Atoi(val)
			if err != nil || n < 1 || n > pageSize || strconv.Itoa(n) != val {
				return "", errors.New("the Likes pagination link has invalid pagination parameters")
			}
		case "linked_partitioning":
			if val != "1" && val != "true" {
				return "", errors.New("the Likes pagination link has invalid pagination parameters")
			}
		default:
			return "", errors.New("the Likes pagination link has unsupported parameters")
		}
	}
	if !hasOffset {
		return "", errors.New("the Likes pagination link is missing an offset")
	}
	return offset, nil
}

func validLikesOffset(val string) bool {
	if len(val) == 0 || len(val) > maxOffsetLen {
		return false
	}
	for i := 0; i < len(val); i++ {
		if val[i] < 0x21 || val[i] > 0x7e {
			return false
		}
	}
	return true
}

type pageValidator struct {
	cutoff        string
	seenTracks    map[uint64]bool
	seenPlaylists map[string]bool
	hasPrev       bool
	previous      time.Time
	cutoffFound   bool
	cutoffIndex   int
	cutoffTime    time.Time
	total         int
}

func newPageValidator(cutoff string) *pageValidator {
	return &pageValidator{
		cutoff:        cutoff,
		seenTracks:    map[uint64]bool{},
		seenPlaylists: map[string]bool{},
		cutoffIndex:   -1,
	}
}

func (v *pageValidator) addPage(likes []like) error {
	if len(likes) > pageSize {
		return errors.New("the Likes page is larger than requested")
	}
	for i, l := range likes {
		at, err := time.Parse(time.RFC3339, l.CreatedAt)
		if err != nil || (v.hasPrev && at.After(v.previous)) {
			return errors.New("the Likes page is not ordered newest first")
		}
		tied := v.hasPrev && at.Equal(v.previous)
		v.previous = at
		v.hasPrev = true

		if l.Kind != "like" || (l.Track == nil) == (l.Playlist == nil) {
			return errors.New("the Likes page contains an unknown entry")
		}
		if l.Playlist != nil {
			if l.Playlist.Kind != "playlist" {
				return errors.New("the Likes page contains an unknown entry")
			}
			pid := strings.TrimSpace(string(l.Playlist.ID))
			if pid != "" && pid != "null" {
				if v.seenPlaylists[pid] {
					return errors.New("the Likes page repeats a playlist")
				}
				v.seenPlaylists[pid] = true
			}
			if v.cutoffFound && at.Equal(v.cutoffTime) {
				return errors.New("another Like has the same time as the cutoff track")
			}
			if i == 0 && tied {
				return errors.New("Likes across a page boundary share the same time")
			}
			continue
		}
		if err := l.Track.check(); err != nil {
			return err
		}
		if v.seenTracks[l.Track.ID] {
			return errors.New("the Likes page repeats a track")
		}
		v.seenTracks[l.Track.ID] = true

		if l.Track.id() == v.cutoff {
			if tied {
				return errors.New("another Like has the same time as the cutoff track")
			}
			v.cutoffFound = true
			v.cutoffIndex = v.total + i
			v.cutoffTime = at
			continue
		}
		if v.cutoffFound && at.Equal(v.cutoffTime) {
			return errors.New("another Like has the same time as the cutoff track")
		}
		if i == 0 && tied {
			return errors.New("Likes across a page boundary share the same time")
		}
	}
	v.total += len(likes)
	return nil
}

func (j *job) fetchLikesPage(ctx context.Context, offset string) ([]like, string, error) {
	var raw likesPageResponse
	if err := j.api(ctx, "/users/"+j.cfg.UserID+"/likes", likesPageQuery(offset), &raw); err != nil {
		return nil, "", fmt.Errorf("read Likes: %w", err)
	}
	if raw.Collection == nil {
		return nil, "", errors.New("the Likes response is missing collection data")
	}
	nextHref, err := decodeNextHref(raw.NextHref)
	if err != nil {
		return nil, "", err
	}
	likes := *raw.Collection
	for _, l := range likes {
		if l.Track != nil {
			j.forMode(l.Track)
		}
	}
	return likes, nextHref, nil
}

func (j *job) fetchLikesUntilCutoff(ctx context.Context, maxPages int) (fetchedLikes, error) {
	var out fetchedLikes
	validator := newPageValidator(j.cfg.CutoffTrackID)
	seenOffsets := map[string]bool{"0": true}
	offset := "0"

	for pageNum := 0; pageNum < maxPages; pageNum++ {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		likes, nextHref, err := j.fetchLikesPage(ctx, offset)
		if err != nil {
			return out, err
		}
		if err := validator.addPage(likes); err != nil {
			return out, err
		}
		out.all = append(out.all, likes...)

		if validator.cutoffFound {
			out.pages = append(out.pages, observedPage{
				Collection: likes,
				HasNext:    nextHref != "",
			})
			if len(out.pages) > 1 {
				if err := j.verifyFirstPageUnchanged(ctx, out.pages[0]); err != nil {
					return out, err
				}
			}
			out.cutoff = validator.cutoffIndex
			return out, nil
		}

		if pageNum+1 == maxPages {
			if maxPages == 1 {
				return out, errors.New("the cutoff track is not in the newest page of Likes")
			}
			return out, fmt.Errorf("the cutoff track is not in the newest %d pages of Likes", maxPages)
		}
		if nextHref == "" {
			return out, errors.New("the cutoff track was not found before the end of Likes")
		}
		if len(likes) == 0 {
			return out, errors.New("the Likes pagination returned an empty page")
		}
		nextOffset, err := parseNextLikesOffset(nextHref, j.cfg.UserID)
		if err != nil {
			return out, err
		}
		if seenOffsets[nextOffset] {
			return out, errors.New("the Likes pagination repeated a page")
		}
		seenOffsets[nextOffset] = true
		out.pages = append(out.pages, observedPage{
			Collection: likes,
			HasNext:    true,
			NextOffset: nextOffset,
		})
		offset = nextOffset
	}
	return out, errors.New("the cutoff track is not in the newest page of Likes")
}

// verifyFirstPageUnchanged re-reads page 1 after a multipage walk to detect
// head-of-feed changes that timestamp-cursor pagination might not surface as
// cross-page duplicates.
func (j *job) verifyFirstPageUnchanged(ctx context.Context, first observedPage) error {
	likes, nextHref, err := j.fetchLikesPage(ctx, "0")
	if err != nil {
		return err
	}
	if len(likes) > pageSize || (nextHref != "") != first.HasNext {
		return errors.New("the Likes listing changed while reading pages")
	}
	if first.NextOffset != "" {
		nextOffset, err := parseNextLikesOffset(nextHref, j.cfg.UserID)
		if err != nil || nextOffset != first.NextOffset {
			return errors.New("the Likes listing changed while reading pages")
		}
	}
	want, err := json.Marshal(first.Collection)
	if err != nil {
		return err
	}
	got, err := json.Marshal(likes)
	if err != nil {
		return err
	}
	if !bytes.Equal(want, got) {
		return errors.New("the Likes listing changed while reading pages")
	}
	return nil
}
