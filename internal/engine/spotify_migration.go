package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/fileops"
)

type spotifyMigrationDependencies struct {
	enumerate func(context.Context, string) ([]spotifyRemoteTrack, error)
	lookup    func(context.Context, string) spotifyMigrationTags
	readTags  spotifyMigrationTagReader
	now       func() time.Time
}

// MigrateSpotDLToDeemix plans or applies a migration in a single explicit config
// file. It reads a complete playlist snapshot once and never invokes an adapter.
func MigrateSpotDLToDeemix(ctx context.Context, configPath string, ids []string, apply bool, out io.Writer) error {
	var lookup *spotifyDeezerLookup
	credentialsChecked := false
	return migrateSpotDLToDeemix(ctx, configPath, ids, apply, out, spotifyMigrationDependencies{
		enumerate: enumerateSpotifyPlaylistTracksViaEmbed,
		lookup: func(ctx context.Context, id string) spotifyMigrationTags {
			if !credentialsChecked {
				credentialsChecked = true
				if creds, err := resolveSpotifyCredentialsFn(); err == nil {
					candidate := newSpotifyDeezerLookup(creds)
					if _, err := candidate.accessToken(ctx); err == nil {
						lookup = candidate
					}
				}
			}
			if lookup != nil {
				if track, err := lookup.spotifyTrack(ctx, id); err == nil {
					names := make([]string, 0, len(track.Artists))
					for _, artist := range track.Artists {
						names = append(names, artist.Name)
					}
					return spotifyMigrationTags{
						Title: track.Name, Artist: strings.Join(names, ", "),
						Duration: time.Duration(track.DurationMS) * time.Millisecond, ISRC: track.ExternalIDs.ISRC,
					}
				}
			}
			return fetchSpotifyMigrationEmbedTags(ctx, id)
		},
		readTags: readSpotifyMigrationTags,
		now:      time.Now,
	})
}

type migrationFile struct {
	path    string
	payload []byte
	mode    os.FileMode
}

type spotifyMigrationPlan struct {
	source       config.Source
	playlistID   string
	targetDir    string
	legacy       migrationFile
	stateName    string
	state        migrationFile
	tracks       []spotifyMigrationTrack
	newIDs       []string
	unclassified int
	ambiguous    int
	untagged     int
}

