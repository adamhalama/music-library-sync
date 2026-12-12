package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const soundCloudMembershipHost = "api-v2.soundcloud.com"

type soundCloudSignedMembership struct {
	client   *http.Client
	clientID string
	token    string
}

type soundCloudMembershipTrack struct {
	ID   uint64 `json:"id"`
	Kind string `json:"kind"`
}

func soundCloudLoginConfirmed(line string) bool {
	// yt-dlp's SoundCloud extractor only calls report_login after the
	// SoundCloud session endpoint accepts the supplied OAuth token.
	line = strings.TrimPrefix(strings.TrimSpace(line), "[scdl] ")
	extractor, message, ok := strings.Cut(line, "] ")
	return ok && (extractor == "[soundcloud" || strings.HasPrefix(extractor, "[soundcloud:")) &&
		message == "Logging in"
}

func soundCloudMembershipClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func verifySignedSoundCloudMembership(ctx context.Context, listURL string, listed []soundCloudRemoteTrack, token string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client := soundCloudMembershipClient(0)
	clientID, _, _ := resolveSoundCloudClientIDWithSourceFn()
	if clientID == "" {
		clientID = soundCloudWebClientID(ctx, client)
	}
	verification := soundCloudSignedMembership{client: client, clientID: clientID, token: token}
	if err := verification.verify(ctx, listURL, listed); err != nil {
		return fmt.Errorf("%w (signed-in SoundCloud: %v)", errIncompleteSoundCloudList, err)
	}
	return nil
}

func (v soundCloudSignedMembership) verify(ctx context.Context, listURL string, listed []soundCloudRemoteTrack) error {
	resource, err := url.Parse(listURL)
	if err != nil || resource.Scheme != "https" || resource.Host != "soundcloud.com" || resource.User != nil ||
		resource.Fragment != "" || resource.RawPath != "" || v.clientID == "" {
		return errors.New("unsupported SoundCloud resource or missing client ID")
	}
	path := strings.TrimRight(resource.Path, "/")
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	playlist := (len(parts) == 3 || len(parts) == 4 && strings.HasPrefix(parts[3], "s-")) && parts[1] == "sets"
	stream := len(parts) == 2 && (parts[1] == "likes" || parts[1] == "tracks")
	if !playlist && !stream {
		return errors.New("membership is unavailable for this source type")
	}
	if stream {
		resource.Path = "/" + parts[0]
		resource.RawQuery = ""
	}
	var me struct {
		Kind string `json:"kind"`
		ID   uint64 `json:"id"`
	}
	if err := v.get(ctx, "/me", nil, &me); err != nil || me.Kind != "user" || me.ID == 0 {
		return errors.New("could not authenticate the downloader's SoundCloud account")
	}

	var membership struct {
		ID           uint64                       `json:"id"`
		Kind         string                       `json:"kind"`
		PermalinkURL string                       `json:"permalink_url"`
		TrackCount   *int                         `json:"track_count"`
		LikesCount   *int                         `json:"likes_count"`
		Tracks       *[]soundCloudMembershipTrack `json:"tracks"`
	}
	if err := v.get(ctx, "/resolve", url.Values{"url": {resource.String()}}, &membership); err != nil {
		return err
	}
	permalink, err := url.Parse(membership.PermalinkURL)
	expectedPath := "/" + strings.Join(parts[:1], "/")
	if playlist {
		expectedPath = "/" + strings.Join(parts[:3], "/")
	}
	if err != nil || permalink.Scheme != "https" || permalink.Host != "soundcloud.com" ||
		permalink.User != nil || strings.TrimRight(permalink.Path, "/") != expectedPath || membership.ID == 0 {
		return errors.New("SoundCloud resolved a different resource")
	}

	count := membership.TrackCount
	var ids []soundCloudMembershipTrack
	switch {
	case playlist && membership.Kind == "playlist" && membership.Tracks != nil:
		ids = *membership.Tracks
	case stream && membership.Kind == "user":
		if parts[1] == "likes" {
			count = membership.LikesCount
		}
		if count == nil || *count < 0 || *count != len(listed) {
			return errors.New("SoundCloud did not report the expected track count")
		}
		ids, err = v.stream(ctx, membership.ID, parts[1], *count)
		if err != nil {
			return err
		}
	default:
		return errors.New("SoundCloud did not return the full membership")
	}

	if count == nil || *count != len(ids) || len(ids) != len(listed) {
		return errors.New("SoundCloud did not return the expected full membership")
	}
	seen := idSet{}
	for i, entry := range ids {
		id := strconv.FormatUint(entry.ID, 10)
		if _, duplicate := seen[id]; duplicate || entry.ID == 0 ||
			entry.Kind != "" && entry.Kind != "track" || id != listed[i].ID {
			return errors.New("the listed tracks differ from authenticated membership")
		}
		seen[id] = struct{}{}
	}
	return nil
}

