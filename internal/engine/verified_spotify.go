package engine

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jaa/update-downloads/internal/auth"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/fileops"
)

// VerifiedMedia binds a recording to exact bytes.
type VerifiedMedia struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	ISRC   string `json:"isrc"`
	Title  string `json:"title,omitempty"`
	Artist string `json:"artist,omitempty"`
}

type VerifiedTrack struct {
	SpotifyPlaylistTrack
	Media   VerifiedMedia
	Skipped bool
}

type verifiedPlaylist struct {
	SourceID   string                   `json:"sourceId"`
	PlaylistID string                   `json:"playlistId"`
	Order      []string                 `json:"order"`
	Files      map[string]VerifiedMedia `json:"files"`
}

type verifiedDownload struct {
	deezerID string
	publish  func(downloadStage, []string) (string, error)
}

var publicationURL = regexp.MustCompile(`^https://open\.spotify\.com/playlist/([A-Za-z0-9]{22})/?(?:\?[^#]*)?$`)

func exactSpotifyID(id string) bool { return len(id) == 22 && spotifyIDPattern.MatchString(id) }

// WithVerifiedSpotify holds the normal downloader lock through publication.
// Only a complete contents response supplies positions, including repeated IDs.
func (s *Syncer) WithVerifiedSpotify(ctx context.Context, cfg config.Config, source config.Source, request *PublicationRequest, publish func([]VerifiedTrack) error) error {
	phone := request != nil && request.PhoneKnown != nil
	if phone && (!request.ValidPhoneSource(source.ID) || request.soundCloud || len(request.PhoneKnown) == 0 ||
		!request.Discover && (publish == nil || request.phoneApproval == nil)) {
		return errPhone
	}
	match := publicationURL.FindStringSubmatch(source.URL)
	if match == nil {
		return errors.New("publication requires a Spotify playlist URL")
	}
	statePath, err := resolveStageStatePath(source, cfg.Defaults)
	if err != nil {
		return err
	}
	lock, busy, err := trySourceLock(statePath + ".lock")
	if busy {
		return errors.New("source is already syncing")
	}
	if err != nil {
		return err
	}
	defer lock.release()
	if lock.inherited != nil {
		ctx = context.WithValue(ctx, sourceLockContextKey{}, lock.inherited)
	}

	var plan spotifyDeemixExecutionPlan
	var creds auth.SpotifyCredentials
	if request != nil && (request.Discover || request.RetryPlayback) {
		creds, err = resolveSpotifyCredentialsFn()
	} else {
		plan, err = s.prepareSpotifyDeemixExecutionPlan(ctx, cfg, source, SyncOptions{NoPreflight: true})
		creds = auth.SpotifyCredentials{ClientID: plan.Source.SpotifyClientID, ClientSecret: plan.Source.SpotifyClientSecret}
	}
	if err != nil {
		return errors.New("publication credentials unavailable")
	}
	paths, err := publicationPaths(statePath)
	if err != nil {
		return err
	}
	recordPath := statePath + ".verified.json"
	var record verifiedPlaylist
	if data, err := os.ReadFile(recordPath); err == nil {
		if json.Unmarshal(data, &record) != nil || record.SourceID != source.ID || record.PlaylistID != match[1] || record.Files == nil {
			return errors.New("invalid or unrelated publication record")
		}
	} else if !os.IsNotExist(err) {
		return err
	} else {
		record = verifiedPlaylist{SourceID: source.ID, PlaylistID: match[1], Files: map[string]VerifiedMedia{}}
	}
	owners := map[string]string{}
	for id, file := range record.Files {
		digest, err := hex.DecodeString(file.SHA256)
		if err != nil || len(digest) != sha256.Size || file.Size <= 0 || !migrationISRC.MatchString(file.ISRC) ||
			!exactSpotifyID(id) || !validPublicationPath(file.Path) || (paths[id] != "" && paths[id] != file.Path) {
			return errors.New("publication record conflicts with scratch state")
		}
		paths[id] = file.Path
	}
	for id, path := range paths {
		if owners[fileops.ComparisonKey(path)] != "" {
			return errors.New("ambiguous Spotify scratch path")
		}
		owners[fileops.ComparisonKey(path)] = id
	}
	embed, err := fetchSpotifyEmbedPlaylist(ctx, match[1])
	if err != nil {
		return errSpotifyPlaylistIncomplete
	}
	items, err := fetchSpotifyPlaylistContentsFn(ctx, match[1], embed.AccessToken)
	if err != nil {
		return errSpotifyPlaylistIncomplete
	}
	record.Order, err = spotifyPublicationOrder(items, phone)
	if err != nil {
		return err
	}
	metadata := buildSpotifyTrackMetadataIndex(embed.Tracks)
	lookup := newSpotifyDeezerLookup(creds)
	var approved map[string]spotifyWebTrack
	if request != nil {
		approved, err = request.observeSpotify(ctx, lookup, cfg.LibrarySync.Root, record, paths, metadata)
		if err != nil || request.Discover {
			return err
		}
	}
	if request != nil && request.RetryPlayback {
		var existing []VerifiedTrack
		for i, id := range record.Order {
			if !request.Selected(id) {
				continue
			}
			file, ok := record.Files[id]
			if !ok {
				return errors.New("no verified recording for playback")
			}
			existing = append(existing, VerifiedTrack{SpotifyPlaylistTrack: SpotifyPlaylistTrack{ID: id, Position: i + 1, Title: file.Title, Artist: file.Artist}, Media: file})
		}
		return publish(existing)
	}
	if err := record.save(recordPath); err != nil {
		return err
	}
	results := make([]VerifiedTrack, 0, len(items))
	done := map[string]VerifiedTrack{}
	for i, id := range record.Order {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !request.Selected(id) {
			continue
		}
		track, ok := done[id]
		if !ok {
			track.SpotifyPlaylistTrack = SpotifyPlaylistTrack{ID: id, Title: metadata[id].Title, Artist: metadata[id].Artist}
			if track.Title == id {
				track.Title = ""
			}
			plan.progress = request.startTransfer(id)
			track.Media, track.Skipped, err = s.prepareVerifiedTrack(ctx, cfg, source, plan, lookup, approved[id], &track.SpotifyPlaylistTrack, paths[id], owners, &record, recordPath, phone)
			if err != nil {
				plan.progress.finish("failed", 0)
				return err
			}
			outcome := "success"
			if track.Skipped {
				outcome = "skipped"
			} else if track.Media.Path == "" {
				outcome = "failed"
			}
			plan.progress.finish(outcome, track.Media.Size)
			done[id] = track
		}
		track.Position = i + 1
		results = append(results, track)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return publish(results)
}

func spotifyPublicationOrder(items []spotifyPlaylistItem, phone bool) ([]string, error) {
	// A Spotify local file has no catalogue ID. Keep the phone's displayed
	// positions dense and use the same order when confirming the selection.
	order := make([]string, 0, len(items))
	for _, item := range items {
		if phone && strings.HasPrefix(item.URI, "spotify:local:") {
			continue
		}
		id, ok := strings.CutPrefix(item.URI, "spotify:track:")
		if !ok || !exactSpotifyID(id) {
			return nil, errSpotifyPlaylistIncomplete
		}
		order = append(order, id)
	}
	return order, nil
}

// A scratch recording alone still needs publication. A phone worker also
// excludes IDs in its imported download history and publication receipts.
func (r *PublicationRequest) observeSpotify(ctx context.Context, lookup *spotifyDeezerLookup, root string, record verifiedPlaylist, paths map[string]string, metadata map[string]spotifyTrackMetadata) (map[string]spotifyWebTrack, error) {
	tracks := map[string]spotifyWebTrack{}
	inventories := scratchInventories{}
	for _, id := range record.Order {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		present := r.PhoneKnown[id]
		if path := paths[id]; path != "" && !present {
			exists, err := inventories.exists(root, record.SourceID+"/"+path)
			if err != nil {
				return nil, err
			}
			present = exists
		}
		remote, seen := tracks[id]
		if !seen && !(present && r.PhoneKnown != nil) {
			var err error
			remote, err = lookup.spotifyTrack(ctx, id)
			if err != nil || remote.ID != id {
				remote = spotifyWebTrack{}
			}
			tracks[id] = remote
		}
		title, artist := metadata[id].Title, metadata[id].Artist
		if title == id {
			title = ""
		}
		if present && r.PhoneKnown != nil && record.Files[id].Title != "" {
			title, artist = record.Files[id].Title, record.Files[id].Artist
		}
		if remote.Name != "" {
			title = remote.Name
		}
		if len(remote.Artists) > 0 {
			artist = remote.Artists[0].Name
		}
		status := "new"
		duration := remote.DurationMS
		isrc := normalizeMigrationISRC(remote.ExternalIDs.ISRC)
		if duration <= 0 || duration > 24*60*60*1000 {
			duration = 0
		}
		switch {
		case present:
			status = "present"
		case duration > SoundCloudMaxTrackSeconds*1000:
			status = "long"
		case duration == 0 || isrc == "" || (record.Files[id].ISRC != "" && record.Files[id].ISRC != isrc),
			r.PhoneKnown != nil && (strings.TrimSpace(title) == "" || strings.TrimSpace(artist) == ""):
			status = "unknown"
		}
		// Bind the recording identity without exposing it in discovery output.
		json.NewEncoder(r.digest).Encode(isrc)
		if err := r.Observe(id, title, artist, int(duration), status); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return tracks, r.Validate()
}

func validPublicationPath(path string) bool {
	return safePublicationPath(path) && (strings.EqualFold(filepath.Ext(path), ".mp3") || strings.EqualFold(filepath.Ext(path), ".flac"))
}

func safePublicationPath(path string) bool {
	return validStagePath(path) && normalizeSpotifyStatePath(path) == path && !strings.Contains(path, "\\") && !strings.HasPrefix(path, ".") && !strings.Contains(path, "/.")
}

// Read raw v2 rows before the sync reader can normalize paths or merge claims.
func publicationPaths(path string) (map[string]string, error) {
	paths := map[string]string{}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		id, entry := parseSpotifyStateLineRaw(line)
		if !exactSpotifyID(id) || paths[id] != "" || !validPublicationPath(entry.LocalPath) || formatSpotifyStateLine(id, entry) != line {
			return nil, errors.New("invalid or ambiguous Spotify scratch state")
		}
		paths[id] = entry.LocalPath
	}
	return paths, nil
}

func (r verifiedPlaylist) save(path string) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return savePublicationFile(path, data)
}

