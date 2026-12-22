package engine

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/fileops"
)

func PhoneSource(cfg config.Config, id string) (config.Source, error) {
	for _, s := range cfg.Sources {
		if s.ID != id || !s.Enabled || s.ID == LikesSourceID || s.StateFile == "" {
			continue
		}
		if s.Type == config.SourceTypeSpotify && s.Adapter.Kind == "deemix" && strings.HasPrefix(id, "spotify-") ||
			s.Type == config.SourceTypeSoundCloud && s.Adapter.Kind == "scdl" && s.Sync.AppendOnly && strings.Contains(s.URL, "/sets/") {
			return s, nil
		}
	}
	return config.Source{}, errPhone
}

// Read both forms of Spotify history, including a migrated playlist whose
// original state is JSON. For sets the archive also protects deleted tracks.
func LocalPhoneHistory(cfg config.Config, src config.Source) (PhoneHistory, error) {
	path, err := resolveStageStatePath(src, cfg.Defaults)
	if err != nil {
		return PhoneHistory{}, err
	}
	release, busy, err := TryLockSourceState(path)
	if err != nil || busy {
		return PhoneHistory{}, errPhone
	}
	defer release()
	return localPhoneHistoryLocked(cfg, src, path)
}

func localPhoneHistoryLocked(cfg config.Config, src config.Source, path string) (PhoneHistory, error) {
	h := PhoneHistory{SourceID: src.ID, Binding: PhoneBinding(src)}
	if src.Type == config.SourceTypeSpotify {
		src.StateFile = path
		state, err := spotifyAuditState(src)
		if err != nil {
			return h, err
		}
		for id := range state.KnownIDs {
			h.IDs = append(h.IDs, id)
		}
	} else {
		archive, err := ResolveSoundCloudArchivePath(src, cfg.Defaults)
		if err != nil {
			return h, err
		}
		if err := finishReceiverAppend(src, path, archive); err != nil {
			return h, err
		}
		data, err := os.ReadFile(archive)
		if err != nil || len(data) == 0 || data[len(data)-1] != '\n' {
			return h, errPhone
		}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			parts := strings.Fields(line)
			if len(parts) != 2 || parts[0] != "soundcloud" {
				return h, errPhone
			}
			h.IDs = append(h.IDs, parts[1])
		}
		if data, err := os.ReadFile(path); err != nil || len(data) == 0 || data[len(data)-1] != '\n' {
			return h, errPhone
		}
		state, err := parseSoundCloudSyncState(path)
		if err != nil || len(state.Entries) == 0 {
			return h, errPhone
		}
		for _, row := range state.Entries {
			if row.ID == "" || row.FilePath == "" {
				return h, errPhone
			}
			h.IDs = append(h.IDs, row.ID)
		}
		root, err := resolveDownloadTarget(src.TargetDir)
		if err != nil {
			return h, err
		}
		err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type()&os.ModeSymlink != 0 {
				return errPhone
			}
			if d.IsDir() {
				return nil
			}
			switch strings.ToLower(filepath.Ext(path)) {
			case ".mp3", ".m4a", ".flac", ".wav", ".aif", ".aiff", ".opus", ".ogg":
				h.Protected = append(h.Protected, d.Name())
			}
			return nil
		})
		if err != nil {
			return h, err
		}
		slices.Sort(h.Protected)
		h.Protected = slices.Compact(h.Protected)
	}
	slices.Sort(h.IDs)
	h.IDs = slices.Compact(h.IDs)
	return h, h.validate(src)
}

func ReadPhoneManifest(path string, src config.Source) (PhoneManifest, error) {
	var m PhoneManifest
	data, err := readPrivateFile(path)
	if err != nil || decodePhone(data, &m) != nil || m.Binding != PhoneBinding(src) || m.SourceID != src.ID || len(m.Files) == 0 {
		return m, errPhone
	}
	ids, paths := map[string]bool{}, map[string]bool{}
	for _, f := range m.Files {
		key := fileops.ComparisonKey(f.Path)
		if !f.valid(src) || ids[f.ID] || paths[key] || filepath.Base(f.Path) != f.Path {
			return m, errPhone
		}
		ids[f.ID], paths[key] = true, true
	}
	return m, nil
}

func receiptPath(state string, f PhoneFile) string { return state + ".phone-" + f.ID + ".json" }