func migrateSpotDLToDeemix(ctx context.Context, path string, ids []string, apply bool, out io.Writer, deps spotifyMigrationDependencies) error {
	if len(ids) == 0 {
		return fmt.Errorf("select at least one source with --source")
	}
	if strings.TrimSpace(os.Getenv("UDL_STATE_DIR")) != "" {
		return fmt.Errorf("clear UDL_STATE_DIR before migrating so the config and sync use the same state directory")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	original, err := readMigrationFile(path, false)
	if err != nil {
		return err
	}
	cfg, err := config.ParseSingleFile(path, original.payload)
	if err != nil {
		return err
	}
	if err := config.Validate(cfg); err != nil {
		return err
	}
	plans, err := selectSpotifyMigrationSources(cfg, ids)
	if err != nil {
		return err
	}
	stateNames := map[string]string{}
	for i := range plans {
		p := &plans[i]
		stateNames[p.source.ID] = p.stateName
	}
	updated, err := rewriteSpotifyMigrationConfig(original.payload, stateNames)
	if err != nil {
		return err
	}
	after, err := config.ParseSingleFile(path, updated)
	if err != nil {
		return err
	}
	if err := config.Validate(after); err != nil {
		return err
	}
	for i := range plans {
		if err := plans[i].build(ctx, deps, out); err != nil {
			return fmt.Errorf("source %q: %w", plans[i].source.ID, err)
		}
	}
	if !apply {
		return nil
	}
	for _, p := range plans {
		if p.ambiguous != 0 {
			return fmt.Errorf("source %q has %d ambiguous tracks with possible existing files", p.source.ID, p.ambiguous)
		}
		if len(p.newIDs) > 0 && p.untagged > 0 {
			return fmt.Errorf("source %q has %d unmatched local files without enough tags to rule out a new-track candidate", p.source.ID, p.untagged)
		}
		if p.unclassified != 0 {
			return fmt.Errorf("source %q has %d new candidates without enough metadata to rule out an existing file", p.source.ID, p.unclassified)
		}
		state, err := decodeSpotifySyncState(p.state.payload)
		if err != nil {
			return err
		}
		if err := p.verify(state, nil); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := applySpotifyMigration(original, updated, plans, deps.now().UTC(), out); err != nil {
		return err
	}
	current, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reload migrated config: %w", err)
	}
	if !bytes.Equal(current, updated) {
		return fmt.Errorf("config changed after migration: %s", path)
	}
	for _, p := range plans {
		current, err := os.ReadFile(p.state.path)
		if err != nil {
			return fmt.Errorf("reload migrated state: %w", err)
		}
		if !bytes.Equal(current, p.state.payload) {
			return fmt.Errorf("state changed after migration: %s", p.state.path)
		}
		state, err := decodeSpotifySyncState(current)
		if err != nil {
			return err
		}
		if err := p.verify(state, out); err != nil {
			return err
		}
	}
	return nil
}

func selectSpotifyMigrationSources(cfg config.Config, ids []string) ([]spotifyMigrationPlan, error) {
	sources := map[string]config.Source{}
	usedStates := map[string]string{}
	for _, source := range cfg.Sources {
		sources[source.ID] = source
		if source.StateFile != "" {
			state, err := migrationStatePath(cfg, source.StateFile)
			if err != nil {
				return nil, err
			}
			usedStates[state] = source.ID
			if source.Adapter.Kind == "deemix" {
				resolved, err := migrationStatePath(cfg, resolveSpotifyStateStore(source.StateFile).WritePath)
				if err != nil {
					return nil, err
				}
				usedStates[resolved] = source.ID
			}
		}
	}
	var plans []spotifyMigrationPlan
	seen := map[string]bool{}
	for _, id := range ids {
		source, ok := sources[id]
		if !ok {
			return nil, fmt.Errorf("unknown source %q", id)
		}
		if seen[id] {
			return nil, fmt.Errorf("source %q selected more than once", id)
		}
		seen[id] = true
		if source.Type != config.SourceTypeSpotify || source.Adapter.Kind != "spotdl" {
			return nil, fmt.Errorf("source %q must have type spotify and adapter.kind spotdl (found %s/%s)", id, source.Type, source.Adapter.Kind)
		}
		playlistID, err := resolveSpotifyPlaylistID(source.URL)
		if err != nil {
			return nil, fmt.Errorf("source %q requires a Spotify playlist: %w", id, err)
		}
		target, err := config.ResolveTargetDir(source.TargetDir)
		if err != nil {
			return nil, err
		}
		target, err = filepath.Abs(target)
		if err != nil {
			return nil, err
		}
		if info, err := os.Stat(target); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("source %q target_dir is unavailable: %s", id, target)
		}
		oldPath, err := config.ResolveStateFile(cfg.Defaults.StateDir, source.StateFile)
		if err != nil {
			return nil, err
		}
		name := resolveSpotifyStateStore(source.StateFile).WritePath
		if name == source.StateFile {
			name += ".deemix.sync.spotify"
		}
		newPath, err := migrationStatePath(cfg, name)
		if err != nil {
			return nil, err
		}
		if owner, used := usedStates[newPath]; used {
			return nil, fmt.Errorf("source %q new state path overlaps source %q: %s", id, owner, newPath)
		}
		// Check both the configured path and resolved path so a dangling
		// symlink also counts as an occupied destination.
		rawNew, err := config.ResolveStateFile(cfg.Defaults.StateDir, name)
		if err != nil {
			return nil, err
		}
		if _, err := os.Lstat(rawNew); !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("source %q requires an unused state path: %s", id, rawNew)
		}
		legacy, err := readMigrationFile(oldPath, true)
		if err != nil {
			return nil, err
		}
		usedStates[newPath] = id
		plans = append(plans, spotifyMigrationPlan{
			source: source, playlistID: playlistID, targetDir: target, legacy: legacy, stateName: name,
			state: migrationFile{path: newPath, mode: 0o644},
		})
	}
	return plans, nil
}

