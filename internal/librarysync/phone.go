package librarysync

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/jaa/update-downloads/internal/auth"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
)

var (
	phonePlaylistURL = regexp.MustCompile(`^https://open\.spotify\.com/playlist/[A-Za-z0-9]{22}/?(\?[^#]*)?$`)
	phoneSetURL      = regexp.MustCompile(`^https://soundcloud\.com/[A-Za-z0-9_-]+/sets/[A-Za-z0-9_-]+(/s-[A-Za-z0-9_-]+)?/?$`)
)

// ValidatePhoneConfig checks the source and filesystem without contacting a
// provider. The Mac transfer reads the same configuration as the downloader.
func ValidatePhoneConfig(cfg config.Config, id string) error {
	if cfg.LibrarySync == nil || cfg.LibrarySync.PublishSource != id || !validPublishSourceID(id) || id == engine.LikesSourceID || len(cfg.Sources) != 1 || cfg.Rekordbox != nil {
		return errors.New("phone publication requires one allowlisted playlist or set")
	}
	source := cfg.Sources[0]
	if source.ID != id || !source.Enabled || config.Validate(cfg) != nil {
		return errors.New("invalid or disabled phone source")
	}
	state := cfg.Defaults.StateDir
	path := filepath.Join(state, source.StateFile)
	controls := []string{path, path + ".lock", path + ".verified.json"}
	if strings.HasPrefix(id, "spotify-") {
		if id == "spotify-" || source.Type != config.SourceTypeSpotify || source.Adapter.Kind != "deemix" || source.Sync.AppendOnly || !phonePlaylistURL.MatchString(source.URL) || !strings.HasSuffix(source.StateFile, ".spotify") {
			return errors.New("phone Spotify publication requires a deemix playlist")
		}
	} else {
		if source.Type != config.SourceTypeSoundCloud || source.Adapter.Kind != "scdl" || !source.Sync.AppendOnly || !phoneSetURL.MatchString(source.URL) || !strings.HasSuffix(source.StateFile, ".scdl") {
			return errors.New("phone SoundCloud publication requires an append-only scdl set")
		}
		archive, err := config.ResolveArchiveFile(state, cfg.Defaults.ArchiveFile, id)
		if err != nil || cfg.Defaults.ArchiveFile != "archive.txt" {
			return errors.New("phone sets require a private per-source archive")
		}
		controls = append(controls, archive)
	}
	if filepath.Base(source.StateFile) != source.StateFile || strings.TrimSpace(source.StateFile) != source.StateFile || strings.ContainsAny(source.StateFile, "$\\\r\n") {
		return errors.New("phone publication requires a literal state filename")
	}
	roots := []string{source.TargetDir, cfg.LibrarySync.Root, state}
	for i, root := range roots {
		if err := validateCanonicalRoot("publication", root); err != nil {
			return err
		}
		if expanded, err := config.ExpandPath(root); err != nil || expanded != root || strings.Contains(root, "$") {
			return errors.New("phone publication requires literal paths")
		}
		for _, other := range roots[:i] {
			if err := validateDisjointRoots(root, other); err != nil {
				return err
			}
		}
	}
	for _, name := range controls {
		if info, err := os.Lstat(name); !os.IsNotExist(err) && (err != nil || !info.Mode().IsRegular() || multipleLinks(info)) {
			return errors.New("unsafe phone publication control file")
		}
	}
	return nil
}

// Disable interactive fallback during credential checks. The provider runs
// with the same systemd credential directory and no environment overrides.
func phoneCredentials(source config.Source, discover bool) error {
	unavailable := errors.New("phone publication requires systemd provider credentials")
	noKeychain := func(string, ...string) ([]byte, error) { return nil, unavailable }
	if source.Type == config.SourceTypeSoundCloud {
		clientID, origin, err := (auth.SoundCloudClientIDResolver{Command: noKeychain}).ResolveWithSource()
		if err != nil || origin != auth.CredentialStorageSourceSystemd || strings.ContainsAny(clientID, "\r\n") {
			return unavailable
		}
		// scdl also reads its own config, including any saved OAuth token.
		path, err := auth.SCDLConfigPath(source.TargetDir)
		if err != nil {
			return unavailable
		}
		if info, err := os.Lstat(path); !os.IsNotExist(err) && (err != nil || !info.Mode().IsRegular() || info.Size() != 0) {
			return errors.New("phone sets require an empty scdl configuration")
		}
		return nil
	}
	creds, origin, err := (auth.SpotifyCredentialsResolver{
		Command: noKeychain,
		HomeDir: func() (string, error) { return "", unavailable },
	}).ResolveWithSource()
	if err != nil || origin != auth.CredentialStorageSourceSystemd || strings.ContainsAny(creds.ClientID+creds.ClientSecret, "\r\n") {
		return unavailable
	}
	if !discover {
		arl, origin, err := (auth.DeemixARLResolver{Command: noKeychain}).ResolveWithSource()
		if err != nil || origin != auth.CredentialStorageSourceSystemd || strings.ContainsAny(arl, "\r\n") {
			return unavailable
		}
	}
	return nil
}

