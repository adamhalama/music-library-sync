package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/jaa/update-downloads/internal/auth"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/fileops"
)

type phoneSetHistory struct {
	pinned  map[string]bool
	state   string
	paths   map[string]string
	archive map[string]bool
	digest  [32]byte
}

func readPhoneSetHistory(state, archive string, src config.Source) (phoneSetHistory, error) {
	h := phoneSetHistory{state: state, paths: map[string]string{}, archive: map[string]bool{}}
	hash := sha256.New()
	for _, path := range []string{state, archive} {
		data, err := readPrivateFile(path)
		if err != nil || len(data) == 0 || data[len(data)-1] != '\n' {
			return h, errPhone
		}
		fmt.Fprintf(hash, "%q %x\n", path, sha256.Sum256(data))
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
				continue
			}
			if len(fields) < 2 || fields[0] != "soundcloud" || !phoneID(src, fields[1]) {
				return h, errPhone
			}
			id := fields[1]
			if path == archive {
				if len(fields) != 2 {
					return h, errPhone
				}
				h.archive[id] = true
				continue
			}
			if len(fields) < 3 {
				return h, errPhone
			}
			rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), fields[0]))
			name := strings.TrimSpace(strings.TrimPrefix(rest, id))
			if old, ok := h.paths[id]; ok && old != name {
				return h, errPhone
			}
			h.paths[id] = name
		}
	}
	if len(h.archive) == 0 || len(h.paths) == 0 {
		return h, errPhone
	}
	copy(h.digest[:], hash.Sum(nil))
	return h, nil
}

func (h phoneSetHistory) receipt(id string) string { return h.state + "." + id + ".media.json" }

// An interrupted publication can reuse only verified bytes with an approval,
// both history entries and a direct path in the private download folder.
func (h phoneSetHistory) existing(src config.Source, req *PublicationRequest, id string) (VerifiedMedia, string, error) {
	var file VerifiedMedia
	if req.PhoneKnown[id] {
		return file, "present", nil
	}
	data, err := readPrivateFile(h.receipt(id))
	if os.IsNotExist(err) {
		if h.paths[id] != "" || h.archive[id] {
			return file, "present", nil
		}
		return file, "new", nil
	}
	if err != nil || !req.PhoneApproved[id] || !h.archive[id] || decodePhoneMedia(data, &file) != nil ||
		!validLikesPath(file.Path) || filepath.Base(file.Path) != file.Path ||
		h.paths[id] != filepath.Join(src.TargetDir, file.Path) || file.Size <= 0 || !lowerSHA256(file.SHA256) {
		return file, "", errPhone
	}
	if _, err := file.VerifyIn(src.TargetDir); err != nil {
		return file, "", errPhone
	}
	return file, "new", nil
}

func protectedSetTitle(title string, names []string) bool {
	key := func(name string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
				return r
			}
			return -1
		}, fileops.ComparisonKey(name))
	}
	a := key(title)
	for _, name := range names {
		b := key(strings.TrimSuffix(name, filepath.Ext(name)))
		if strings.Contains(a, b) || strings.Contains(b, a) {
			return true
		}
	}
	return false
}

