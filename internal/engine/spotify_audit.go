package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/fileops"
)

// SpotifyAuditEntry describes local file evidence for one saved Spotify ID.
// Filename matches cannot establish recording identity or Deezer availability.
type SpotifyAuditEntry struct {
	TrackID     string `json:"track_id"`
	DisplayName string `json:"display_name"`
	Status      string `json:"status"`
	Reason      string `json:"reason"`
}

// AuditSpotifyState compares a source's resolved state file and target directory
// using local filenames and Spotify IDs embedded in MP3s. It makes no network calls.
func AuditSpotifyState(source config.Source) ([]SpotifyAuditEntry, error) {
	state, err := spotifyAuditState(source)
	if err != nil {
		return nil, fmt.Errorf("read Spotify state: %w", err)
	}
	media, err := scanSpotifyAuditMedia(source.TargetDir)
	if err != nil {
		return nil, fmt.Errorf("scan Spotify downloads: %w", err)
	}

	// Reserve recorded paths before evaluating weaker filename matches. Count
	// all claims before reporting a match so state order cannot break ties.
	recorded := map[string]int{}
	claims := map[string]int{}
	candidates := map[string][]string{}
	unsafePath := map[string]bool{}
	for id := range state.KnownIDs {
		entry := state.Entries[id]
		path := entry.LocalPath
		if path != "" && (!validStagePath(path) || media.hasSymlink(path)) {
			unsafePath[id] = true
			continue
		}
		if path != "" && media.paths[path] == nil {
			// A case-insensitive or Unicode-normalizing filesystem may
			// resolve the saved spelling to an entry we already scanned.
			if info, err := os.Lstat(filepath.Join(source.TargetDir, path)); err == nil {
				for _, candidate := range media.names[normalizeTrackKey(spotifyAuditStem(path))] {
					if os.SameFile(info, media.paths[candidate]) {
						path, entry.LocalPath = candidate, candidate
						state.Entries[id] = entry
						break
					}
				}
			}
		}
		if media.paths[path] != nil {
			recorded[path]++
			continue
		}
		if len(media.byID[id]) > 0 {
			continue
		}
		title := normalizeTrackKey(entry.DisplayName)
		matches := media.names[title]
		if name := normalizeTrackKey(spotifyAuditStem(path)); name != "" && name != title {
			matches = append(append([]string(nil), matches...), media.names[name]...)
		}
		candidates[id] = matches
		for _, match := range matches {
			claims[match]++
		}
	}

	rows := make([]SpotifyAuditEntry, 0, len(state.KnownIDs))
	for id := range state.KnownIDs {
		entry := state.Entries[id]
		path, matches := entry.LocalPath, candidates[id]
		row := SpotifyAuditEntry{TrackID: id, DisplayName: entry.DisplayName}
		switch {
		case unsafePath[id]:
			row.Status, row.Reason = "unknown", "unsafe or staged state path"
		case len(media.byID[id]) > 1:
			row.Status, row.Reason = "ambiguous", "multiple files tagged with the same Spotify ID"
		case recorded[path] > 1:
			row.Status, row.Reason = "ambiguous", "multiple tracks share the recorded path"
		case recorded[path] == 1 && (media.ids[path] != "" && media.ids[path] != id ||
			len(media.byID[id]) == 1 && media.byID[id][0] != path):
			row.Status, row.Reason = "ambiguous", "recorded path conflicts with embedded Spotify ID"
		case recorded[path] == 1:
			row.Status, row.Reason = "present", "nonempty media file at recorded path"
		case len(media.byID[id]) == 1 && recorded[media.byID[id][0]] > 0:
			row.Status, row.Reason = "ambiguous", "tagged file recorded for another track"
		case len(media.byID[id]) == 1 && path != "":
			row.Status, row.Reason = "moved", "embedded Spotify ID at a different path"
		case len(media.byID[id]) == 1:
			row.Status, row.Reason = "present", "embedded Spotify ID"
		case len(matches) > 1:
			row.Status, row.Reason = "ambiguous", "multiple matching filenames"
		case len(matches) == 1 && media.ids[matches[0]] != "":
			row.Status, row.Reason = "ambiguous", "matching filename tagged with another Spotify ID"
		case len(matches) == 1 && (recorded[matches[0]] > 0 || claims[matches[0]] > 1):
			row.Status, row.Reason = "ambiguous", "matching file also claimed by another track"
		case len(matches) == 1 && path != "":
			row.Status, row.Reason = "moved", "one matching filename at a different path"
		case len(matches) == 1:
			row.Status, row.Reason = "present", "one matching filename only"
		case path != "":
			row.Status, row.Reason = "missing", "no nonempty media at recorded path or matching filename"
		case normalizeTrackKey(entry.DisplayName) != "" && entry.DisplayName != id:
			row.Status, row.Reason = "missing", "no matching filename"
		default:
			row.Status, row.Reason = "unknown", "no usable path or title in state"
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].TrackID < rows[j].TrackID })
	return rows, nil
}

