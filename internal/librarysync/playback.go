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

type indexedCatalog struct {
	byISRC         map[string][]indexedSong
	bySize         map[int64][]indexedSong
	incompleteSize bool
}

var audioID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func validSHA256Hex(sum string) bool {
	return len(sum) == 64 && strings.Trim(sum, "0123456789abcdef") == ""
}

// Navidrome's default Subsonic path is built from tags. Walk the complete
// catalog once per scan so even a second match on a later page blocks Play.
func (s Scanner) songs(ctx context.Context, cat *indexedCatalog) error {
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
				if code == "" {
					continue
				}
				if _, ok := cat.byISRC[code]; ok {
					cat.byISRC[code] = append(cat.byISRC[code], song)
				}
			}
			if song.Size <= 0 {
				cat.incompleteSize = true
			} else if _, ok := cat.bySize[song.Size]; ok {
				cat.bySize[song.Size] = append(cat.bySize[song.Size], song)
			}
		}
	}
}

func (s Scanner) rawStreamDigest(ctx context.Context, song indexedSong, expectedSize int64) string {
	if !audioID.MatchString(song.ID) || song.Size != expectedSize || expectedSize <= 0 {
		return ""
	}
	params, err := s.subsonicParams()
	if err != nil {
		return ""
	}
	params.Set("id", song.ID)
	params.Set("format", "raw")
	endpoint := strings.TrimRight(s.settings.Navidrome.URL, "/") + "/rest/stream?" + params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ""
	}
	// Large lossless files share the job deadline, without the shorter
	// timeout used by the scanner for JSON responses.
	client := *scanHTTP
	client.Timeout = 0
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "audio/") {
		return ""
	}
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(resp.Body, expectedSize+1))
	if err != nil {
		return ""
	}
	if size != expectedSize {
		return ""
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

func (s Scanner) streamMatches(ctx context.Context, song indexedSong, file engine.VerifiedMedia) bool {
	if len(song.ISRC) != 1 {
		return false
	}
	return file.SHA256 != "" && s.rawStreamDigest(ctx, song, file.Size) == file.SHA256
}

// SoundCloud tracks may lack ISRCs. Confirm playback only when every catalog
// song reports a positive size, every same-size candidate streams cleanly, and
// exactly one raw stream matches the verified size and SHA-256 digest.
func (s Scanner) confirmSoundCloudPlayback(ctx context.Context, cat indexedCatalog, file engine.VerifiedMedia, cache map[string]string) (string, string) {
	if file.Size <= 0 || !validSHA256Hex(file.SHA256) || cat.incompleteSize {
		return "unavailable", ""
	}
	var match string
	for _, song := range cat.bySize[file.Size] {
		digest, ok := cache[song.ID]
		if !ok {
			digest = s.rawStreamDigest(ctx, song, file.Size)
			cache[song.ID] = digest
		}
		if ctx.Err() != nil {
			return "pending", ""
		}
		if digest == "" {
			return "unavailable", ""
		}
		if digest == file.SHA256 {
			if match != "" {
				return "unavailable", ""
			}
			match = song.ID
		}
	}
	if match == "" {
		return "pending", ""
	}
	return "available", match
}

func (s Scanner) confirmPlayback(ctx context.Context, files map[string]engine.VerifiedMedia, results map[string]PublishedTrack, timeout time.Duration) {
	if len(files) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := s.Run(ctx, ScanOptions{Timeout: timeout})
	cat := indexedCatalog{
		byISRC: map[string][]indexedSong{},
		bySize: map[int64][]indexedSong{},
	}
	if err == nil {
		for id, file := range files {
			if results[id].SoundCloudID != "" {
				cat.bySize[file.Size] = nil
			} else if file.ISRC != "" {
				cat.byISRC[file.ISRC] = nil
			}
		}
		err = s.songs(ctx, &cat)
	}
	streamCache := map[string]string{}
	for id, file := range files {
		row := results[id]
		row.AudioID = ""
		matches := cat.byISRC[file.ISRC]
		switch {
		case errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil:
			row.Playback = "pending"
		case err != nil:
			row.Playback = "unavailable"
		case row.SoundCloudID != "":
			row.Playback, row.AudioID = s.confirmSoundCloudPlayback(ctx, cat, file, streamCache)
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