// PublishPhone accepts only discovery or an explicit selection. A receipt
// commits the verified file for Mac transfer while the source lock is held.
func PublishPhone(ctx context.Context, cfg config.Config, id string, syncer *engine.Syncer, request *engine.PublicationRequest) (Publication, error) {
	var result Publication
	if err := ValidatePhoneConfig(cfg, id); err != nil {
		return result, err
	}
	if !request.ValidPhoneSource(id) {
		return result, errors.New("phone publication requires download history and an explicit request")
	}
	source := cfg.Sources[0]
	if err := phoneCredentials(source, request.Discover); err != nil {
		return result, err
	}
	verify := syncer.WithVerifiedSpotify
	if source.Type == config.SourceTypeSoundCloud {
		verify = syncer.WithPhoneSoundCloud
	}
	err := verify(ctx, cfg, source, request, func(tracks []engine.VerifiedTrack) error {
		rows := make(map[string]PublishedTrack)
		result.SourceID = id
		for _, track := range tracks {
			if err := ctx.Err(); err != nil {
				return err
			}
			if request.Discover || !request.Selected(track.ID) || request.PhoneKnown[track.ID] {
				return errors.New("unexpected track in phone publication")
			}
			row, seen := rows[track.ID]
			if !seen {
				var err error
				row, err = publishPhoneTrack(ctx, cfg, source, track)
				if err != nil {
					return err
				}
				rows[track.ID] = row
			}
			row.Position = track.Position
			result.Tracks = append(result.Tracks, row)
		}
		return ctx.Err()
	})
	if err != nil {
		return Publication{}, err
	}
	return result, nil
}

func publishPhoneTrack(ctx context.Context, cfg config.Config, source config.Source, track engine.VerifiedTrack) (PublishedTrack, error) {
	row := PublishedTrack{Title: track.Title, Artist: track.Artist, Outcome: "failed", Publication: "unpublished", Playback: "unavailable"}
	if source.Type == config.SourceTypeSoundCloud {
		row.SoundCloudID = track.ID
	} else {
		row.SpotifyID = track.ID
	}
	file := track.Media
	if track.Skipped {
		row.Outcome = "skipped"
		return row, nil
	}
	if file.Path == "" || filepath.Base(file.Path) != file.Path || file.Size <= 0 || !validSHA256Hex(file.SHA256) {
		return row, nil
	}
	allowM4A := source.Type == config.SourceTypeSoundCloud
	if _, err := validatePublishMedia(file.Path, allowM4A); err != nil {
		return row, nil
	}
	// A conflicting destination cannot satisfy a pending receipt. Leave it
	// out of the recovery journal so it cannot block other selections.
	library := localFS{root: cfg.LibrarySync.Root}
	relative := source.ID + "/" + file.Path
	if existing, err := library.Stat(ctx, relative); err != nil {
		return row, ctx.Err()
	} else if existing != nil {
		if sum, err := library.Hash(ctx, relative); err != nil || sum != file.SHA256 {
			return row, ctx.Err()
		}
	}
	if err := engine.PreparePhoneFile(cfg, source, track); err != nil {
		return row, err
	}
	added, err := publishTrack(ctx, source.TargetDir, cfg.LibrarySync.Root, source.ID, file.Path, file.SHA256, allowM4A)
	if err != nil {
		if added {
			return row, errors.New("phone publication interrupted while finalizing a file")
		}
		return row, nil
	}
	if err := engine.RecordPhoneFile(cfg, source, track); err != nil {
		return row, err
	}
	row.Publication, row.SHA256, row.Outcome = "published", file.SHA256, "present"
	if added {
		row.Outcome = "new"
	}
	return row, nil
}
