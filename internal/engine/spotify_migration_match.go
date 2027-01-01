package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	id3 "github.com/bogem/id3v2/v2"

	"github.com/jaa/update-downloads/internal/fileops"
)

const spotifyMigrationDurationTolerance = 3 * time.Second

type spotifyMigrationTags struct {
	Title    string
	Artist   string
	ISRC     string
	Duration time.Duration
}

type spotifyMigrationLocal struct {
	Packets uint32
	Path    string
	ID      string
	spotifyMigrationTags
}

type spotifyMigrationTrack struct {
	spotifyRemoteTrack
	ISRC string
	Path string
}

type spotifyMigrationMatch struct {
	Local  int
	Method string
}

type spotifyMigrationTagReader func(context.Context, string) (spotifyMigrationLocal, error)

func scanSpotifyMigrationMedia(ctx context.Context, root string, read spotifyMigrationTagReader) ([]spotifyMigrationLocal, error) {
	var files []spotifyMigrationLocal
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() && fileops.IsStagingDirName(entry.Name()) {
			return fs.SkipDir
		}
		if entry.IsDir() || !isMediaExt(strings.ToLower(filepath.Ext(path))) {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("audio path is not a regular file: %s", path)
		}
		local, err := read(ctx, path)
		if err != nil {
			return fmt.Errorf("read audio tags for %s: %w", path, err)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		local.Path = filepath.ToSlash(rel)
		files = append(files, local)
		return nil
	})
	return files, err
}

func readSpotifyMigrationTags(ctx context.Context, path string) (spotifyMigrationLocal, error) {
	return probeSpotifyTags(ctx, path)
}

