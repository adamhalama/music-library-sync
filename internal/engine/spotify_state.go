package engine

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

type spotifyStateEntry struct {
	DisplayName string
	LocalPath   string
}

type spotifySyncState struct {
	KnownIDs map[string]struct{}
	Entries  map[string]spotifyStateEntry
}

type spotifyStateStore struct {
	ReadPath  string
	WritePath string
}

type spotifyStateBackfillEntry struct {
	ID          string
	DisplayName string
	LocalPath   string
}

func parseSpotifySyncState(path string) (spotifySyncState, error) {
	payload, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return spotifySyncState{}, err
	}
	return decodeSpotifySyncState(payload)
}

func decodeSpotifySyncState(payload []byte) (spotifySyncState, error) {
	state := spotifySyncState{
		KnownIDs: map[string]struct{}{},
		Entries:  map[string]spotifyStateEntry{},
	}

	if bytes.HasPrefix(bytes.TrimSpace(payload), []byte("{")) {
		offset, ok, err := parseSpotDLJSONState(payload, &state)
		if err != nil {
			return state, err
		}
		if ok {
			if offset < int64(len(payload)) {
				if err := parseSpotifyStateLines(payload[offset:], &state); err != nil {
					return state, err
				}
			}
			return state, nil
		}
	}

	if err := parseSpotifyStateLines(payload, &state); err != nil {
		return state, err
	}
	return state, nil
}

func resolveSpotifyStateStore(configuredPath string) spotifyStateStore {
	readPath := strings.TrimSpace(configuredPath)
	writePath := readPath
	switch {
	case strings.HasSuffix(writePath, ".sync.spotdl"):
		writePath = strings.TrimSuffix(writePath, ".sync.spotdl") + ".sync.spotify"
	case strings.HasSuffix(writePath, ".spotdl"):
		writePath = strings.TrimSuffix(writePath, ".spotdl") + ".spotify"
	}
	return spotifyStateStore{ReadPath: readPath, WritePath: writePath}
}

func loadSpotifySyncState(configuredPath string) (spotifySyncState, spotifyStateStore, error) {
	store := resolveSpotifyStateStore(configuredPath)
	state, err := parseSpotifySyncState(store.ReadPath)
	if err != nil {
		return state, store, err
	}
	if store.WritePath == "" || store.WritePath == store.ReadPath {
		return state, store, nil
	}
	writeState, err := parseSpotifySyncState(store.WritePath)
	if err != nil {
		return state, store, err
	}
	mergeSpotifySyncState(&state, writeState)
	return state, store, nil
}

func mergeSpotifySyncState(dst *spotifySyncState, src spotifySyncState) {
	if dst.KnownIDs == nil {
		dst.KnownIDs = map[string]struct{}{}
	}
	if dst.Entries == nil {
		dst.Entries = map[string]spotifyStateEntry{}
	}
	for id := range src.KnownIDs {
		dst.KnownIDs[id] = struct{}{}
	}
	for id, entry := range src.Entries {
		mergeSpotifyStateEntry(dst, id, entry)
	}
}

func parseSpotifyStateLines(payload []byte, state *spotifySyncState) error {
	scanner := bufio.NewScanner(bytes.NewReader(payload))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		id, entry := parseSpotifyStateLine(line)
		if id == "" {
			continue
		}
		mergeSpotifyStateEntry(state, id, entry)
	}
	return scanner.Err()
}

type spotDLSyncStateFile struct {
	Songs []spotDLSyncSong `json:"songs"`
}

type spotDLSyncSong struct {
	SongID   string          `json:"song_id"`
	URL      string          `json:"url"`
	ISRC     string          `json:"isrc"`
	Duration float64         `json:"duration"`
	Name     string          `json:"name"`
	Artist   string          `json:"artist"`
	Artists  json.RawMessage `json:"artists"`
}

func parseSpotDLJSONState(payload []byte, state *spotifySyncState) (int64, bool, error) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	var decoded spotDLSyncStateFile
	if err := decoder.Decode(&decoded); err != nil {
		if errors.Is(err, io.EOF) {
			return 0, false, nil
		}
		return 0, false, nil
	}
	for _, song := range decoded.Songs {
		id := extractSpotifyTrackID(song.SongID)
		if id == "" {
			continue
		}
		mergeSpotifyStateEntry(state, id, spotifyStateEntry{
			DisplayName: spotDLDisplayName(song),
		})
	}
	return decoder.InputOffset(), true, nil
}

func spotDLDisplayName(song spotDLSyncSong) string {
	title := strings.TrimSpace(song.Name)
	artist := strings.TrimSpace(song.Artist)
	if artist == "" {
		artist = strings.Join(parseSpotDLArtists(song.Artists), ", ")
	}
	switch {
	case artist != "" && title != "":
		return artist + " - " + title
	case title != "":
		return title
	default:
		return ""
	}
}