func savePublicationFile(path string, data []byte) error {
	return fileops.ReplaceDurable(path, data)
}

// The Mac receiver installs a single filename. Keep the provider ID intact
// when shortening a long title to fit a 255-byte directory entry.
func phoneSpotifyName(rel, id string) string {
	ext := filepath.Ext(rel)
	title := strings.TrimSuffix(filepath.Base(rel), ext)
	suffix := " [" + id + "]" + ext
	for len(title)+len(suffix) > 255 {
		_, n := utf8.DecodeLastRuneInString(title)
		title = title[:len(title)-n]
	}
	return strings.TrimSpace(title) + suffix
}

// A missing or unverifiable recording fails only its own rows. Losing the
// private record is fatal because no file may be published without it.
func (s *Syncer) prepareVerifiedTrack(ctx context.Context, cfg config.Config, source config.Source, plan spotifyDeemixExecutionPlan, lookup *spotifyDeezerLookup, remote spotifyWebTrack, track *SpotifyPlaylistTrack, path string, owners map[string]string, record *verifiedPlaylist, recordPath string, phone bool) (VerifiedMedia, bool, error) {
	var empty VerifiedMedia
	id := track.ID
	previous, recorded := record.Files[id]
	scratch := downloadStage{dir: source.TargetDir, target: source.TargetDir}
	exists := false
	if path != "" {
		var err error
		exists, err = scratchPathExists(scratch.dir, path)
		if err != nil {
			return empty, false, nil
		}
		if recorded {
			track.Title, track.Artist = previous.Title, previous.Artist
			if exists {
				// PublishTrack checks the digest again, including on scan retries.
				return previous, false, nil
			}
			if err := installVerifiedScratch(scratch, id, previous, nil); err == nil {
				return previous, false, nil
			} else if !os.IsNotExist(err) {
				return empty, false, nil
			}
		}
	}
	var err error
	if remote.ID == "" {
		remote, err = lookup.spotifyTrack(ctx, id)
	}
	isrc := normalizeMigrationISRC(remote.ExternalIDs.ISRC)
	if err != nil || remote.ID != id || isrc == "" || remote.DurationMS <= 0 || remote.DurationMS > 24*60*60*1000 {
		return empty, false, nil
	}
	if remote.Name != "" {
		track.Title = remote.Name
	}
	if len(remote.Artists) > 0 {
		track.Artist = remote.Artists[0].Name
	}
	var media VerifiedMedia
	var saveErr error
	remember := func(file VerifiedMedia) error {
		file.Title, file.Artist = track.Title, track.Artist
		media = file
		record.Files[id] = file
		owners[fileops.ComparisonKey(file.Path)] = id
		saveErr = record.save(recordPath)
		return saveErr
	}
	duration := time.Duration(remote.DurationMS) * time.Millisecond
	if exists {
		file, err := verifyRecording(ctx, scratch, path, id, isrc, duration)
		if err != nil {
			return empty, false, nil
		}
		saveErr = remember(file)
		return media, false, saveErr
	}
	deezerID, found, err := lookup.deezerTrackByISRC(ctx, isrc)
	if err != nil || !found {
		return empty, err == nil, nil
	}
	plan.PlannedTrackIDs = []string{id}
	plan.TrackMetadata = map[string]spotifyTrackMetadata{id: {Title: track.Title, Artist: track.Artist, ISRC: isrc}}
	plan.verified = &verifiedDownload{deezerID: deezerID, publish: func(stage downloadStage, files []string) (string, error) {
		var rel string
		for _, name := range files {
			if isDownloadSidecar(name) {
				continue
			}
			if rel != "" || !validPublicationPath(name) {
				return "", errors.New("expected a single final recording")
			}
			rel = name
		}
		if rel == "" {
			return "", errors.New("no recording")
		}
		dest := rel
		if path != "" {
			dest = path
		} else if phone {
			dest = phoneSpotifyName(rel, id)
		}
		if phone && (filepath.Base(dest) != dest || !validPublicationPath(dest)) {
			return "", errors.New("invalid phone recording name")
		}
		owner := owners[fileops.ComparisonKey(dest)]
		if (owner != "" && owner != id) || !strings.EqualFold(filepath.Ext(rel), filepath.Ext(dest)) {
			return "", errors.New("conflicting scratch path")
		}
		if exists, err := scratchPathExists(scratch.dir, dest); err != nil || exists {
			return "", errors.New("scratch destination occupied")
		}
		file, err := verifyRecording(ctx, stage, rel, id, isrc, duration)
		if err != nil {
			return "", err
		}
		file.Path = dest
		if recorded && (previous.SHA256 != file.SHA256 || previous.ISRC != file.ISRC) {
			return "", errors.New("verified file changed")
		}
		// Pin the verified bytes before committing the record. Normal stage
		// cleanup cannot discard the only copy needed to resume a link.
		pin := scratchPin(id, file)
		if _, err := stage.linkStaged(rel, pin, nil); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
		return dest, installVerifiedScratch(scratch, id, file, func() error {
			if err := syncScratchPath(scratch.dir, pin); err != nil {
				return err
			}
			return remember(file)
		})
	}}
	out := s.runSpotifyDeemix(ctx, cfg, source, s.Registry["deemix"], source, nil, &plan, SyncOptions{})
	if out.Succeeded != 1 || plan.State.Entries[id].LocalPath != media.Path {
		return empty, false, saveErr
	}
	return media, false, saveErr
}