func probeSpotifyTags(ctx context.Context, path string, inputArgs ...string) (spotifyMigrationLocal, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args := append([]string{"-v", "error", "-protocol_whitelist", "file"}, inputArgs...)
	cmd := exec.CommandContext(probeCtx, "ffprobe", append(args, "-show_entries", "format=duration:format_tags:stream_tags:stream=nb_read_packets", "-of", "json", path)...)
	payload, err := cmd.Output()
	if err != nil {
		return spotifyMigrationLocal{}, fmt.Errorf("ffprobe: %w", err)
	}
	var probe struct {
		Format struct {
			Duration string            `json:"duration"`
			Tags     map[string]string `json:"tags"`
		} `json:"format"`
		Streams []struct {
			Packets uint32            `json:"nb_read_packets,string"`
			Tags    map[string]string `json:"tags"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil {
		return spotifyMigrationLocal{}, err
	}
	tags := map[string]string{}
	for _, stream := range probe.Streams {
		for key, value := range stream.Tags {
			tags[strings.ToLower(key)] = value
		}
	}
	for key, value := range probe.Format.Tags {
		tags[strings.ToLower(key)] = value
	}
	seconds, _ := strconv.ParseFloat(probe.Format.Duration, 64)
	local := spotifyMigrationLocal{spotifyMigrationTags: spotifyMigrationTags{
		Title: tags["title"], Artist: tags["artist"], Duration: time.Duration(seconds * float64(time.Second)),
	}}
	if len(probe.Streams) == 1 {
		local.Packets = probe.Streams[0].Packets
	}
	for _, key := range []string{"isrc", "tsrc", "----:spotdl:isrc"} {
		if local.ISRC = normalizeMigrationISRC(tags[key]); local.ISRC != "" {
			break
		}
	}
	if strings.EqualFold(filepath.Ext(path), ".mp3") {
		local.ID, _ = spotifyMP3TrackID(path)
	}
	if local.ID == "" {
		for _, key := range []string{"woas", "----:spotdl:woas", "spotify", "spotify_url", "spotify_id", "purl", "url", "website", "comment"} {
			if key == "spotify_id" && len(tags[key]) == 22 && spotifyIDPattern.MatchString(tags[key]) {
				local.ID = tags[key]
				break
			}
			if local.ID = spotifyMigrationTagID(tags[key]); local.ID != "" {
				break
			}
		}
	}
	return local, nil
}

// spotDL stores the original Spotify URL in WOAS, which ffprobe omits.
// Older or missing ID3 tags leave other matching evidence available.
func spotifyMP3TrackID(path string) (string, error) {
	// A malformed or unsupported header can fail before the tag takes
	// ownership of the file. Close the descriptor even on that path.
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	tag, err := id3.ParseReader(file, id3.Options{Parse: true, ParseFrames: []string{"WOAS"}})
	if err != nil {
		return "", nil
	}
	if frame, ok := tag.GetLastFrame("WOAS").(id3.UnknownFrame); ok {
		return spotifyMigrationTagID(string(bytes.Trim(frame.Body, "\x00"))), nil
	}
	return "", nil
}

var (
	migrationTrackRef    = regexp.MustCompile(`(?:https?://open\.spotify\.com/(?:intl-[a-zA-Z-]+/)?track/|spotify:track:)([a-zA-Z0-9]{22})(?:[^a-zA-Z0-9]|$)`)
	migrationISRC        = regexp.MustCompile(`^[A-Z]{2}[A-Z0-9]{3}[0-9]{7}$`)
	migrationFeatBracket = regexp.MustCompile(`(?i)\s*\(\s*(?:feat\.?|ft\.?)\s+[^)]*\)|\s*\[\s*(?:feat\.?|ft\.?)\s+[^\]]*\]`)
	migrationFeatSuffix  = regexp.MustCompile(`(?i)\s+(?:feat\.?|ft\.?)\s+`)
	migrationVersionMark = regexp.MustCompile(` - |\(|\[`)
)

func spotifyMigrationTagID(raw string) string {
	match := migrationTrackRef.FindStringSubmatch(raw)
	if match != nil {
		return match[1]
	}
	return ""
}

func normalizeMigrationISRC(raw string) string {
	key := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(raw), "-", ""))
	if migrationISRC.MatchString(key) {
		return key
	}
	return ""
}

func migrationTitleKey(raw string) string {
	// Keep remix, edit, and version names. Punctuation differences such as
	// "Title - DJ Remix" and "Title (DJ Remix)" normalize to the same key.
	title := migrationFeatBracket.ReplaceAllString(raw, "")
	if feat := migrationFeatSuffix.FindStringIndex(title); feat != nil {
		tail := title[feat[1]:]
		title = title[:feat[0]]
		if version := migrationVersionMark.FindStringIndex(tail); version != nil {
			title += tail[version[0]:]
		}
	}
	return normalizeTrackKey(title)
}

func migrationArtistKey(raw string) string {
	primary, _, _ := strings.Cut(strings.ReplaceAll(strings.ReplaceAll(raw, "/", ","), ";", ","), ",")
	primary = migrationFeatBracket.ReplaceAllString(primary, "")
	if feat := migrationFeatSuffix.FindStringIndex(primary); feat != nil {
		primary = primary[:feat[0]]
	}
	return normalizeTrackKey(primary)
}

type migrationTagKey struct{ title, artist string }

type migrationIndex struct {
	files             []spotifyMigrationLocal
	ids, paths, isrcs map[string][]int
	tags              map[migrationTagKey][]int
}

func indexMigrationFiles(files []spotifyMigrationLocal) migrationIndex {
	idx := migrationIndex{
		files: files,
		ids:   map[string][]int{},
		paths: map[string][]int{},
		isrcs: map[string][]int{},
		tags:  map[migrationTagKey][]int{},
	}
	for i, f := range files {
		if f.ID != "" {
			idx.ids[f.ID] = append(idx.ids[f.ID], i)
		} else {
			idx.paths[f.Path] = append(idx.paths[f.Path], i)
		}
		if f.ISRC != "" {
			idx.isrcs[f.ISRC] = append(idx.isrcs[f.ISRC], i)
		}
		if f.Duration > 0 {
			key := migrationTagKey{migrationTitleKey(f.Title), migrationArtistKey(f.Artist)}
			if key.title != "" && key.artist != "" {
				idx.tags[key] = append(idx.tags[key], i)
			}
		}
	}
	return idx
}

// An embedded ID takes precedence over a legacy path on the same file.
// Both buckets participate in a single ownership pass.
func (idx migrationIndex) identities(t spotifyMigrationTrack) []int {
	ids, paths := idx.ids[t.ID], idx.paths[t.Path]
	if len(ids) == 0 {
		return paths
	}
	return append(ids[:len(ids):len(ids)], paths...)
}

func (idx migrationIndex) recordings(t spotifyMigrationTrack) []int { return idx.isrcs[t.ISRC] }

func (idx migrationIndex) tagged(t spotifyMigrationTrack) []int {
	if t.Duration <= 0 {
		return nil
	}
	key := migrationTagKey{migrationTitleKey(t.Title), migrationArtistKey(t.Artist)}
	var result []int
	for _, i := range idx.tags[key] {
		f := idx.files[i]
		if t.ISRC != "" && f.ISRC != "" && t.ISRC != f.ISRC {
			continue
		}
		if (t.Duration - f.Duration).Abs() <= spotifyMigrationDurationTolerance {
			result = append(result, i)
		}
	}
	return result
}

func matchSpotifyMigration(tracks []spotifyMigrationTrack, files []spotifyMigrationLocal) map[string]spotifyMigrationMatch {
	return indexMigrationFiles(files).match(tracks)
}

func (idx migrationIndex) match(tracks []spotifyMigrationTrack) map[string]spotifyMigrationMatch {
	matches := map[string]spotifyMigrationMatch{}
	used := make([]bool, len(idx.files))
	matchPass := func(method string, candidates func(spotifyMigrationTrack) []int) {
		type candidate struct {
			id    string
			local int
		}
		var unique []candidate
		claims := make([]int, len(idx.files))
		for _, track := range tracks {
			if _, matched := matches[track.ID]; matched {
				continue
			}
			n, index := 0, 0
			for _, i := range candidates(track) {
				if !used[i] {
					claims[i]++
					n, index = n+1, i
				}
			}
			if n == 1 {
				unique = append(unique, candidate{track.ID, index})
			}
		}
		for _, c := range unique {
			if claims[c.local] == 1 {
				matches[c.id] = spotifyMigrationMatch{Local: c.local, Method: method}
				used[c.local] = true
			}
		}
	}
	matchPass("ID", idx.identities)
	matchPass("ISRC", idx.recordings)
	matchPass("tags", idx.tagged)
	return matches
}
