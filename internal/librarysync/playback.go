package librarysync

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
)

type indexedSong struct {
	ID   string   `json:"id"`
	ISRC []string `json:"isrc"`
	Size int64    `json:"size"`
}

var audioID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

// Navidrome's default Subsonic path is built from tags. Walk the complete
// catalog once per scan so even a second match on a later page blocks Play.
func (s Scanner) songs(ctx context.Context, wanted map[string][]indexedSong) error {
	params, err := s.subsonicParams()
	if err != nil {
		return err
	}
	params.Set("query", "")
	params.Set("artistCount", "0")
	params.Set("albumCount", "0")
	params.Set("songCount", "100")
	endpoint := strings.TrimRight(s.settings.Navidrome.URL, "/") + "/rest/search3"
	seen := map[string]bool{}
	for {
		var page struct {
			Response struct {
				Status  string `json:"status"`
				Results *struct {
					Songs []indexedSong `json:"song"`
				} `json:"searchResult3"`
			} `json:"subsonic-response"`
		}
		params.Set("songOffset", strconv.Itoa(len(seen)))
		if err := scanRequest(ctx, "Navidrome search3", endpoint, params, "", &page); err != nil {
			return err
		}
		if page.Response.Status != "ok" || page.Response.Results == nil {
			return errors.New("Navidrome search failed")
		}
		if len(page.Response.Results.Songs) == 0 {
			return nil
		}
		for _, song := range page.Response.Results.Songs {
			if song.ID == "" || seen[song.ID] {
				return errors.New("inconsistent Navidrome catalog")
			}
			seen[song.ID] = true
			for _, code := range song.ISRC {
				code = strings.ToUpper(strings.ReplaceAll(code, "-", ""))
				if _, ok := wanted[code]; ok {
					wanted[code] = append(wanted[code], song)
				}
			}
		}
	}
}

func (s Scanner) streamMatches(ctx context.Context, song indexedSong, file engine.VerifiedMedia) bool {
	if !audioID.MatchString(song.ID) || len(song.ISRC) != 1 || song.Size != file.Size || file.Size <= 0 {
		return false
	}
	params, err := s.subsonicParams()
	if err != nil {
		return false
	}
	params.Set("id", song.ID)
	params.Set("format", "raw")
	endpoint := strings.TrimRight(s.settings.Navidrome.URL, "/") + "/rest/stream?" + params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	// Large lossless files share the job deadline, without the shorter
	// timeout used by the scanner for JSON responses.
	client := *scanHTTP
	client.Timeout = 0
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "audio/") {
		return false
	}
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(resp.Body, file.Size+1))
	return err == nil && size == file.Size && fmt.Sprintf("%x", hash.Sum(nil)) == file.SHA256
}

func (s Scanner) confirmPlayback(ctx context.Context, files map[string]engine.VerifiedMedia, results map[string]PublishedTrack, timeout time.Duration) {
	if len(files) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := s.Run(ctx, ScanOptions{Timeout: timeout})
	songs := map[string][]indexedSong{}
	if err == nil {
		for _, file := range files {
			songs[file.ISRC] = nil
		}
		err = s.songs(ctx, songs)
	}
	for id, file := range files {
		row := results[id]
		matches := songs[file.ISRC]
		switch {
		case errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil:
			row.Playback = "pending"
		case err != nil:
			row.Playback = "unavailable"
		case len(matches) == 0:
			row.Playback = "pending"
		case len(matches) == 1 && s.streamMatches(ctx, matches[0], file):
			row.Playback = "available"
			row.AudioID = matches[0].ID
		case ctx.Err() != nil:
			row.Playback = "pending"
		default:
			row.Playback = "unavailable"
		}
		results[id] = row
	}
}
