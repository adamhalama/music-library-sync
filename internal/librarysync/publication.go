package librarysync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
)

type Publication struct {
	SourceID string           `json:"sourceId"`
	Tracks   []PublishedTrack `json:"tracks"`
}

type PublishedTrack struct {
	SpotifyID    string `json:"spotifyId,omitempty"`
	SoundCloudID string `json:"soundcloudId,omitempty"`
	Position     int    `json:"position"`
	Title        string `json:"title"`
	Artist       string `json:"artist"`
	Outcome      string `json:"outcome"`
	Publication  string `json:"publication"`
	SHA256       string `json:"sha256,omitempty"`
	Playback     string `json:"playback"`
	AudioID      string `json:"audioId,omitempty"`
}

// PublishPlaylist accepts one dedicated server configuration. No peer, local
// filename search, or Syncthing sequence is involved in this manual scan.
func PublishPlaylist(ctx context.Context, cfg config.Config, id string, syncer *engine.Syncer, request *engine.PublicationRequest) (Publication, error) {
	var result Publication
	scanner, err := publicationScanner(cfg, id)
	if err != nil {
		return result, err
	}
	source := cfg.Sources[0]
	if id == engine.LikesSourceID {
		return scanner.publishLikes(ctx, cfg, syncer, request)
	}
	err = syncer.WithVerifiedSpotify(ctx, cfg, source, request, func(tracks []engine.VerifiedTrack) error {
		files := map[string]engine.VerifiedMedia{}
		results := map[string]PublishedTrack{}
		for _, track := range tracks {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, ok := results[track.ID]; ok {
				continue
			}
			row := PublishedTrack{SpotifyID: track.ID, Title: track.Title, Artist: track.Artist, Outcome: "failed", Publication: "unpublished", Playback: "unavailable"}
			file := track.Media
			if track.Skipped {
				row.Outcome = "skipped"
			} else if file.Path != "" {
				var added bool
				var err error
				if request != nil && request.RetryPlayback {
					if err := verifyPublishedFile(ctx, scanner.settings.Root, id, file.Path, file.SHA256); err != nil {
						return err
					}
				} else {
					added, err = PublishTrack(ctx, source.TargetDir, scanner.settings.Root, id, file.Path, file.SHA256)
				}
				if added && err != nil {
					// The link is visible but its durability is uncertain. A retry
					// checks both files before reporting an outcome.
					return errors.New("publication interrupted while finalizing a file")
				}
				if err == nil {
					row.Publication = "published"
					row.SHA256 = file.SHA256
					row.Outcome = "present"
					if added {
						row.Outcome = "new"
					}
					files[track.ID] = file
				}
			}
			results[track.ID] = row
		}
		scanner.confirmPlayback(ctx, files, results, 2*time.Minute)
		result.SourceID = id
		result.Tracks = make([]PublishedTrack, 0, len(tracks))
		for _, track := range tracks {
			row := results[track.ID]
			row.Position = track.Position
			result.Tracks = append(result.Tracks, row)
		}
		return ctx.Err()
	})
	return result, err
}

func publicationScanner(cfg config.Config, id string) (Scanner, error) {
	if cfg.LibrarySync == nil || cfg.LibrarySync.PublishSource != id || !validPublishSourceID(id) || len(cfg.Sources) != 1 {
		return Scanner{}, errors.New("publication requires one allowlisted source")
	}
	src := cfg.Sources[0]
	extension := ".spotify"
	supported := src.Type == config.SourceTypeSpotify && src.Adapter.Kind == "deemix"
	if id == engine.LikesSourceID {
		extension = ".scdl"
		supported = src.Type == config.SourceTypeSoundCloud && src.Adapter.Kind == "scdl"
	}
	if src.ID != id || !src.Enabled || !supported || src.Sync.AppendOnly || cfg.Rekordbox != nil {
		return Scanner{}, errors.New("publication requires an enabled Spotify deemix or SoundCloud Likes source")
	}
	if err := config.Validate(cfg); err != nil {
		return Scanner{}, err
	}
	settings := *cfg.LibrarySync
	settings.Syncthing = config.LibrarySyncthing{}
	cfg.LibrarySync = &settings
	state := cfg.Defaults.StateDir
	roots := []string{src.TargetDir, settings.Root, state}
	for i, root := range roots {
		if err := validateCanonicalRoot("publication", root); err != nil {
			return Scanner{}, err
		}
		if expanded, err := config.ExpandPath(root); err != nil || expanded != root || strings.Contains(root, "$") {
			return Scanner{}, errors.New("publication requires literal paths")
		}
		for _, other := range roots[:i] {
			if err := validateDisjointRoots(root, other); err != nil {
				return Scanner{}, err
			}
		}
	}
	if strings.TrimSpace(src.StateFile) != src.StateFile || !strings.HasSuffix(src.StateFile, extension) || filepath.Base(src.StateFile) != src.StateFile || strings.Contains(src.StateFile, "$") {
		return Scanner{}, fmt.Errorf("publication requires a %s state filename", extension)
	}
	path := filepath.Join(state, src.StateFile)
	controls := []string{path, path + ".lock", path + ".verified.json", settings.Navidrome.ScanLock}
	if settings.Navidrome.PasswordFile != "" {
		controls = append(controls, settings.Navidrome.PasswordFile)
	}
	seen := map[string]bool{}
	for _, name := range controls {
		if name == "" || strings.TrimSpace(name) != name || filepath.Clean(name) != name || strings.Contains(name, "$") || containsPath(src.TargetDir, name) || containsPath(settings.Root, name) || seen[comparisonKey(name)] {
			return Scanner{}, errors.New("publication requires separate private state, lock and credential paths")
		}
		seen[comparisonKey(name)] = true
		if err := validateCanonicalRoot("control", filepath.Dir(name)); err != nil {
			return Scanner{}, err
		}
		if info, err := os.Lstat(name); !os.IsNotExist(err) && (err != nil || !info.Mode().IsRegular() || multipleLinks(info)) {
			return Scanner{}, fmt.Errorf("unsafe publication control file %q", name)
		}
	}
	scanner, err := NewScanner(cfg, ScanOptions{})
	if err == nil && (scanner.settings.Root != settings.Root || scanner.settings.Navidrome != settings.Navidrome) {
		return Scanner{}, errors.New("publication paths changed during resolution")
	}
	return scanner, err
}