func parseSpotDLArtists(raw json.RawMessage) []string {
	payload := bytes.TrimSpace(raw)
	if len(payload) == 0 || bytes.Equal(payload, []byte("null")) {
		return nil
	}
	var names []string
	if err := json.Unmarshal(payload, &names); err == nil {
		return trimNonEmptyStrings(names)
	}
	var objects []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(payload, &objects); err == nil {
		out := make([]string, 0, len(objects))
		for _, object := range objects {
			if trimmed := strings.TrimSpace(object.Name); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	}
	return nil
}

func trimNonEmptyStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func mergeSpotifyStateEntry(state *spotifySyncState, id string, entry spotifyStateEntry) {
	trackID := extractSpotifyTrackID(id)
	if trackID == "" {
		return
	}
	if state.KnownIDs == nil {
		state.KnownIDs = map[string]struct{}{}
	}
	if state.Entries == nil {
		state.Entries = map[string]spotifyStateEntry{}
	}
	state.KnownIDs[trackID] = struct{}{}
	if entry.DisplayName == "" && entry.LocalPath == "" {
		return
	}
	existing := state.Entries[trackID]
	if entry.DisplayName != "" {
		existing.DisplayName = entry.DisplayName
	}
	if entry.LocalPath != "" {
		existing.LocalPath = entry.LocalPath
	}
	state.Entries[trackID] = existing
}

func appendSpotifySyncStateID(path string, id string) error {
	return upsertSpotifySyncStateEntry(path, id, "", "")
}

func upsertSpotifySyncStateEntry(path string, id string, displayName string, localPath string) error {
	trackID := extractSpotifyTrackID(id)
	if trackID == "" {
		return errors.New("spotify track id must not be empty")
	}

	return writeSpotifyEntries(path, []string{trackID}, map[string]spotifyStateEntry{
		trackID: {DisplayName: strings.TrimSpace(displayName), LocalPath: normalizeSpotifyStatePath(localPath)},
	})
}

// ids contains distinct canonical IDs in first-seen order.
func writeSpotifyEntries(path string, ids []string, updates map[string]spotifyStateEntry) error {
	stateDir := filepath.Dir(path)
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}

	payload, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	mode := os.FileMode(0o644)
	if info, statErr := os.Stat(path); statErr == nil {
		mode = info.Mode().Perm()
	}

	prefix, lines := splitSpotifyStatePayload(payload)

	// Index only rows being replaced. A stale in-memory snapshot may omit
	// IDs already on disk, including repeated rows from older state files.
	positions := map[string][]int{}
	existing := map[string]spotifyStateEntry{}
	for i, line := range lines {
		id, entry := parseSpotifyStateLine(line)
		if _, ok := updates[id]; !ok {
			continue
		}
		if len(positions[id]) == 0 {
			existing[id] = entry
		}
		positions[id] = append(positions[id], i)
	}
	removed := map[int]bool{}
	header := false
	for n, id := range ids {
		entry := updates[id]
		rows := positions[id]
		if len(rows) == 0 {
			// Each sequential upsert sees the previous final newline as a blank line.
			if n > 0 {
				lines = append(lines, "")
			}
			lines = append(lines, formatSpotifyStateLine(id, entry))
		} else {
			if entry.DisplayName == "" {
				entry.DisplayName = existing[id].DisplayName
			}
			if entry.LocalPath == "" {
				entry.LocalPath = existing[id].LocalPath
			}
			lines[rows[0]] = formatSpotifyStateLine(id, entry)
			for _, i := range rows[1:] {
				removed[i] = true
			}
			for len(lines) > 0 {
				last := len(lines) - 1
				if !removed[last] && strings.TrimSpace(lines[last]) != "" {
					break
				}
				delete(removed, last)
				lines = lines[:last]
			}
		}
		if len(prefix) == 0 && len(lines)-len(removed) == 1 {
			header = true
		}
	}
	var out bytes.Buffer
	if len(prefix) > 0 {
		out.Write(prefix)
		// Splitting at the JSON decoder offset retains each prior separator.
		out.WriteString(strings.Repeat("\n", len(ids)))
	} else if header {
		out.WriteString("# udl spotify state v2\n")
	}
	for i, line := range lines {
		if !removed[i] {
			out.WriteString(line)
			out.WriteByte('\n')
		}
	}
	return writeSpotifyStateAtomically(path, out.Bytes(), mode)
}

