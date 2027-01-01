package librarysync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/fileops"
)

const PolicyVersion = 1

var (
	errCollision      = errors.New("destination collision")
	errRecordConflict = errors.New("record conflict")
)

type AppendFolderPolicy struct {
	Source string `json:"source"`
	Path   string `json:"path"`
	Exact  bool   `json:"exact"`
}

type IDsResponse struct {
	Version       int                        `json:"version"`
	Root          string                     `json:"root"` // resolved, without symlinks
	Paths         map[string]ProviderMapping `json:"paths"`
	AppendFolders []AppendFolderPolicy       `json:"append_folders"`
	ArchiveOnly   []string                   `json:"archive_only"`
	Unresolved    []string                   `json:"unresolved"`
}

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

type ReceiveRequest struct {
	RelativePath string `json:"relative_path"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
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

func checkExpectedRoot(root, expectedRoot string) error {
	if expectedRoot == "" {
		return nil
	}
	actual, err := os.Stat(root)
	if err != nil {
		return err
	}
	expected, err := os.Stat(expectedRoot)
	if err != nil || !actual.IsDir() || !os.SameFile(expected, actual) {
		return errors.New("peer config library root mismatch")
	}
	return nil
}

// ProtectedRecordPaths lets library operations exclude the peer's own record
// names and compare append-only folder policies without reading record contents.
func ProtectedRecordPaths(cfg config.Config, expectedRoot string) (IDsResponse, error) {
	l, err := localRecords(cfg)
	if err != nil {
		return IDsResponse{}, err
	}
	if err := checkExpectedRoot(l.root, expectedRoot); err != nil {
		return IDsResponse{}, err
	}
	return IDsResponse{
		Version:       PolicyVersion,
		Root:          l.root,
		Paths:         l.reservedNames(),
		AppendFolders: l.appendFolderPolicies(),
		ArchiveOnly:   []string{},
		Unresolved:    []string{},
	}, nil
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

// AppendOnlyIDs reads the source's own records. Missing keys mean "no id".
// Keep exact spelling, count distinct paths, and report archive-only and
// unresolved state IDs explicitly.
func AppendOnlyIDs(cfg config.Config, sourceID string) (IDsResponse, error) {
	l, folder, err := recordSource(cfg, sourceID)
	if err != nil {
		return IDsResponse{}, err
	}
	state, err := inspectRecord(folder.State)
	if err != nil {
		return IDsResponse{}, fmt.Errorf("%s: %w", filepath.Base(folder.State), err)
	}
	archiveFile, err := inspectRecord(folder.Archive)
	if err != nil {
		return IDsResponse{}, fmt.Errorf("%s: %w", filepath.Base(folder.Archive), err)
	}
	rows, err := engine.ParseSoundCloudStateRows(state.data)
	if err != nil {
		return IDsResponse{}, err
	}
	archive, err := engine.ParseSoundCloudArchiveIDs(archiveFile.data)
	if err != nil {
		return IDsResponse{}, err
	}
	ids := l.reservedNames()
	unresolvedSet := make(map[string]bool)
	for id, paths := range rows {
		distinct := make(map[string]bool)
		for _, raw := range paths {
			rel := l.recordRelative(folder, raw)
			distinct[rel] = true
			if rel == "" || !inSource(folder.Path, rel) {
				unresolvedSet[id] = true
			}
		}
		if len(distinct) > 1 && id != "" {
			unresolvedSet[id] = true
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
			if prev, exists := ids[name]; exists || len(distinct) != 1 {
				if prev.ProviderID != "" {
					unresolvedSet[prev.ProviderID] = true
				}
				if id != "" {
					unresolvedSet[id] = true
				}
				value = ProviderMapping{Reason: "ambiguous"}
			}
			ids[name] = value
		}
	}
	archiveOnly := make([]string, 0)
	for id := range archive {
		if _, hasRow := rows[id]; !hasRow {
			archiveOnly = append(archiveOnly, id)
		}
	}
	sort.Strings(archiveOnly)
	unresolved := make([]string, 0, len(unresolvedSet))
	for id := range unresolvedSet {
		unresolved = append(unresolved, id)
	}
	sort.Strings(unresolved)
	return IDsResponse{
		Version:       PolicyVersion,
		Root:          l.root,
		Paths:         ids,
		AppendFolders: l.appendFolderPolicies(),
		ArchiveOnly:   archiveOnly,
		Unresolved:    unresolved,
	}, nil
}

// Keep conflicts independent of row order. An empty value cannot match a
// verified ID or path, even if a later row repeats a previous mapping.
func addUniqueMapping(index map[string]string, key, value string) {
	if previous, ok := index[key]; ok && previous != value {
		value = ""
	}
	index[key] = value
}

type lockedRecords struct {
	l           *Library
	folder      appendFolder
	state       recordFile
	archive     recordFile
	archived    map[string]struct{}
	recordedIDs map[string]string
	pathOwners  map[string]string
}

func openLockedRecords(l *Library, folder appendFolder, takeLock bool) (*lockedRecords, func(), error) {
	lock, err := fileops.ResolveRecordPath(folder.State + ".lock")
	if err != nil {
		return nil, nil, err
	}
	configuredAppendLock := folder.ConfiguredState + ".append.lock"
	resolvedAppendLock := folder.State + ".append.lock"
	for _, name := range []string{folder.State, folder.Archive, lock} {
		rel, err := sourceRelativePath(l.root, name)
		if err != nil {
			return nil, nil, err
		}
		if rel != "" {
			return nil, nil, errors.New("record target inside library root")
		}
	}
	if folder.State == folder.Archive || folder.State == lock || folder.Archive == lock {
		return nil, nil, errors.New("record paths overlap")
	}

	var release func()
	if takeLock {
		var busy bool
		release, busy, err = engine.TryLockSourceState(folder.State)
		if busy {
			return nil, nil, errors.New("source busy")
		}
		if err != nil {
			return nil, nil, err
		}
	}
	fail := func(err error) (*lockedRecords, func(), error) {
		if release != nil {
			release()
		}
		return nil, nil, err
	}

	// Refuse any pending phone/manual append marker beside either the
	// configured or resolved state path.
	for _, marker := range []string{configuredAppendLock, resolvedAppendLock} {
		if _, err := os.Lstat(marker); err == nil {
			return fail(errors.New("pending append lock exists"))
		} else if !os.IsNotExist(err) {
			return fail(err)
		}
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

	lr := &lockedRecords{
		l:           l,
		folder:      folder,
		state:       state,
		archive:     archive,
		archived:    archived,
		recordedIDs: make(map[string]string, len(known)),
		pathOwners:  make(map[string]string, len(known)),
	}
	for id, paths := range known {
		for _, raw := range paths {
			rel := l.recordRelative(folder, raw)
			addUniqueMapping(lr.recordedIDs, id, rel)
			if rel != "" {
				addUniqueMapping(lr.pathOwners, comparisonKey(rel), id)
			}
		}
	}
	return lr, release, nil
}

// recordPath checks the parts of an entry that need no record contents and
// returns the path to store. An empty ID is valid only for a received file.
func (l *Library) recordPath(folder appendFolder, name, id string) (string, error) {
	if id != "" && !validProviderID(id) || !inSource(folder.Path, name) || l.state[comparisonKey(name)] {
		return "", errors.New("invalid provider ID or source path")
	}
	absolute, err := PeerPath(l.root, name)
	if err != nil {
		return "", err
	}
	if !utf8.ValidString(absolute) || strings.ContainsAny(absolute, "\r\n") || strings.TrimSpace(absolute) != absolute {
		return "", errors.New("path cannot be represented in state")
	}
	return absolute, nil
}

// checkOwners refuses a path or ID that the records assign elsewhere.
func (lr *lockedRecords) checkOwners(e RecordEntry) error {
	if owner, claimed := lr.pathOwners[comparisonKey(e.RelativePath)]; claimed && (owner == "" || owner != e.ProviderID) {
		return fmt.Errorf("%w: path claimed by another ID", errRecordConflict)
	}
	if name, known := lr.recordedIDs[e.ProviderID]; e.ProviderID != "" && known && name != e.RelativePath {
		if name == "" {
			return fmt.Errorf("%w: ID has conflicting or unresolved paths", errRecordConflict)
		}
		return fmt.Errorf("%w: ID already recorded for another path", errRecordConflict)
	}
	return nil
}

func (lr *lockedRecords) appendEntry(e RecordEntry, absolute string) error {
	if e.ProviderID == "" {
		return nil
	}
	if _, knownID := lr.recordedIDs[e.ProviderID]; !knownID {
		if err := lr.state.append(fmt.Sprintf("soundcloud %s %s\n", e.ProviderID, absolute)); err != nil {
			return err
		}
		lr.recordedIDs[e.ProviderID] = e.RelativePath
		lr.pathOwners[comparisonKey(e.RelativePath)] = e.ProviderID
	}
	if _, ok := lr.archived[e.ProviderID]; !ok {
		if err := lr.archive.append(fmt.Sprintf("soundcloud %s\n", e.ProviderID)); err != nil {
			return err
		}
		lr.archived[e.ProviderID] = struct{}{}
	}
	return nil
}

// ReceiveAppendOnly stages, verifies, locks, validates records, links, and
// appends state/archive for one incoming append-only file.
func ReceiveAppendOnly(ctx context.Context, cfg config.Config, sourceID string, req ReceiveRequest, body io.Reader) (RecordResult, error) {
	l, folder, err := recordSource(cfg, sourceID)
	if err != nil {
		return RecordResult{}, err
	}
	if req.Size < 0 || !validSHA256Hex(req.SHA256) {
		return RecordResult{}, errors.New("invalid append-only receive request")
	}
	absolute, err := l.recordPath(folder, req.RelativePath, req.ProviderID)
	if err != nil {
		return RecordResult{}, err
	}
	return receiveAppendOnlyPlatform(ctx, l, folder, req, absolute, body)
}

// RecordAppendOnly runs only on the receiver. Check both record boundaries
// before the first append. A partial pair is safe to finish on the next run.
func RecordAppendOnly(cfg config.Config, sourceID string, entries []RecordEntry) []RecordResult {
	results, _ := recordAppendOnly(context.Background(), cfg, sourceID, entries, false)
	return results
}

// PreviewAppendOnly checks the receiver's records before the files exist.
// It does not create a source lock or write either record.
func PreviewAppendOnly(cfg config.Config, sourceID string, entries []RecordEntry) []RecordResult {
	results, _ := recordAppendOnly(context.Background(), cfg, sourceID, entries, true)
	return results
}

func recordAppendOnly(ctx context.Context, cfg config.Config, sourceID string, entries []RecordEntry, dry bool) ([]RecordResult, error) {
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
		return results, nil
	}
	if err := ctx.Err(); err != nil {
		return fail(err), err
	}
	l, folder, err := recordSource(cfg, sourceID)
	if err != nil {
		return fail(err), nil
	}
	lr, release, err := openLockedRecords(l, folder, !dry)
	if err != nil {
		return fail(err), nil
	}
	if release != nil {
		defer release()
	}

	batch := make(map[string]string, len(entries))
	batchPaths := make(map[string]string, len(entries))
	for _, e := range entries {
		addUniqueMapping(batch, e.ProviderID, e.RelativePath)
		addUniqueMapping(batchPaths, comparisonKey(e.RelativePath), e.ProviderID)
	}

	for i, e := range entries {
		if err := ctx.Err(); err != nil {
			return fail(err), err
		}
		if batch[e.ProviderID] == "" {
			results[i].IDNotRecorded = "ambiguous: ID appears for more than one path"
			continue
		}
		if batchPaths[comparisonKey(e.RelativePath)] != e.ProviderID {
			results[i].IDNotRecorded = "conflict: path claimed by another ID"
			continue
		}
		absolute, err := l.recordPath(folder, e.RelativePath, e.ProviderID)
		if err == nil && e.ProviderID == "" {
			err = errors.New("invalid provider ID or source path")
		}
		if err == nil {
			err = l.verifyEntry(ctx, e, dry)
		}
		if err == nil {
			err = lr.checkOwners(e)
		}
		if ctx.Err() != nil {
			return fail(ctx.Err()), ctx.Err()
		}
		if err != nil {
			results[i].IDNotRecorded = err.Error()
			continue
		}
		if dry {
			results[i].WouldRecordID = e.ProviderID
			continue
		}
		if err := lr.appendEntry(e, absolute); err != nil {
			return fail(err), nil
		}
		results[i].RecordedID = e.ProviderID
	}
	return results, nil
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

func (l *Library) verifyEntry(ctx context.Context, e RecordEntry, dry bool) error {
	name := e.RelativePath
	if dry {
		if _, err := l.local.Stat(ctx, name); err != nil {
			return err
		}
		spelling, err := appendPathSpelling(l.root, name)
		if err == nil && spelling != name {
			err = errors.New("path spelling differs")
		}
		return err
	}
	f, err := l.local.DeleteStat(ctx, name)
	if err != nil {
		return err
	}
	if f == nil {
		return errors.New("file missing or spelling differs")
	}
	sum, err := l.local.Hash(ctx, name)
	if err == nil && sum != e.SHA256 {
		err = errors.New("SHA-256 mismatch")
	}
	return err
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
	created := r.info == nil
	flags := os.O_WRONLY | os.O_APPEND
	if created {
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
	closeErr := f.Close()
	if err = errors.Join(err, closeErr); err != nil {
		return err
	}
	if created {
		return fileops.SyncExisting(r.name)
	}
	return nil
}