// ReceivePhoneFile installs one private, verified file without replacing an
// existing name. An intent is saved before the link so a lost reply can be
// retried without adopting an unrelated pre-existing file or appending twice.
func ReceivePhoneFile(cfg config.Config, src config.Source, manifest, id, part string) error {
	m, err := ReadPhoneManifest(manifest, src)
	if err != nil {
		return err
	}
	var f PhoneFile
	for _, entry := range m.Files {
		if entry.ID == id {
			f = entry
		}
	}
	if f.ID == "" {
		return errPhone
	}
	state, err := resolveStageStatePath(src, cfg.Defaults)
	if err != nil {
		return err
	}
	root, err := resolveDownloadTarget(src.TargetDir)
	if err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(root); err != nil || real != root {
		return errPhone
	}
	release, busy, err := TryLockSourceState(state)
	if err != nil || busy {
		return errors.New("source busy or unavailable")
	}
	defer release()
	history, err := localPhoneHistoryLocked(cfg, src, state)
	if err != nil {
		return err
	}
	dest := filepath.Join(root, f.Path)
	record := receiptPath(state, f)
	data, _ := json.Marshal(PhoneManifest{src.ID, m.Binding, []PhoneFile{f}})
	previous, err := readPrivateFile(record)
	if os.IsNotExist(err) {
		if slices.Contains(history.IDs, id) {
			return errPhone
		}
		if _, err := os.Lstat(dest); !os.IsNotExist(err) {
			return errPhone
		}
		if err := verifyPart(part, f); err != nil {
			return err
		}
		if err := fileops.CreateDurable(record, data); err != nil {
			return err
		}
	} else if err != nil || string(data) != string(previous) {
		return errPhone
	}
	if _, err := os.Lstat(dest); os.IsNotExist(err) {
		if slices.Contains(history.IDs, id) || verifyPart(part, f) != nil {
			return errPhone
		}
		if err := linkPhonePart(part, dest, f, os.Link); err != nil {
			return err
		}
	}
	if f.Verify(root) != nil || fileops.SyncExisting(dest) != nil {
		return errPhone
	}
	if src.Type == config.SourceTypeSpotify {
		store := resolveSpotifyStateStore(state)
		src.StateFile = state
		existing, err := spotifyAuditState(src)
		if err != nil {
			return err
		}
		if _, found := existing.KnownIDs[id]; found {
			if existing.Entries[id].LocalPath != f.Path {
				return errPhone
			}
			return nil
		}
		return appendSoundCloudPreservingLines(store.WritePath, formatSpotifyStateLine(id, spotifyStateEntry{LocalPath: f.Path})+"\n")
	}
	archive, err := ResolveSoundCloudArchivePath(src, cfg.Defaults)
	if err != nil {
		return err
	}
	entries, err := parseSoundCloudSyncState(state)
	if err != nil {
		return err
	}
	if row, ok := entries.ByID[id]; ok && row.FilePath != dest {
		return errPhone
	}
	known, err := parseSoundCloudArchive(archive)
	if err != nil {
		return err
	}
	if _, ok := known[id]; !ok {
		if err := beginReceiverAppend(src, state, archive, id, true); err != nil {
			return err
		}
	}
	if _, ok := entries.ByID[id]; !ok {
		return beginReceiverAppend(src, state, archive, id, false)
	}
	return nil
}

// Use the manual downloader's exclusive append lock as the durable marker.
// A partial row must keep manual sync out until the receiver finishes it.
// Empty manual locks have no receipt and are never removed here.
type receiverAppend struct {
	ID      string   `json:"id"`
	Archive bool     `json:"archive"`
	Offset  int      `json:"offset"`
	Prefix  [32]byte `json:"prefix"`
}