func spotifyAuditState(source config.Source) (spotifySyncState, error) {
	path := source.StateFile
	store := resolveSpotifyStateStore(path)
	paths := []string{store.ReadPath}
	if source.Adapter.Kind == "deemix" && store.WritePath != store.ReadPath {
		paths = append(paths, store.WritePath)
	}
	var state spotifySyncState
	found := false
	for _, name := range paths {
		info, err := os.Stat(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return state, err
		}
		if !info.Mode().IsRegular() {
			return state, fmt.Errorf("expected a regular state file at %q", name)
		}
		payload, err := os.ReadFile(name)
		if err != nil {
			return state, err
		}
		found = true
		if err := mergeSpotifyAuditState(&state, payload); err != nil {
			return state, fmt.Errorf("%s: %w", name, err)
		}
	}
	if !found {
		return state, fmt.Errorf("no state file found for %q", path)
	}
	return state, nil
}

// An invalid record makes the audit incomplete. Sync can skip such lines, but
// an audit must report them instead of silently omitting tracks.
func mergeSpotifyAuditState(state *spotifySyncState, payload []byte) error {
	if bytes.HasPrefix(bytes.TrimSpace(payload), []byte("{")) {
		var legacy spotDLSyncStateFile
		decoder := json.NewDecoder(bytes.NewReader(payload))
		if err := decoder.Decode(&legacy); err != nil {
			return fmt.Errorf("decode spotDL state: %w", err)
		}
		if legacy.Songs == nil {
			return fmt.Errorf("missing spotDL songs")
		}
		for i, song := range legacy.Songs {
			id := extractSpotifyTrackID(song.SongID)
			if id == "" {
				return fmt.Errorf("invalid Spotify ID in spotDL song %d", i+1)
			}
			mergeSpotifyStateEntry(state, id, spotifyStateEntry{DisplayName: spotDLDisplayName(song)})
		}
		payload = payload[decoder.InputOffset():]
	}
	for i, line := range strings.Split(string(payload), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		id, entry := parseSpotifyStateLineRaw(line)
		if id == "" {
			return fmt.Errorf("invalid Spotify state record at line %d", i+1)
		}
		if validStagePath(entry.LocalPath) {
			entry.LocalPath = normalizeSpotifyStatePath(entry.LocalPath)
		}
		mergeSpotifyStateEntry(state, id, entry)
	}
	return nil
}

type spotifyAuditMedia struct {
	paths map[string]os.FileInfo
	names map[string][]string
	links map[string]bool
	ids   map[string]string
	byID  map[string][]string
}

func (m spotifyAuditMedia) hasSymlink(path string) bool {
	for ; path != filepath.Dir(path); path = filepath.Dir(path) {
		if m.links[strings.ToLower(path)] {
			return true
		}
	}
	return false
}

func spotifyAuditStem(path string) string {
	name := filepath.Base(path)
	ext := filepath.Ext(name)
	if !isMediaExt(strings.ToLower(ext)) || strings.HasPrefix(name, ".") {
		return ""
	}
	stem := strings.TrimSuffix(name, ext)
	if isIncompleteStageFile(stem) || strings.EqualFold(filepath.Ext(stem), ".tmp") || strings.EqualFold(filepath.Ext(stem), ".partial") {
		return ""
	}
	return stem
}

func scanSpotifyAuditMedia(root string) (spotifyAuditMedia, error) {
	media := spotifyAuditMedia{
		paths: map[string]os.FileInfo{}, names: map[string][]string{}, links: map[string]bool{},
		ids: map[string]string{}, byID: map[string][]string{},
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root && (!d.IsDir() || fileops.IsInStagingDir(root) || fileops.IsStagingDirName(d.Name())) {
			return fmt.Errorf("expected a library directory at %q", root)
		}
		if d.IsDir() {
			if fileops.IsStagingDirName(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&fs.ModeSymlink != 0 {
			media.links[strings.ToLower(rel)] = true
			return nil
		}
		stem := spotifyAuditStem(d.Name())
		if !d.Type().IsRegular() || stem == "" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > 0 {
			media.paths[rel] = info
			if strings.EqualFold(filepath.Ext(path), ".mp3") {
				id, err := spotifyMP3TrackID(path)
				if err != nil {
					return err
				}
				if id != "" {
					media.ids[rel] = id
					media.byID[id] = append(media.byID[id], rel)
				}
			}
			if key := normalizeTrackKey(stem); key != "" {
				media.names[key] = append(media.names[key], rel)
			}
		}
		return nil
	})
	return media, err
}