// Reject aliases even on a case-sensitive server, before adding a name that
// would make an existing recording ambiguous on a different filesystem.
// A discovery pass may reuse directory spellings, never file status.
// Mutation checks use a nil map to force fresh directory reads.
type scratchInventories map[string]map[string]string

func scratchPathExists(root, rel string) (bool, error) {
	return scratchInventories(nil).exists(root, rel)
}

func (cache scratchInventories) exists(root, rel string) (bool, error) {
	parts := strings.Split(rel, "/")
	for i, name := range parts {
		names := cache[root]
		if names == nil {
			entries, err := os.ReadDir(root)
			if err != nil {
				return false, err
			}
			names = make(map[string]string, len(entries))
			for _, entry := range entries {
				key := fileops.ComparisonKey(entry.Name())
				if _, ok := names[key]; ok {
					names[key] = ""
				} else {
					names[key] = entry.Name()
				}
			}
			if cache != nil {
				cache[root] = names
			}
		}
		if actual, ok := names[fileops.ComparisonKey(name)]; ok && actual != name {
			return false, errors.New("ambiguous scratch name")
		}
		root = filepath.Join(root, name)
		info, err := os.Lstat(root)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil || (i < len(parts)-1 && !info.IsDir()) || (i == len(parts)-1 && !info.Mode().IsRegular()) {
			return false, errors.New("unsafe scratch path")
		}
	}
	return true, nil
}