func beginReceiverAppend(src config.Source, state, archive, id string, toArchive bool) error {
	path := state
	if toArchive {
		path = archive
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 || data[len(data)-1] != '\n' {
		return errPhone
	}
	entry, _ := json.Marshal(receiverAppend{id, toArchive, len(data), sha256.Sum256(data)})
	if err := fileops.CreateDurable(state+".append.lock", entry); err != nil {
		return err
	}
	return finishReceiverAppend(src, state, archive)
}

// Finish only the matching suffix before a partial numeric ID can be
// exported as an exclusion. Never alter any byte in the original history.
func finishReceiverAppend(src config.Source, state, archive string) error {
	marker := state + ".append.lock"
	data, err := readPrivateFile(marker)
	if os.IsNotExist(err) {
		return nil
	}
	var a receiverAppend
	if err != nil || decodePhone(data, &a) != nil || !phoneID(src, a.ID) {
		return errPhone
	}
	m, err := ReadPhoneManifest(receiptPath(state, PhoneFile{ID: a.ID}), src)
	if err != nil || len(m.Files) != 1 || m.Files[0].ID != a.ID {
		return errPhone
	}
	root, err := resolveDownloadTarget(src.TargetDir)
	if err != nil || m.Files[0].Verify(root) != nil {
		return errPhone
	}
	path, row := state, "soundcloud "+a.ID
	if a.Archive {
		path = archive
	} else {
		row += " " + filepath.Join(root, m.Files[0].Path)
	}
	row += "\n"
	b, err := os.ReadFile(path)
	if err != nil || a.Offset <= 0 || a.Offset > len(b) || b[a.Offset-1] != '\n' || sha256.Sum256(b[:a.Offset]) != a.Prefix || !strings.HasPrefix(row, string(b[a.Offset:])) {
		return errPhone
	}
	if tail := row[len(b)-a.Offset:]; tail != "" {
		if err := appendLine(path, tail); err != nil {
			return err
		}
	} else if err := fileops.SyncExisting(path); err != nil {
		return err
	}
	if err := os.Remove(marker); err != nil {
		return err
	}
	return fileops.SyncExisting(filepath.Dir(state))
}

func verifyPart(path string, f PhoneFile) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || !filepath.IsAbs(path) {
		return errPhone
	}
	f.Path = filepath.Base(path)
	return f.Verify(filepath.Dir(path))
}

// VerifiedPhoneImports accepts only receiver-issued bindings. Re-read the
// local bytes even when the previous helper pass completed successfully.
func VerifiedPhoneImports(cfg config.Config, src config.Source, path string) ([]PhoneFile, error) {
	m, err := ReadPhoneManifest(path, src)
	if err != nil {
		return nil, err
	}
	state, err := resolveStageStatePath(src, cfg.Defaults)
	if err != nil {
		return nil, err
	}
	target, err := resolveDownloadTarget(src.TargetDir)
	if err != nil {
		return nil, err
	}
	// A receipt starts as a durable intent. Require the committed history
	// too, including a one-to-one mapping for the append-only set.
	paths := map[string]string{}
	if src.Type == config.SourceTypeSpotify {
		src.StateFile = state
		records, err := spotifyAuditState(src)
		if err != nil {
			return nil, err
		}
		for id, entry := range records.Entries {
			if entry.LocalPath != "" {
				paths[id] = filepath.Join(target, entry.LocalPath)
			}
		}
	} else {
		archive, err := ResolveSoundCloudArchivePath(src, cfg.Defaults)
		if err != nil {
			return nil, err
		}
		known, err := parseSoundCloudArchive(archive)
		if err != nil {
			return nil, err
		}
		records, err := parseSoundCloudSyncState(state)
		if err != nil {
			return nil, err
		}
		for _, row := range records.Entries {
			if _, ok := known[row.ID]; !ok {
				continue
			}
			if _, duplicate := paths[row.ID]; duplicate {
				paths[row.ID] = ""
				continue
			}
			paths[row.ID] = row.FilePath
		}
	}
	for _, f := range m.Files {
		dest := filepath.Join(target, f.Path)
		if paths[f.ID] != dest {
			return nil, errPhone
		}
		for other, path := range paths {
			if other != f.ID && fileops.ComparisonKey(path) == fileops.ComparisonKey(dest) {
				return nil, errPhone
			}
		}
		receipt, err := ReadPhoneManifest(receiptPath(state, f), src)
		if err != nil || len(receipt.Files) != 1 || receipt.Files[0] != f || f.Verify(target) != nil {
			return nil, errPhone
		}
	}
	return m.Files, nil
}

// A receiver on another volume needs a local temporary name for the
// no-replace link. Recheck the copy before exposing the final filename.
func linkPhonePart(part, dest string, f PhoneFile, link func(string, string) error) error {
	if err := link(part, dest); !errors.Is(err, syscall.EXDEV) {
		return err
	}
	in, err := os.Open(part)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".udl-phone-*.part")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	n, err := io.Copy(tmp, io.LimitReader(in, f.Size+1))
	if err != nil || n != f.Size || tmp.Sync() != nil || verifyPart(tmp.Name(), f) != nil {
		return errPhone
	}
	return os.Link(tmp.Name(), dest)
}