func splitSpotifyStatePayload(payload []byte) ([]byte, []string) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if !bytes.HasPrefix(trimmed, []byte("{")) {
		return nil, strings.Split(string(payload), "\n")
	}

	decoder := json.NewDecoder(bytes.NewReader(payload))
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil {
		return nil, strings.Split(string(payload), "\n")
	}
	offset := decoder.InputOffset()
	return append([]byte(nil), payload[:offset]...), strings.Split(string(payload[offset:]), "\n")
}

func formatSpotifyStateLine(trackID string, entry spotifyStateEntry) string {
	fields := []string{trackID}
	if title := strings.TrimSpace(entry.DisplayName); title != "" {
		fields = append(fields, "title="+encodeSpotifyStateValue(title))
	}
	if localPath := normalizeSpotifyStatePath(entry.LocalPath); localPath != "" {
		fields = append(fields, "path="+encodeSpotifyStateValue(localPath))
	}
	return strings.Join(fields, "\t")
}

func writeSpotifyStateAtomically(path string, payload []byte, mode os.FileMode) error {
	tempFile, err := os.CreateTemp(filepath.Dir(path), ".udl-spotify-state-*")
	if err != nil {
		return err
	}
	tempPath := tempFile.Name()
	defer os.Remove(tempPath)

	if err := tempFile.Chmod(mode); err != nil {
		_ = tempFile.Close()
		return err
	}
	if _, err := tempFile.Write(payload); err != nil {
		_ = tempFile.Close()
		return err
	}
	if err := tempFile.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
}

func appendSpotifyStateBackfillEntries(path string, entries []spotifyStateBackfillEntry, state *spotifySyncState) (int, error) {
	var ids []string
	updates := make(map[string]spotifyStateEntry, len(entries))
	for _, entry := range entries {
		id := extractSpotifyTrackID(entry.ID)
		if id == "" {
			continue
		}
		if _, known := state.KnownIDs[id]; known {
			continue
		}
		if _, duplicate := updates[id]; duplicate {
			continue
		}
		ids = append(ids, id)
		updates[id] = spotifyStateEntry{DisplayName: strings.TrimSpace(entry.DisplayName), LocalPath: normalizeSpotifyStatePath(entry.LocalPath)}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if err := writeSpotifyEntries(path, ids, updates); err != nil {
		return 0, err
	}
	for _, id := range ids {
		mergeSpotifyStateEntry(state, id, updates[id])
	}
	return len(ids), nil
}

func parseSpotifyStateLine(line string) (string, spotifyStateEntry) {
	id, entry := parseSpotifyStateLineRaw(line)
	entry.LocalPath = normalizeSpotifyStatePath(entry.LocalPath)
	return id, entry
}

// The audit validates paths before normalization can remove a leading slash
// or a parent directory component.
func parseSpotifyStateLineRaw(line string) (string, spotifyStateEntry) {
	entry := spotifyStateEntry{}
	raw := strings.TrimSpace(line)
	if raw == "" {
		return "", entry
	}

	parts := strings.Split(raw, "\t")
	id := extractSpotifyTrackID(strings.TrimSpace(parts[0]))
	if id == "" {
		id = extractSpotifyTrackID(raw)
		if id == "" {
			fields := strings.Fields(raw)
			if len(fields) >= 2 && fields[0] == "spotify" {
				id = extractSpotifyTrackID(fields[1])
			}
		}
		return id, entry
	}

	for _, field := range parts[1:] {
		trimmed := strings.TrimSpace(field)
		switch {
		case strings.HasPrefix(trimmed, "title="):
			entry.DisplayName = decodeSpotifyStateValue(strings.TrimPrefix(trimmed, "title="))
		case strings.HasPrefix(trimmed, "path="):
			entry.LocalPath = decodeSpotifyStateValue(strings.TrimPrefix(trimmed, "path="))
		case entry.DisplayName == "":
			entry.DisplayName = trimmed
		}
	}

	return id, entry
}

func encodeSpotifyStateValue(raw string) string {
	return url.QueryEscape(strings.TrimSpace(raw))
}

func decodeSpotifyStateValue(raw string) string {
	decoded, err := url.QueryUnescape(strings.TrimSpace(raw))
	if err != nil {
		return strings.TrimSpace(raw)
	}
	return strings.TrimSpace(decoded)
}

func normalizeSpotifyStatePath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	clean := filepath.Clean(filepath.FromSlash(trimmed))
	slashed := filepath.ToSlash(clean)
	slashed = strings.TrimPrefix(slashed, "./")
	slashed = strings.TrimPrefix(slashed, "/")
	if slashed == "." || slashed == "" {
		return ""
	}
	if slashed == ".." || strings.HasPrefix(slashed, "../") {
		return ""
	}
	return slashed
}