func scratchPin(id string, file VerifiedMedia) string {
	return ".udl-verified-" + id + "-" + file.SHA256 + ".tmp"
}

func installVerifiedScratch(scratch downloadStage, id string, file VerifiedMedia, beforeLink func() error) error {
	pin := scratchPin(id, file)
	path, err := scratch.regularPath(pin)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if n, err := io.Copy(h, f); err != nil || n != file.Size || fmt.Sprintf("%x", h.Sum(nil)) != file.SHA256 {
		return errors.New("damaged verified recording")
	}
	if _, err := scratch.linkStaged(pin, file.Path, beforeLink); err != nil {
		return err
	}
	if err := syncScratchPath(scratch.dir, file.Path); err != nil {
		return err
	}
	return os.Remove(path)
}

// Flush the file and every new directory entry up to the scratch root.
func syncScratchPath(root, rel string) error {
	for path := filepath.Join(root, rel); ; path = filepath.Dir(path) {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil || path == root {
			return err
		}
	}
}

func verifyRecording(ctx context.Context, stage downloadStage, rel, id, isrc string, duration time.Duration) (VerifiedMedia, error) {
	return verifyAudio(ctx, stage, rel, duration, func(tags spotifyMigrationLocal) bool { return tags.ISRC == isrc && (tags.ID == "" || tags.ID == id) })
}