func (v soundCloudSignedMembership) stream(ctx context.Context, userID uint64, stream string, count int) ([]soundCloudMembershipTrack, error) {
	path := fmt.Sprintf("/users/%d/%s", userID, stream)
	query := url.Values{"limit": {"200"}, "linked_partitioning": {"1"}}
	var ids []soundCloudMembershipTrack
	seen := map[string]bool{}
	for {
		cursor := query.Encode()
		if seen[cursor] || len(seen) >= 100 {
			return nil, errors.New("SoundCloud pagination could not be completed")
		}
		seen[cursor] = true
		var page struct {
			Collection *[]json.RawMessage `json:"collection"`
			NextHref   json.RawMessage    `json:"next_href"`
		}
		if err := v.get(ctx, path, query, &page); err != nil {
			return nil, err
		}
		if page.Collection == nil || len(page.NextHref) == 0 {
			return nil, errors.New("SoundCloud omitted pagination or track data")
		}
		for _, raw := range *page.Collection {
			var entry soundCloudMembershipTrack
			if stream == "likes" {
				var like struct {
					Track    *soundCloudMembershipTrack `json:"track"`
					Playlist json.RawMessage            `json:"playlist"`
				}
				if err := json.Unmarshal(raw, &like); err != nil || like.Track == nil ||
					len(like.Playlist) != 0 && string(like.Playlist) != "null" {
					return nil, errors.New("unsupported item in SoundCloud likes")
				}
				entry = *like.Track
			} else if err := json.Unmarshal(raw, &entry); err != nil {
				return nil, errors.New("invalid track in SoundCloud stream")
			}
			if entry.Kind != "track" || len(ids) == count {
				return nil, errors.New("unexpected track in SoundCloud stream")
			}
			ids = append(ids, entry)
		}
		var next string
		if err := json.Unmarshal(page.NextHref, &next); err != nil {
			return nil, errors.New("invalid SoundCloud continuation")
		}
		if next == "" {
			return ids, nil
		}
		continuation, err := url.Parse(next)
		if err != nil || continuation.Scheme != "https" || continuation.Host != soundCloudMembershipHost ||
			continuation.Path != path || continuation.RawPath != "" ||
			continuation.User != nil || continuation.Fragment != "" || len(*page.Collection) == 0 {
			return nil, errors.New("untrusted or invalid SoundCloud continuation")
		}
		query, err = url.ParseQuery(continuation.RawQuery)
		if err != nil {
			return nil, errors.New("invalid SoundCloud continuation")
		}
		query.Del("client_id")
	}
}

func (v soundCloudSignedMembership) get(ctx context.Context, path string, query url.Values, result any) error {
	if query == nil {
		query = url.Values{}
	}
	query.Set("client_id", v.clientID)
	address := url.URL{Scheme: "https", Host: soundCloudMembershipHost, Path: path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return errors.New("could not construct SoundCloud request")
	}
	req.Header.Set("Authorization", "OAuth "+v.token)
	resp, err := v.client.Do(req)
	if err != nil {
		return errors.New("SoundCloud request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("SoundCloud returned HTTP %d", resp.StatusCode)
	}
	const maxBody = 16 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(body) > maxBody || json.Unmarshal(body, result) != nil {
		return errors.New("invalid or incomplete SoundCloud response")
	}
	return nil
}
