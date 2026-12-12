package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/songchange"
)

type spotDLSnapshot struct {
	Type  string            `json:"type"`
	Query []string          `json:"query"`
	Songs []json.RawMessage `json:"songs"`
}

func readSpotDLSnapshot(payload []byte) (spotDLSnapshot, []byte, error) {
	var snapshot spotDLSnapshot
	decoder := json.NewDecoder(bytes.NewReader(payload))
	if err := decoder.Decode(&snapshot); err != nil {
		return snapshot, nil, err
	}
	if snapshot.Type != "sync" || len(snapshot.Query) == 0 || snapshot.Songs == nil {
		return snapshot, nil, fmt.Errorf("invalid spotDL sync snapshot")
	}
	return snapshot, payload[decoder.InputOffset():], nil
}

func (s *Syncer) runSpotDLSync(ctx context.Context, cfg config.Config, source config.Source, adapter Adapter, opts SyncOptions) sourceRunOutcome {
	if opts.DryRun {
		return s.runGenericAdapter(ctx, cfg, source, adapter, source, nil, nil, soundCloudStateSwap{}, DownloadOrderNewestFirst, opts)
	}
	statePath, err := config.ResolveStateFile(cfg.Defaults.StateDir, source.StateFile)
	if err != nil {
		return s.sourceSetupFailure(cfg, source.ID, "spotDL song reconciliation", err)
	}
	stateBytes, err := os.ReadFile(statePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return s.sourceSetupFailure(cfg, source.ID, "spotDL song reconciliation", err)
	}
	var old spotDLSnapshot
	var tail []byte
	if err == nil {
		old, tail, err = readSpotDLSnapshot(stateBytes)
		if err != nil {
			return s.sourceSetupFailure(cfg, source.ID, "spotDL song reconciliation", fmt.Errorf("read %s: %w", statePath, err))
		}
	}
	dir, err := os.MkdirTemp(filepath.Dir(statePath), ".udl-spotdl-*")
	if err != nil {
		return s.sourceSetupFailure(cfg, source.ID, "spotDL song reconciliation", err)
	}
	defer os.RemoveAll(dir)
	staged := source
	staged.StateFile = filepath.Join(dir, "sync.spotdl")
	if old.Type != "" {
		payload, err := json.Marshal(old)
		if err != nil {
			return s.sourceSetupFailure(cfg, source.ID, "spotDL song reconciliation", err)
		}
		if err := os.WriteFile(staged.StateFile, payload, 0o600); err != nil {
			return s.sourceSetupFailure(cfg, source.ID, "spotDL song reconciliation", err)
		}
	}

	outcome := s.runGenericAdapter(ctx, cfg, source, adapter, staged, nil, nil, soundCloudStateSwap{}, DownloadOrderNewestFirst, opts)
	if outcome.Succeeded == 0 || ctx.Err() != nil {
		return outcome
	}
	err = s.commitSpotDLSync(ctx, source, statePath, staged.StateFile, old, tail, opts, &outcome)
	if err != nil {
		failed := s.sourceSetupFailure(cfg, source.ID, "spotDL song reconciliation", err)
		failed.KeptSongs = outcome.KeptSongs
		return failed
	}
	return outcome
}

