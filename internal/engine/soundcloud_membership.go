package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/auth"
	"github.com/jaa/update-downloads/internal/config"
)

func verifySoundCloudAnonymousDownloads(source config.Source, stage string) error {
	tokens, err := auth.SCDLAuthTokens(source.Adapter.ExtraArgs, filepath.Join(stage, "downloads"))
	if len(tokens) > 0 {
		return fmt.Errorf("SoundCloud sign-in is configured; udl can't verify the signed-in track list")
	}
	if err != nil {
		return fmt.Errorf("udl can't verify SoundCloud sign-in settings")
	}
	return nil
}

func verifySoundCloudMembership(ctx context.Context, listURL string, tracks []soundCloudRemoteTrack) error {
	resource, err := url.Parse(listURL)
	if err != nil {
		return fmt.Errorf("%w (invalid SoundCloud URL)", errIncompleteSoundCloudList)
	}
	parts := strings.Split(strings.Trim(resource.Path, "/"), "/")
	playlist := len(parts) >= 3 && parts[1] == "sets"
	userStream := len(parts) == 2 && (parts[1] == "likes" || parts[1] == "tracks")
	if !playlist && !userStream {
		return fmt.Errorf("%w (SoundCloud membership evidence is unavailable for this source type)", errIncompleteSoundCloudList)
	}
	if userStream {
		resource.Path = "/" + parts[0]
		resource.RawPath = ""
		resource.RawQuery = ""
	}
	resource.Fragment = ""

	client := &http.Client{Timeout: 10 * time.Second}
	clientID, _, _ := resolveSoundCloudClientIDWithSourceFn()
	if clientID == "" {
		clientID = soundCloudWebClientID(ctx, client)
	}
	if clientID == "" {
		return fmt.Errorf("%w (SoundCloud client ID unavailable)", errIncompleteSoundCloudList)
	}
	query := url.Values{"url": {resource.String()}, "client_id": {clientID}}
	var membership struct {
		Kind                 string `json:"kind"`
		TrackCount           *int   `json:"track_count"`
		LikesCount           *int   `json:"likes_count"`
		PublicFavoritesCount *int   `json:"public_favorites_count"`
		Tracks               *[]struct {
			ID uint64 `json:"id"`
		} `json:"tracks"`
	}
	body, err := fetchSoundCloudMembershipResource(ctx, client, "https://api-v2.soundcloud.com/resolve?"+query.Encode())
	if err != nil {
		return fmt.Errorf("%w (SoundCloud resource unavailable: %v)", errIncompleteSoundCloudList, err)
	}
	if err := json.Unmarshal(body, &membership); err != nil {
		return fmt.Errorf("%w (invalid SoundCloud resource)", errIncompleteSoundCloudList)
	}
	count := membership.TrackCount
	switch {
	case playlist && membership.Kind != "playlist", userStream && membership.Kind != "user":
		count = nil
	case userStream && parts[1] == "likes":
		count = membership.LikesCount
		if count == nil {
			count = membership.PublicFavoritesCount
		}
	}
	if count == nil || *count < 0 {
		return fmt.Errorf("%w (SoundCloud did not report a track count)", errIncompleteSoundCloudList)
	}
	if len(tracks) != *count {
		return fmt.Errorf("%w (listed %d, SoundCloud reports %d)", errIncompleteSoundCloudList, len(tracks), *count)
	}
	if playlist {
		// Resolve returns playlist track IDs even when the separate track
		// metadata request used by yt-dlp returns only some of those tracks.
		if membership.Tracks == nil || len(*membership.Tracks) != *count {
			return fmt.Errorf("%w (SoundCloud did not return the full playlist membership)", errIncompleteSoundCloudList)
		}
		ids := idSet{}
		for _, track := range *membership.Tracks {
			ids[strconv.FormatUint(track.ID, 10)] = struct{}{}
		}
		for _, track := range tracks {
			if _, ok := ids[track.ID]; !ok {
				return fmt.Errorf("%w (listed track IDs differ from SoundCloud playlist membership)", errIncompleteSoundCloudList)
			}
		}
	}
	return nil
}

func soundCloudWebClientID(ctx context.Context, client *http.Client) string {
	body, err := fetchSoundCloudMembershipResource(ctx, client, "https://soundcloud.com/discover")
	if err != nil {
		return ""
	}
	payload, err := extractSoundCloudHydrationPayload(string(body))
	if err != nil {
		return ""
	}
	var items []soundCloudHydrationItem
	if json.Unmarshal([]byte(payload), &items) != nil {
		return ""
	}
	for _, item := range items {
		if item.Hydratable == "apiClient" {
			var entry struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(item.Data, &entry) == nil {
				return entry.ID
			}
		}
	}
	return ""
}

func fetchSoundCloudMembershipResource(ctx context.Context, client *http.Client, address string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, fmt.Errorf("invalid request")
	}
	resp, err := client.Do(req)
	if err != nil {
		// Client errors can include the request URL and its credentials.
		return nil, fmt.Errorf("request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 16<<20))
}