func verifyAudio(ctx context.Context, stage downloadStage, rel string, duration time.Duration, matches func(spotifyMigrationLocal) bool) (VerifiedMedia, error) {
	var file VerifiedMedia
	path, err := stage.regularPath(rel)
	if err != nil {
		return file, err
	}
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() == 0 {
		return file, errors.New("invalid audio file")
	}
	format := strings.ToLower(filepath.Ext(rel)[1:])
	args := []string{"-f", format, "-select_streams", "a:0"}
	if format == "mp3" {
		args = append(args, "-count_packets")
	}
	tags, err := probeSpotifyTags(ctx, path, args...)
	if err != nil || !matches(tags) || tags.Duration <= 0 || (tags.Duration-duration).Abs() > spotifyMigrationDurationTolerance {
		return file, errors.New("recording does not match provider metadata")
	}
	// A truncated file can still advertise the full duration in its header.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-xerror", "-protocol_whitelist", "file", "-f", format, "-i", path, "-map", "0:a:0", "-ac", "1", "-ar", "8000", "-f", "s16le", "-")
	var samples pcmBytes
	cmd.Stdout = &samples
	if err := cmd.Run(); err != nil || samples == 0 {
		return file, errors.New("incomplete audio")
	}
	decoded := samples.duration()
	if (decoded-duration).Abs() > spotifyMigrationDurationTolerance ||
		(format == "flac" && (decoded-tags.Duration).Abs() > time.Millisecond) {
		return file, errors.New("incomplete audio")
	}
	f, err := os.Open(path)
	if err != nil {
		return file, err
	}
	defer f.Close()
	if format == "mp3" && !completeMP3(f, before.Size(), tags, decoded) {
		return file, errors.New("incomplete audio")
	}
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return file, err
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) || after.Size() != size || before.Size() != size || !before.ModTime().Equal(after.ModTime()) {
		return file, errors.New("audio changed during verification")
	}
	return VerifiedMedia{Path: rel, SHA256: fmt.Sprintf("%x", h.Sum(nil)), Size: size, ISRC: tags.ISRC}, nil
}

// An MP3 can end cleanly at any frame. Compare the number of packets actually
// read with the frame count in the first MPEG frame, past the ID3v2 tag.
func completeMP3(f *os.File, size int64, tags spotifyMigrationLocal, decoded time.Duration) bool {
	var frame [54]byte
	if _, err := f.ReadAt(frame[:], 0); err != nil || tags.Packets == 0 {
		return false
	}
	if string(frame[:3]) == "ID3" {
		var tagSize int64
		for _, b := range frame[6:10] {
			if b > 127 {
				return false
			}
			tagSize = tagSize<<7 | int64(b)
		}
		size -= tagSize + 10
		if _, err := f.ReadAt(frame[:], tagSize+10); err != nil {
			return false
		}
	}
	if frame[0] != 0xff || frame[1]&0xe0 != 0xe0 || (decoded-tags.Duration).Abs() > 250*time.Millisecond {
		return false
	}
	// The Xing/Info offset depends on MPEG version and channel mode.
	for _, offset := range []int{13, 21, 36} {
		header := frame[offset:]
		if (string(header[:4]) == "Xing" || string(header[:4]) == "Info") && header[7]&1 != 0 {
			return binary.BigEndian.Uint32(header[8:12]) == tags.Packets &&
				(header[7]&2 == 0 || int64(binary.BigEndian.Uint32(header[12:16])) <= size)
		}
	}
	if string(frame[36:40]) == "VBRI" {
		return binary.BigEndian.Uint32(frame[50:54]) == tags.Packets
	}
	// Without a frame count even truncated audio can round to Spotify's
	// duration. Never commit an unverifiable digest to the scratch record.
	return false
}

type pcmBytes int64

func (n *pcmBytes) Write(p []byte) (int, error) { *n += pcmBytes(len(p)); return len(p), nil }

func (n pcmBytes) duration() time.Duration {
	const bytesPerSecond = 16000
	return time.Duration(n/bytesPerSecond)*time.Second + time.Duration(n%bytesPerSecond)*time.Second/bytesPerSecond
}