func migrationStatePath(cfg config.Config, raw string) (string, error) {
	path, err := config.ResolveStateFile(cfg.Defaults.StateDir, raw)
	if err != nil {
		return "", err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return fileops.ResolveSymlinks(path)
}

func (p *spotifyMigrationPlan) build(ctx context.Context, deps spotifyMigrationDependencies, out io.Writer) error {
	remote, err := deps.enumerate(ctx, p.playlistID)
	if err != nil {
		return err
	}
	files, err := scanSpotifyMigrationMedia(ctx, p.targetDir, deps.readTags)
	if err != nil {
		return err
	}
	p.tracks, err = mergeLegacyMigrationState(remote, p.legacy.payload)
	if err != nil {
		return err
	}
	matches := matchSpotifyMigration(p.tracks, files)
	for i, t := range p.tracks {
		if err := ctx.Err(); err != nil {
			return err
		}
		match, found := matches[t.ID]
		if found && match.Method == "ID" {
			continue
		}
		needNames := t.Title == "" || t.Title == t.ID || t.Artist == "" || t.Duration == 0
		needISRC := len(matches) < len(files) && t.ISRC == ""
		if !needNames && !needISRC {
			continue
		}
		meta := deps.lookup(ctx, t.ID)
		if needNames && meta.Title != "" && meta.Artist != "" {
			p.tracks[i].Title, p.tracks[i].Artist = meta.Title, meta.Artist
		}
		if t.Duration == 0 {
			p.tracks[i].Duration = meta.Duration
		}
		if t.ISRC == "" {
			p.tracks[i].ISRC = normalizeMigrationISRC(meta.ISRC)
		}
	}
	matches = matchSpotifyMigration(p.tracks, files)
	counts := map[string]int{}
	used := map[int]bool{}
	var state bytes.Buffer
	allNewHaveISRC := true
	for i, t := range p.tracks {
		m, ok := matches[t.ID]
		if !ok {
			p.newIDs = append(p.newIDs, t.ID)
			allNewHaveISRC = allNewHaveISRC && t.ISRC != ""
			continue
		}
		local := files[m.Local]
		if t.Title == "" || t.Title == t.ID {
			p.tracks[i].Title, p.tracks[i].Artist = local.Title, local.Artist
		}
		used[m.Local] = true
		counts[m.Method]++
		fmt.Fprintln(&state, formatSpotifyStateLine(t.ID, spotifyStateEntry{
			DisplayName: spotifyTrackLocalTitle(p.tracks[i].spotifyRemoteTrack),
			LocalPath:   local.Path,
		}))
	}
	p.state.payload = state.Bytes()
	var duplicate, unmatched []string
	for i, file := range files {
		if used[i] {
			continue
		}
		sameRecording := slices.ContainsFunc(p.tracks, func(t spotifyMigrationTrack) bool {
			_, seeded := matches[t.ID]
			return seeded && (migrationIDsMatch(t, file) || migrationISRCsMatch(t, file))
		})
		if sameRecording {
			duplicate = append(duplicate, file.Path)
		} else {
			unmatched = append(unmatched, file.Path)
			hasCompleteTags := file.Artist != "" && file.Title != "" && file.Duration > 0
			hasComparableISRC := file.ISRC != "" && allNewHaveISRC
			if file.ID == "" && !hasCompleteTags && !hasComparableISRC {
				p.untagged++
			}
		}
	}
	labels := map[string]string{}
	for _, track := range p.tracks {
		if _, ok := matches[track.ID]; ok {
			continue
		}
		possible := slices.ContainsFunc(files, func(f spotifyMigrationLocal) bool {
			return migrationIDsMatch(track, f) || migrationISRCsMatch(track, f) || migrationTagsMatch(track, f)
		})
		switch {
		case possible:
			p.ambiguous++
			labels[track.ID] = "Ambiguous existing match"
		case len(unmatched) > 0 && (track.Title == "" || track.Title == track.ID || track.Artist == "" || track.Duration <= 0):
			p.unclassified++
			labels[track.ID] = "Needs metadata"
		default:
			labels[track.ID] = "New"
		}
	}
	fmt.Fprintf(out, "[%s] remote=%d matched by ID=%d ISRC=%d tags=%d new=%d unmatched local=%d\n",
		p.source.ID, len(p.tracks), counts["ID"], counts["ISRC"], counts["tags"], len(p.newIDs)-p.ambiguous-p.unclassified, len(unmatched))
	for _, track := range p.tracks {
		if label, ok := labels[track.ID]; ok {
			fmt.Fprintf(out, "  %s %s (%s)\n", label, quoteMigrationDisplay(spotifyTrackLocalTitle(track.spotifyRemoteTrack)), track.ID)
		}
	}
	for _, file := range unmatched {
		fmt.Fprintf(out, "  Unmatched %s\n", quoteMigrationDisplay(file))
	}
	for _, file := range duplicate {
		fmt.Fprintf(out, "  Duplicate local copy %s\n", quoteMigrationDisplay(file))
	}
	if len(p.newIDs) > 0 && p.untagged > 0 {
		fmt.Fprintf(out, "  %d unmatched local files lack enough tags to verify the new candidates\n", p.untagged)
	}
	return nil
}

func quoteMigrationDisplay(value string) string {
	return strconv.Quote(strings.ReplaceAll(value, "\u00a0", " "))
}

func mergeLegacyMigrationState(remote []spotifyRemoteTrack, payload []byte) ([]spotifyMigrationTrack, error) {
	state, err := decodeSpotifySyncState(payload)
	if err != nil {
		return nil, err
	}
	legacy := map[string]spotDLSyncSong{}
	if bytes.HasPrefix(bytes.TrimSpace(payload), []byte("{")) {
		var decoded spotDLSyncStateFile
		if err := json.NewDecoder(bytes.NewReader(payload)).Decode(&decoded); err != nil {
			return nil, fmt.Errorf("decode spotDL state: %w", err)
		}
		for _, song := range decoded.Songs {
			id := extractSpotifyTrackID(song.SongID)
			if id == "" {
				id = spotifyMigrationTagID(song.URL)
			}
			legacy[id] = song
		}
	}
	tracks := make([]spotifyMigrationTrack, 0, len(remote))
	for _, t := range remote {
		song := legacy[t.ID]
		if t.Title == "" || t.Title == t.ID {
			t.Title = song.Name
		}
		if t.Artist == "" {
			t.Artist = song.Artist
			if t.Artist == "" {
				t.Artist = strings.Join(parseSpotDLArtists(song.Artists), ", ")
			}
		}
		if t.Duration <= 0 {
			t.Duration = time.Duration(song.Duration * float64(time.Second))
		}
		tracks = append(tracks, spotifyMigrationTrack{
			spotifyRemoteTrack: t, ISRC: normalizeMigrationISRC(song.ISRC), Path: state.Entries[t.ID].LocalPath,
		})
	}
	return tracks, nil
}

func (p spotifyMigrationPlan) verify(state spotifySyncState, out io.Writer) error {
	remote := make([]spotifyRemoteTrack, 0, len(p.tracks))
	for _, t := range p.tracks {
		remote = append(remote, t.spotifyRemoteTrack)
	}
	_, _, _, planned, _, _ := buildSpotifyPreflight(remote, state, p.targetDir, SoundCloudModeScanGaps)
	if !slices.Equal(planned, p.newIDs) {
		return fmt.Errorf("source %q deemix gap scan disagrees with migration matches (planned %d, expected %d); check the unmatched tracks and local files",
			p.source.ID, len(planned), len(p.newIDs))
	}
	if out != nil {
		fmt.Fprintf(out, "[%s] post-apply deemix dry run (--scan-gaps): %d would download\n", p.source.ID, len(planned))
		for _, track := range remote {
			if slices.Contains(planned, track.ID) {
				fmt.Fprintf(out, "  Would download %s (%s)\n", quoteMigrationDisplay(spotifyTrackLocalTitle(track)), track.ID)
			}
		}
	}
	return nil
}

func fetchSpotifyMigrationEmbedTags(ctx context.Context, id string) spotifyMigrationTags {
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://open.spotify.com/embed/track/"+id, nil)
	if err != nil {
		return spotifyMigrationTags{}
	}
	resp, err := client.Do(req)
	if err != nil {
		return spotifyMigrationTags{}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return spotifyMigrationTags{}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return spotifyMigrationTags{}
	}
	match := spotifyNextDataPattern.FindSubmatch(body)
	if len(match) < 2 {
		return spotifyMigrationTags{}
	}
	var data struct {
		Props struct {
			PageProps struct {
				State struct {
					Data struct {
						Entity struct {
							Title    string `json:"title"`
							Duration int64  `json:"duration"`
							Artists  []struct {
								Name string `json:"name"`
							} `json:"artists"`
						} `json:"entity"`
					} `json:"data"`
				} `json:"state"`
			} `json:"pageProps"`
		} `json:"props"`
	}
	if json.Unmarshal(match[1], &data) != nil {
		return spotifyMigrationTags{}
	}
	entity := data.Props.PageProps.State.Data.Entity
	var names []string
	for _, artist := range entity.Artists {
		names = append(names, artist.Name)
	}
	return spotifyMigrationTags{
		Title: entity.Title, Artist: strings.Join(names, ", "),
		Duration: time.Duration(entity.Duration) * time.Millisecond,
	}
}
