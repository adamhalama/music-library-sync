package playlists

import (
	"path/filepath"
	"strings"
	"unicode"
)

type MatchStatus string

const (
	MatchPath      MatchStatus = "path"
	MatchMetadata  MatchStatus = "metadata"
	MatchAmbiguous MatchStatus = "ambiguous"
	MatchNone      MatchStatus = "none"
)

type Match struct {
	Status MatchStatus
	Index  int
}

// MatchIndex is a read-only lookup for one snapshot. Indexes refer to the
// original slice positions, including when a track has no provider index.
type MatchIndex struct {
	paths    map[string]Match
	metadata map[string]Match
}

func NewMatchIndex(snapshot Snapshot) *MatchIndex {
	index := &MatchIndex{
		paths:    make(map[string]Match, len(snapshot.Tracks)),
		metadata: make(map[string]Match, 2*len(snapshot.Tracks)),
	}
	for i, track := range snapshot.Tracks {
		addMatch(index.paths, cleanPath(track.Path), Match{Status: MatchPath, Index: i})
		match := Match{Status: MatchMetadata, Index: i}
		if track.Artist == "" {
			addMatch(index.metadata, normalizeText(track.Title), match)
			continue
		}
		addMatch(index.metadata, normalizeText(track.Artist+" "+track.Title), match)
		addMatch(index.metadata, normalizeText(track.Title+" "+track.Artist), match)
	}
	return index
}

func addMatch(matches map[string]Match, key string, match Match) {
	if key == "" {
		return
	}
	// Both artist/title orders can produce the same key for a single row.
	if previous, ok := matches[key]; ok && previous.Index != match.Index {
		match = Match{Status: MatchAmbiguous, Index: -1}
	}
	matches[key] = match
}

func (index *MatchIndex) MatchTrack(localPath, remoteTitle string) Match {
	if match, ok := index.paths[cleanPath(localPath)]; ok {
		return match
	}
	if match, ok := index.metadata[normalizeText(remoteTitle)]; ok {
		return match
	}
	return Match{Status: MatchNone, Index: -1}
}

// MatchTrack matches one track. For repeated lookups, reuse NewMatchIndex.
func MatchTrack(snapshot Snapshot, localPath, remoteTitle string) Match {
	return NewMatchIndex(snapshot).MatchTrack(localPath, remoteTitle)
}

func cleanPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	return filepath.Clean(path)
}

func normalizeText(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var out strings.Builder
	space := false
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			out.WriteRune(r)
			space = false
			continue
		}
		if out.Len() > 0 && !space {
			out.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(out.String())
}
