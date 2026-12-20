package librarysync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/fileops"
)

type ProviderMapping struct {
	ProviderID string `json:"provider_id,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Archived   bool   `json:"archived,omitempty"`
}

type RecordEntry struct {
	RelativePath string `json:"relative_path"`
	SHA256       string `json:"sha256"`
	ProviderID   string `json:"provider_id"`
}

type RecordResult struct {
	RelativePath  string `json:"relative_path"`
	RecordedID    string `json:"recorded_id,omitempty"`
	WouldRecordID string `json:"would_record_id,omitempty"`
	IDNotRecorded string `json:"id_not_recorded,omitempty"`
}

func localRecords(cfg config.Config) (*Library, error) {
	settings, err := config.ResolveLibrarySync(cfg)
	if err != nil {
		return nil, err
	}
	return newLocalLibrary(cfg, settings, nil)
}

// ProtectedRecordPaths lets library operations exclude the peer's own record
// names without requesting its source IDs or reading the record contents.
func ProtectedRecordPaths(cfg config.Config, expectedRoot string) (map[string]ProviderMapping, error) {
	l, err := localRecords(cfg)
	if err != nil {
		return nil, err
	}
	if expectedRoot != "" {
		actual, err := os.Stat(l.root)
		if err != nil {
			return nil, err
		}
		expected, err := os.Stat(expectedRoot)
		if err != nil || !actual.IsDir() || !os.SameFile(expected, actual) {
			return nil, errors.New("peer config library root mismatch")
		}
	}
	return l.reservedNames(), nil
}

func (l *Library) reservedNames() map[string]ProviderMapping {
	ids := make(map[string]ProviderMapping, len(l.state))
	for key := range l.state {
		ids[key] = ProviderMapping{Reason: "protected"}
	}
	return ids
}

func recordSource(cfg config.Config, sourceID string) (*Library, appendFolder, error) {
	l, err := localRecords(cfg)
	if err != nil {
		return nil, appendFolder{}, err
	}
	var found bool
	for _, source := range cfg.Sources {
		if source.ID != sourceID {
			continue
		}
		if found || sourceID == "" || source.StateFile == "" || !source.Sync.AppendOnly {
			return nil, appendFolder{}, fmt.Errorf("invalid append-only source %q", sourceID)
		}
		if err := config.ValidateAppendOnlySource(source); err != nil {
			return nil, appendFolder{}, err
		}
		found = true
	}
	for _, folder := range l.folders {
		if folder.ID == sourceID {
			return l, folder, nil
		}
	}
	return nil, appendFolder{}, fmt.Errorf("source %q has no append-only folder in the library", sourceID)
}

func validProviderID(id string) bool {
	return id != "" && strings.Trim(id, "0123456789") == ""
}

func inSource(folder, name string) bool {
	return validRelative(name) && name != "." && !ignoredPath(name) && (folder == "." || strings.HasPrefix(name, folder+"/"))
}

// AppendOnlyIDs reads the sender's own records. Missing keys mean "no id".
// Keep exact spelling and count distinct paths even outside the source.
func AppendOnlyIDs(cfg config.Config, sourceID string) (map[string]ProviderMapping, error) {
	l, folder, err := recordSource(cfg, sourceID)
	if err != nil {
		return nil, err
	}
	state, err := inspectRecord(folder.State)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(folder.State), err)
	}
	archiveFile, err := inspectRecord(folder.Archive)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(folder.Archive), err)
	}
	rows, err := engine.ParseSoundCloudStateRows(state.data)
	if err != nil {
		return nil, err
	}
	archive, err := engine.ParseSoundCloudArchiveIDs(archiveFile.data)
	if err != nil {
		return nil, err
	}
	ids := l.reservedNames()
	for id, paths := range rows {
		distinct := make(map[string]bool)
		for _, raw := range paths {
			// An unresolved row also makes any matching row ambiguous.
			distinct[l.recordRelative(folder, raw)] = true
		}
		for name := range distinct {
			if !inSource(folder.Path, name) || l.state[comparisonKey(name)] {
				continue
			}
			_, known := archive[id]
			value := ProviderMapping{ProviderID: id, Archived: known}
			if !validProviderID(id) {
				value = ProviderMapping{Reason: "no id"}
			}
			if _, exists := ids[name]; exists || len(distinct) != 1 {
				value = ProviderMapping{Reason: "ambiguous"}
			}
			ids[name] = value
		}
	}
	return ids, nil
}

// Keep conflicts independent of row order. An empty value cannot match a
// verified ID or path, even if a later row repeats a previous mapping.
func addUniqueMapping(index map[string]string, key, value string) {
	if previous, ok := index[key]; ok && previous != value {
		value = ""
	}
	index[key] = value
}

// RecordAppendOnly runs only on the receiver. Check both record boundaries
// before the first append. A partial pair is safe to finish on the next run.
func RecordAppendOnly(cfg config.Config, sourceID string, entries []RecordEntry) []RecordResult {
	return recordAppendOnly(cfg, sourceID, entries, false)
}

// PreviewAppendOnly checks the receiver's records before the files exist.
// It does not create a source lock or write either record.
func PreviewAppendOnly(cfg config.Config, sourceID string, entries []RecordEntry) []RecordResult {
	return recordAppendOnly(cfg, sourceID, entries, true)
}

func recordAppendOnly(cfg config.Config, sourceID string, entries []RecordEntry, dry bool) []RecordResult {
	results := make([]RecordResult, len(entries))
	for i, e := range entries {
		results[i].RelativePath = e.RelativePath
	}
	fail := func(err error) []RecordResult {
		for i := range results {
			if results[i].RecordedID == "" && results[i].IDNotRecorded == "" {
				results[i].IDNotRecorded = err.Error()
			}
		}
		return results
	}
	if len(entries) == 0 {
		return results
	}
	l, folder, err := recordSource(cfg, sourceID)
	if err != nil {
		return fail(err)
	}
	lock, err := fileops.ResolveRecordPath(folder.State + ".lock")
	if err != nil {
		return fail(err)
	}
	for _, name := range []string{folder.State, folder.Archive, lock} {
		rel, err := sourceRelativePath(l.root, name)
		if err != nil {
			return fail(err)
		}
		if rel != "" {
			return fail(errors.New("record target inside library root"))
		}
	}
	if folder.State == folder.Archive || folder.State == lock || folder.Archive == lock {
		return fail(errors.New("record paths overlap"))
	}
	if !dry {
		release, busy, err := engine.TryLockSourceState(folder.State)
		if busy {
			return fail(errors.New("source busy"))
		}
		if err != nil {
			return fail(err)
		}
		defer release()
	}
	state, err := inspectRecord(folder.State)
	if err != nil {
		return fail(err)
	}
	archive, err := inspectRecord(folder.Archive)
	if err != nil {
		return fail(err)
	}
	if state.info != nil && archive.info != nil && os.SameFile(state.info, archive.info) {
		return fail(errors.New("record paths overlap"))
	}
	known, err := engine.ParseSoundCloudStateRows(state.data)
	if err != nil {
		return fail(err)
	}
	archived, err := engine.ParseSoundCloudArchiveIDs(archive.data)
	if err != nil {
		return fail(err)
	}
	batch := make(map[string]string, len(entries))
	pathOwners := make(map[string]string, len(entries))
	for _, e := range entries {
		addUniqueMapping(batch, e.ProviderID, e.RelativePath)
		addUniqueMapping(pathOwners, comparisonKey(e.RelativePath), e.ProviderID)
	}
	recordedIDs := make(map[string]string, len(known))
	for id, paths := range known {
		for _, raw := range paths {
			rel := l.recordRelative(folder, raw)
			addUniqueMapping(recordedIDs, id, rel)
			if rel != "" {
				addUniqueMapping(pathOwners, comparisonKey(rel), id)
			}
		}
	}
	for i, e := range entries {
		if batch[e.ProviderID] == "" {
			results[i].IDNotRecorded = "ambiguous: ID appears for more than one path"
			continue
		}
		absolute, err := l.verifyEntry(folder, e, dry)
		if err != nil {
			results[i].IDNotRecorded = err.Error()
			continue
		}
		if pathOwners[comparisonKey(e.RelativePath)] != e.ProviderID {
			results[i].IDNotRecorded = "conflict: path claimed by another ID"
			continue
		}
		path, knownID := recordedIDs[e.ProviderID]
		if knownID {
			if path == "" {
				results[i].IDNotRecorded = "conflict: ID has conflicting or unresolved paths"
				continue
			}
			if path != e.RelativePath {
				results[i].IDNotRecorded = "conflict: ID already recorded for another path"
				continue
			}
		}
		if dry {
			results[i].WouldRecordID = e.ProviderID
			continue
		}
		if !knownID {
			if err := state.append(fmt.Sprintf("soundcloud %s %s\n", e.ProviderID, absolute)); err != nil {
				return fail(err)
			}
			recordedIDs[e.ProviderID] = e.RelativePath
		}
		if _, ok := archived[e.ProviderID]; !ok {
			if err := archive.append(fmt.Sprintf("soundcloud %s\n", e.ProviderID)); err != nil {
				return fail(err)
			}
			archived[e.ProviderID] = struct{}{}
		}
		results[i].RecordedID = e.ProviderID
	}
	return results
}

// recordRelative maps a state path to its library-relative name, or "".
func (l *Library) recordRelative(folder appendFolder, raw string) string {
	if raw == "" || strings.HasSuffix(raw, "/") || filepath.Base(raw) == "." {
		return ""
	}
	if !filepath.IsAbs(raw) {
		// Let RelativePath reject traversal before filepath.Join can clean it away.
		raw = filepath.Join(l.root, filepath.FromSlash(folder.Path)) + string(filepath.Separator) + raw
	}
	rel, err := RelativePath(l.settings.Root, raw)
	if err != nil {
		return ""
	}
	return rel
}

func (l *Library) verifyEntry(folder appendFolder, e RecordEntry, dry bool) (string, error) {
	name := e.RelativePath
	if !validProviderID(e.ProviderID) || !inSource(folder.Path, name) || l.state[comparisonKey(name)] {
		return "", errors.New("invalid provider ID or source path")
	}
	absolute, err := PeerPath(l.root, name)
	if err != nil {
		return "", err
	}
	if !utf8.ValidString(absolute) || strings.ContainsAny(absolute, "\r\n") || strings.TrimSpace(absolute) != absolute {
		return "", errors.New("path cannot be represented in state")
	}
	ctx := context.Background()
	if dry {
		if _, err := l.local.Stat(ctx, name); err != nil {
			return "", err
		}
		spelling, err := appendPathSpelling(l.root, name)
		if err != nil {
			return "", err
		}
		if spelling != name {
			return "", errors.New("path spelling differs")
		}
		return absolute, nil
	}
	f, err := l.local.DeleteStat(ctx, name)
	if err != nil {
		return "", err
	}
	if f == nil {
		return "", errors.New("file missing or spelling differs")
	}
	sum, err := l.local.Hash(ctx, name)
	if err != nil {
		return "", err
	}
	if sum != e.SHA256 {
		return "", errors.New("SHA-256 mismatch")
	}
	return absolute, nil
}

type recordFile struct {
	name string
	info os.FileInfo
	data []byte
}

func inspectRecord(name string) (recordFile, error) {
	r := recordFile{name: name}
	info, err := os.Lstat(name)
	if os.IsNotExist(err) {
		parent, err := os.Stat(filepath.Dir(name))
		if err != nil {
			return r, err
		}
		if !parent.IsDir() {
			return r, errors.New("record parent is not a directory")
		}
		return r, nil
	}
	if err != nil {
		return r, err
	}
	if !info.Mode().IsRegular() || multipleLinks(info) {
		return r, errors.New("record must be a regular file with one link")
	}
	r.info = info
	// Validate the exact bytes that the parser consumes, even during an append.
	r.data, err = os.ReadFile(name)
	if err != nil {
		return r, err
	}
	if len(r.data) > 0 && r.data[len(r.data)-1] != '\n' {
		return r, errors.New("record file ends mid-line")
	}
	return r, nil
}

func (r *recordFile) append(line string) error {
	flags := os.O_WRONLY | os.O_APPEND
	if r.info == nil {
		flags |= os.O_CREATE | os.O_EXCL
	}
	f, err := os.OpenFile(r.name, flags, 0600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err == nil && (multipleLinks(info) || r.info != nil && (!os.SameFile(info, r.info) || info.Size() != r.info.Size())) {
		err = errors.New("record changed before append")
	}
	if err == nil {
		_, err = f.WriteString(line)
	}
	if err == nil {
		err = f.Sync()
	}
	if err == nil {
		r.info, err = f.Stat()
	}
	return errors.Join(err, f.Close())
}