// WithPhoneSoundCloud runs only an explicit selection. The downloader sees
// one provider ID at a time and never receives the set URL or live history.
func (s *Syncer) WithPhoneSoundCloud(ctx context.Context, cfg config.Config, source config.Source, request *PublicationRequest, publish func([]VerifiedTrack) error) error {
	if !request.ValidPhoneSource(source.ID) || !request.soundCloud || len(request.PhoneKnown) == 0 ||
		!request.Discover && (publish == nil || request.phoneApproval == nil) ||
		!source.Enabled || !source.Sync.AppendOnly || config.ValidateAppendOnlySource(source) != nil ||
		!phoneSetURL.MatchString(source.URL) || !soundCloudSignInStillAnonymous(source) {
		return errPhone
	}
	for _, arg := range source.Adapter.ExtraArgs {
		switch arg {
		case "--no-original", "--no-playlist-folder", "--onlymp3", "--hide-progress", "--hidewarnings":
		default:
			return errPhone
		}
	}
	state, err := config.ResolveStateFile(cfg.Defaults.StateDir, source.StateFile)
	if err != nil {
		return errPhone
	}
	archive, err := ResolveSoundCloudArchivePath(source, cfg.Defaults)
	if err != nil || state == archive {
		return errPhone
	}
	ctx, release, busy, err := LockSourceState(ctx, state)
	if err != nil || busy {
		return errors.New("cannot lock SoundCloud source")
	}
	defer release()
	for _, path := range []string{archive, state} {
		if err := finishSetRow(source, request, state, path); err != nil {
			return err
		}
	}
	h, err := readPhoneSetHistory(state, archive, source)
	if err != nil {
		return err
	}
	if err := h.recover(source, request, archive); err != nil {
		return err
	}
	request.digest.Write(h.digest[:])
	// Unrecorded scratch files must not become candidates for another transfer.
	entries, err := os.ReadDir(source.TargetDir)
	if err != nil {
		return errPhone
	}
	owners := map[string]bool{}
	for _, path := range h.paths {
		owners[path] = true
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), stagePrefix(source.ID)) {
			continue
		}
		if !entry.Type().IsRegular() || !owners[filepath.Join(source.TargetDir, entry.Name())] && !h.pinned[entry.Name()] {
			return errPhone
		}
	}
	clientID, origin, err := resolveSoundCloudClientIDWithSourceFn()
	if err != nil || origin != auth.CredentialStorageSourceSystemd || clientID == "" || strings.ContainsAny(clientID, "\r\n") {
		return errors.New("SoundCloud guest credentials unavailable")
	}
	tracks, err := phoneSetListing(ctx, source.URL, clientID)
	if err != nil {
		return err
	}
	reuse := map[string]VerifiedMedia{}
	for _, track := range tracks {
		id := track.id()
		file, status, err := h.existing(source, request, id)
		if err != nil {
			// A partial or damaged receipt is never permission to transfer again.
			status = "unknown"
		}
		if status == "new" {
			status = track.status()
			if protectedSetTitle(track.Title, request.PhoneProtected) {
				status = "unknown"
			}
		}
		if file.Path != "" {
			reuse[id] = file
		}
		if err := request.Observe(id, track.Title, track.User.Name, max(0, track.Duration), status); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := request.Validate(); err != nil || request.Discover {
		return err
	}
	current, err := readPhoneSetHistory(state, archive, source)
	if err != nil || current.digest != h.digest {
		return ErrDiscoveryChanged
	}
	var result []VerifiedTrack
	done := map[string]VerifiedMedia{}
	for i, track := range tracks {
		id := track.id()
		if !request.Selected(id) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		file, ok := done[id]
		if !ok {
			progress := request.startTransfer(id)
			file = reuse[id]
			if file.Path == "" {
				file, err = s.downloadPhoneSetTrack(ctx, cfg, source, h, archive, track, progress)
			}
			if err == nil {
				_, err = file.VerifyIn(source.TargetDir)
			}
			if err != nil {
				progress.finish("failed", 0)
				return errors.New("could not verify the selected SoundCloud track")
			}
			progress.finish("success", file.Size)
			done[id] = file
		}
		result = append(result, VerifiedTrack{SpotifyPlaylistTrack: SpotifyPlaylistTrack{
			ID: id, Title: track.Title, Artist: track.User.Name, Position: i + 1,
		}, Media: file})
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return publish(result)
}

func (s *Syncer) downloadPhoneSetTrack(ctx context.Context, cfg config.Config, source config.Source, h phoneSetHistory, archive string, t phoneSetTrack, progress *transferProgress) (VerifiedMedia, error) {
	var file VerifiedMedia
	adapter := s.Registry["scdl"]
	if adapter == nil || !soundCloudSignInStillAnonymous(source) {
		return file, errPhone
	}
	if !slices.Contains(source.Adapter.ExtraArgs, "--no-original") {
		source.Adapter.ExtraArgs = append(slices.Clone(source.Adapter.ExtraArgs), "--no-original")
	}
	remote := soundCloudRemoteTrack{ID: t.id(), Title: t.Title, URL: "https://api.soundcloud.com/tracks/" + t.id()}
	if t.Sharing == "private" {
		adapter = privateSetAdapter{Adapter: adapter, secret: t.Secret}
	}
	// Pin each exact append boundary, including earlier tracks in this batch.
	priorState, err := readPrivateFile(h.state)
	if err != nil {
		return file, err
	}
	priorArchive, err := readPrivateFile(archive)
	if err != nil {
		return file, err
	}
	var checks appendOnlyChecks
	checks = appendOnlyChecks{
		watch: func(dir string) func() { return progress.watch(ctx, dir) },
		verify: func(dir string, entry soundCloudSyncEntry) error {
			name := filepath.Base(entry.FilePath)
			if !validLikesPath(name) || !strings.HasSuffix(strings.TrimSuffix(name, filepath.Ext(name)), " ["+t.id()+"]") ||
				entry.FilePath != name && entry.FilePath != filepath.Join(dir, name) {
				return errPhone
			}
			stage := downloadStage{dir: dir}
			duration := time.Duration(t.FullDuration) * time.Millisecond
			var err error
			if strings.EqualFold(filepath.Ext(name), ".m4a") {
				file, err = verifyLikesM4A(ctx, stage, name, duration)
			} else {
				file, err = verifyAudio(ctx, stage, name, duration, func(spotifyMigrationLocal) bool { return true })
			}
			if err != nil || file.Size <= 0 || file.Size > 512<<20 || ctx.Err() != nil {
				return errPhone
			}
			data, err := json.Marshal(setReceipt{Media: file, Stage: filepath.Base(filepath.Dir(dir)),
				StatePrefix: sha256.Sum256(priorState), ArchivePrefix: sha256.Sum256(priorArchive)})
			if err != nil {
				return err
			}
			// Flush audio, downloads/, the private stage and its entry in
			// the target before installing a receipt that depends on them.
			root := filepath.Dir(filepath.Dir(dir))
			if err := syncScratchPath(root, filepath.Join(filepath.Base(filepath.Dir(dir)), "downloads", name)); err != nil {
				return err
			}
			checks.pinned = true
			return fileops.CreateDurable(h.receipt(t.id()), data)
		},
	}
	// Provider logs can include the private track address. Only the projected
	// progress events above are suitable for the caller.
	worker := NewSyncer(s.Registry, s.Runner, nil)
	outcome := worker.runCheckedSoundCloudAppendOnly(ctx, cfg, source, adapter, source, &SoundCloudPreflight{RemoteTotal: 1},
		[]soundCloudRemoteTrack{remote}, DownloadOrderOldestFirst, SyncOptions{}, &checks)
	if outcome.Succeeded != 1 || outcome.Interrupted || file.Path == "" || syncScratchPath(source.TargetDir, file.Path) != nil {
		return file, errPhone
	}
	return file, nil
}

// A private receipt pins the verified bytes and the original staging folder
// before publication. Never infer identity from a filename alone.
type setReceipt struct {
	Media         VerifiedMedia `json:"media"`
	Stage         string        `json:"stage"`
	StatePrefix   [32]byte      `json:"statePrefix"`
	ArchivePrefix [32]byte      `json:"archivePrefix"`
}

// A short append can strand a partial row before history can be parsed.
// The digest covers every byte through the previous newline, binding the
// append offset too. Never truncate, rewrite, or guess between candidates.
func finishSetRow(src config.Source, req *PublicationRequest, state, path string) error {
	data, err := readPrivateFile(path)
	if err != nil || len(data) == 0 {
		return errPhone
	}
	start := bytes.LastIndexByte(data, '\n') + 1
	if start == len(data) {
		return nil
	}
	prefix, tail := sha256.Sum256(data[:start]), string(data[start:])
	var suffix string
	for id, approved := range req.PhoneApproved {
		if !approved || req.PhoneKnown[id] || !phoneID(src, id) {
			continue
		}
		raw, err := readPrivateFile((phoneSetHistory{state: state}).receipt(id))
		var r setReceipt
		if err != nil || decodePhone(raw, &r) != nil {
			continue
		}
		m := r.Media
		f := PhoneFile{ID: id, Position: 1, Path: m.Path, SHA256: m.SHA256, Size: m.Size}
		if !f.valid(src) || filepath.Base(m.Path) != m.Path ||
			!strings.HasSuffix(strings.TrimSuffix(m.Path, filepath.Ext(m.Path)), " ["+id+"]") ||
			filepath.Base(r.Stage) != r.Stage || !strings.HasPrefix(r.Stage, stagePrefix(src.ID)) {
			continue
		}
		row, expected, root := "soundcloud "+id, r.ArchivePrefix, filepath.Join(src.TargetDir, r.Stage, "downloads")
		if path == state {
			row += " " + filepath.Join(src.TargetDir, m.Path)
			expected, root = r.StatePrefix, src.TargetDir
		}
		if expected != prefix || !strings.HasPrefix(row, tail) || f.Verify(root) != nil {
			continue
		}
		if suffix != "" {
			return errPhone
		}
		suffix = row[len(tail):] + "\n"
	}
	if suffix == "" {
		return errPhone
	}
	return appendLine(path, suffix)
}

func decodePhoneMedia(data []byte, file *VerifiedMedia) error {
	var r setReceipt
	if err := decodePhone(data, &r); err != nil {
		return err
	}
	*file = r.Media
	return nil
}

// Repair only the missing suffix of an approved append, under the source lock.
// Neither a changed file nor a missing stage can authorize another download.
func (h *phoneSetHistory) recover(src config.Source, req *PublicationRequest, archive string) error {
	pinned := map[string]bool{}
	changed := false
	for id, approved := range req.PhoneApproved {
		if !approved || req.PhoneKnown[id] || h.paths[id] != "" {
			continue
		}
		data, err := readPrivateFile(h.receipt(id))
		var receipt setReceipt
		if err != nil || decodePhone(data, &receipt) != nil {
			continue
		}
		media := receipt.Media
		if !validLikesPath(media.Path) || filepath.Base(media.Path) != media.Path ||
			!strings.HasSuffix(strings.TrimSuffix(media.Path, filepath.Ext(media.Path)), " ["+id+"]") ||
			!strings.HasPrefix(receipt.Stage, stagePrefix(src.ID)) || filepath.Base(receipt.Stage) != receipt.Stage {
			continue
		}
		pinned[media.Path] = true
		dest := filepath.Join(src.TargetDir, media.Path)
		f := PhoneFile{ID: id, Position: 1, Path: media.Path, SHA256: media.SHA256, Size: media.Size}
		if !f.valid(src) {
			continue
		}
		stage := filepath.Join(src.TargetDir, receipt.Stage, "downloads")
		_, err = os.Lstat(dest)
		if os.IsNotExist(err) {
			if f.Verify(stage) != nil {
				continue
			}
			if !h.archive[id] {
				if err := appendSoundCloudPreservingLines(archive, "soundcloud "+id+"\n"); err != nil {
					return err
				}
				h.archive[id] = true
			}
			if err := os.Link(filepath.Join(stage, media.Path), dest); err != nil {
				continue
			}
		}
		if !h.archive[id] || f.Verify(src.TargetDir) != nil || fileops.SyncExisting(dest) != nil {
			continue
		}
		if err := appendSoundCloudPreservingLines(h.state, "soundcloud "+id+" "+dest+"\n"); err != nil {
			return err
		}
		// Retire only the exact staged alias of the durable destination.
		path := filepath.Join(stage, media.Path)
		if real, err := filepath.EvalSymlinks(path); err == nil && real == path {
			srcInfo, srcErr := os.Lstat(path)
			dstInfo, dstErr := os.Lstat(dest)
			if srcErr == nil && dstErr == nil && os.SameFile(srcInfo, dstInfo) {
				_ = os.Remove(path)
			}
		}
		changed = true
	}
	if changed {
		fresh, err := readPhoneSetHistory(h.state, archive, src)
		if err != nil {
			return err
		}
		*h = fresh
	}
	h.pinned = pinned
	return nil
}
