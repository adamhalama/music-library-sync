package librarysync

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
)

func TestConfirmPlaybackSoundCloud(t *testing.T) {
	const payload = "tone"
	file := engine.VerifiedMedia{Size: int64(len(payload)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))}
	for _, tc := range []struct {
		name              string
		second            string
		wantState, wantID string
	}{
		{"unique across pages", "else", "available", "first"},
		{"duplicate on later page", payload, "unavailable", ""},
		{"truncated candidate", "ton", "unavailable", ""},
		{"oversized candidate", "tones", "unavailable", ""},
		{"missing catalog size", "unknown", "unavailable", ""},
		{"stream failed", "failed", "unavailable", ""},
		{"redirect", "redirect", "unavailable", ""},
		{"incomplete catalog", "partial", "unavailable", ""},
		{"no exact bytes", "none", "pending", ""},
		{"timeout", "timeout", "pending", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			_, scanner := scannerFixture(t, nil, func(w http.ResponseWriter, r *http.Request) {
				assertAuth(t, r)
				switch r.URL.Path {
				case "/rest/startScan", "/rest/getScanStatus":
					writeNavidrome(w, false)
				case "/rest/search3":
					offset, _ := strconv.Atoi(r.URL.Query().Get("songOffset"))
					var page []indexedSong
					switch offset {
					case 0:
						page = []indexedSong{{ID: "first", Size: file.Size}}
					case 1:
						if tc.second == "partial" {
							http.Error(w, "failed", 500)
							return
						}
						page = []indexedSong{{ID: "second", Size: file.Size, ISRC: []string{"USRC17607839"}}}
						if tc.second == "unknown" {
							page[0].Size = 0
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"subsonic-response": map[string]any{"status": "ok", "searchResult3": map[string]any{"song": page}}})
				case "/rest/stream":
					calls.Add(1)
					if r.URL.Query().Get("format") != "raw" {
						t.Error("expected raw stream")
					}
					w.Header().Set("Content-Type", "audio/mpeg")
					if r.URL.Query().Get("id") == "first" && tc.second != "none" {
						fmt.Fprint(w, payload)
						return
					}
					switch tc.second {
					case "failed":
						http.Error(w, "failed", 500)
					case "redirect":
						http.Redirect(w, r, "/other", 302)
					case "timeout":
						<-r.Context().Done()
					default:
						fmt.Fprint(w, tc.second)
					}
				default:
					t.Error("unexpected request")
				}
			}, ScanOptions{})
			timeout := time.Second
			if tc.second == "timeout" {
				timeout = 100 * time.Millisecond
			}
			files := map[string]engine.VerifiedMedia{"1": file, "2": file}
			rows := map[string]PublishedTrack{"1": {SoundCloudID: "1"}, "2": {SoundCloudID: "2"}}
			scanner.confirmPlayback(context.Background(), files, rows, timeout)
			for _, row := range rows {
				if row.Playback != tc.wantState || row.AudioID != tc.wantID {
					t.Fatal(row)
				}
			}
			if calls.Load() > 2 {
				t.Fatal("stream fetched twice")
			}
		})
	}
}