func (s *Syncer) commitSpotDLSync(ctx context.Context, source config.Source, statePath, tempPath string, old spotDLSnapshot, tail []byte, opts SyncOptions, outcome *sourceRunOutcome) error {
	payload, err := os.ReadFile(tempPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	current, _, err := readSpotDLSnapshot(payload)
	if err != nil {
		return err
	}
	root, err := config.ExpandPath(source.TargetDir)
	if err != nil {
		return err
	}
	if len(old.Songs) > 0 {
		state, _, err := loadSpotifySyncState(statePath)
		if err != nil {
			return err
		}
		s.retainSpotDLSongs(ctx, source, root, old, &current, state, opts, outcome)
	}
	payload, err = json.MarshalIndent(current, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	if len(bytes.TrimSpace(tail)) > 0 {
		payload = append(payload, bytes.TrimLeft(tail, "\r\n")...)
	}
	return writeSpotifyStateAtomically(statePath, payload, 0o600)
}

func (s *Syncer) retainSpotDLSongs(ctx context.Context, source config.Source, root string, old spotDLSnapshot, current *spotDLSnapshot, state spotifySyncState, opts SyncOptions, outcome *sourceRunOutcome) {
	type row struct {
		id, display, path string
		info              os.FileInfo
		isrc              string
		storedPath        bool
	}
	files := map[string][]string{}
	media, err := snapshotMediaFiles(root)
	if err == nil {
		for path := range media {
			stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
			key := normalizeTrackKey(stem)
			files[key] = append(files[key], path)
		}
	}
	lookup := func(raw json.RawMessage) row {
		var song spotDLSyncSong
		if json.Unmarshal(raw, &song) != nil {
			return row{}
		}
		id := extractSpotifyTrackID(song.URL)
		if id == "" {
			id = extractSpotifyTrackID(song.SongID)
		}
		display := spotDLDisplayName(song)
		knownPath := state.Entries[id].LocalPath
		path, info := localSong(root, knownPath)
		if knownPath == "" && song.Name != "" && (song.Artist != "" || len(parseSpotDLArtists(song.Artists)) > 0) {
			if matches := files[normalizeTrackKey(display)]; len(matches) == 1 {
				path, info = localSong(root, matches[0])
			}
		}
		return row{id: id, display: display, path: path, info: info, isrc: normalizeMigrationISRC(song.ISRC), storedPath: knownPath != ""}
	}
	snapshotIDs := map[string]bool{}
	type fileOwner struct {
		id   string // Empty protects the file regardless of its Spotify ID.
		info os.FileInfo
	}
	var owners []fileOwner
	for id, entry := range state.Entries {
		if _, info := localSong(root, entry.LocalPath); info != nil {
			owners = append(owners, fileOwner{id: id, info: info})
		}
	}
	for _, raw := range current.Songs {
		song := lookup(raw)
		snapshotIDs[song.id] = true
		if song.info != nil {
			owners = append(owners, fileOwner{info: song.info})
		}
	}
	var candidates []int
	oldRows := make([]row, len(old.Songs))
	for i, raw := range old.Songs {
		song := lookup(raw)
		oldRows[i] = song
		if song.id == "" || !snapshotIDs[song.id] {
			candidates = append(candidates, i)
		}
	}
	if len(candidates) == 0 {
		return
	}
	members, verifyErr := verifiedSpotDLPlaylistMembers(ctx, source.URL, old.Query, current.Query)
	for _, song := range oldRows {
		if song.info != nil && (song.id == "" || members[song.id]) {
			owners = append(owners, fileOwner{info: song.info})
		}
	}
	var pending []pendingRemoval
	departed := make([]row, len(old.Songs))
	for _, i := range candidates {
		song := oldRows[i]
		var reason string
		switch {
		case verifyErr != nil:
			reason = "could not verify playlist, kept"
		case song.id == "" || members[song.id]:
			current.Songs = append(current.Songs, old.Songs[i])
			continue
		case song.info == nil || slices.ContainsFunc(owners, func(owner fileOwner) bool {
			return owner.id != song.id && os.SameFile(owner.info, song.info)
		}):
			reason = "track left the Spotify playlist; matching file not found or shared, kept"
		default:
			// A skipped spotDL download can still write the song to its snapshot.
			// A filename therefore only locates a candidate for the identity check.
			local, _ := readSpotifyMigrationTags(ctx, song.path)
			if local.ID != "" && local.ID != song.id ||
				local.ID == "" && song.isrc != "" && local.ISRC != "" && song.isrc != local.ISRC ||
				local.ID == "" && !song.storedPath && (song.isrc == "" || song.isrc != local.ISRC) {
				reason = "track left the Spotify playlist; matching file not found or shared, kept"
			}
		}
		if reason != "" {
			label := song.path
			if label == "" {
				label = song.display
			}
			if label == "" {
				label = spotifyTrackURL(song.id)
			}
			s.reportKeptSong(source.ID, songchange.Item{Path: label, Reason: reason, Kind: songchange.Remove}, outcome)
			current.Songs = append(current.Songs, old.Songs[i])
			continue
		}
		departed[i] = song
		pending = append(pending, pendingRemoval{songchange.Item{
			Path: song.path, Reason: "track left the Spotify playlist", Kind: songchange.Remove,
		}, song.info})
	}
	removed := s.applySongRemovals(ctx, source, root, pending, opts, outcome)
	for i, song := range departed {
		if song.path != "" && !removed[song.path] {
			current.Songs = append(current.Songs, old.Songs[i])
		}
	}
}

// SpotDL's snapshot can omit tracks. Only the complete playlist contents can
// establish that an ID is absent, and the snapshot must refer to that playlist.
func verifiedSpotDLPlaylistMembers(ctx context.Context, sourceURL string, queries ...[]string) (map[string]bool, error) {
	playlistID, err := resolveSpotifyPlaylistID(sourceURL)
	if err != nil {
		return nil, err
	}
	for _, query := range queries {
		if len(query) != 1 {
			return nil, fmt.Errorf("expected a single Spotify playlist in the snapshot")
		}
		if snapshotID, err := resolveSpotifyPlaylistID(query[0]); err != nil || snapshotID != playlistID {
			return nil, fmt.Errorf("snapshot query differs from configured Spotify playlist")
		}
	}
	embed, err := fetchSpotifyEmbedPlaylist(ctx, playlistID)
	if err != nil {
		return nil, err
	}
	items, err := fetchSpotifyPlaylistContentsFn(ctx, playlistID, embed.AccessToken)
	if err != nil {
		return nil, err
	}
	members := make(map[string]bool, len(items))
	for _, item := range items {
		switch {
		case strings.HasPrefix(item.URI, "spotify:episode:"), strings.HasPrefix(item.URI, "spotify:local:"):
			continue
		case strings.HasPrefix(item.URI, "spotify:track:"):
			if id := extractSpotifyTrackID(item.URI); id != "" {
				members[id] = true
				continue
			}
		}
		return nil, fmt.Errorf("playlist contains an unrecognized item URI")
	}
	return members, nil
}
