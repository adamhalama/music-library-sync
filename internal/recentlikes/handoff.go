package recentlikes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/fileops"
)

type deliveredFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type handoffManifest struct {
	Version  int                      `json:"version"`
	SourceID string                   `json:"sourceId"`
	URL      string                   `json:"url"`
	Library  string                   `json:"library"`
	Batches  []engine.RecentBatch     `json:"batches"`
	Files    map[string]deliveredFile `json:"files"`
}

type arrival struct {
	Blocked    bool   `json:"blocked,omitempty"`
	ID         string `json:"soundcloudId"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	Path       string `json:"path"`
	ContentKey string `json:"contentKey,omitempty"`
}

type handoffCatalog struct {
	Manifest handoffManifest      `json:"manifest"`
	Rows     map[string]frozenRow `json:"rows"`
	Arrivals map[string]arrival   `json:"arrivals"`
}

var errHandoff = errors.New("inconsistent Likes handoff records")

// Only a private transport may invoke these commands. Paths come from the
// worker, never from the SSH client. No command starts a provider request.
func handoff(ctx context.Context, config string, args []string, in io.Reader, out io.Writer) error {
	cfg, err := loadConfig(config)
	if err != nil {
		return err
	}
	p, err := validateBatchConfig(cfg)
	if err != nil {
		return err
	}
	_, release, busy, err := engine.LockSourceState(ctx, p.stateFile)
	if err != nil {
		return err
	}
	if busy {
		return errors.New("Likes busy, retry later")
	}
	defer release()
	c, err := readCatalog(cfg, p)
	if err != nil {
		return err
	}
	if len(args) == 3 && args[0] == "file" {
		id := args[1]
		m, ok := c.Manifest.Files[id]
		if !ok || args[2] != m.SHA256 {
			return errHandoff
		}
		return sendFile(p, m, out)
	}
	if len(args) != 1 {
		return errUsage
	}
	switch args[0] {
	case "manifest":
		return json.NewEncoder(out).Encode(c.Manifest)
	case "catalog":
		return json.NewEncoder(out).Encode(c)
	case "ack":
		return c.ack(p, in)
	}
	return errUsage
}

func sendFile(p batchPaths, m deliveredFile, out io.Writer) error {
	ok, info, err := inspectPublishedFile(p.libraryRoot, m.Path, m.SHA256, m.Size, nil)
	if err != nil || !ok {
		return errHandoff
	}
	f, err := os.Open(filepath.Join(p.libraryRoot, m.Path))
	if err != nil {
		return err
	}
	defer f.Close()
	got, err := f.Stat()
	if err != nil || !os.SameFile(info, got) {
		return errHandoff
	}
	_, err = io.CopyN(out, f, m.Size)
	return err
}

func records(dir string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}

// Keep all selected IDs, including unfulfilled ones. Only complete commits
// backed by both history lines can be requested by the receiver.
func readCatalog(cfg settings, p batchPaths) (handoffCatalog, error) {
	c := handoffCatalog{Manifest: handoffManifest{1, engine.LikesSourceID, cfg.ProfileURL + "/likes", p.libraryRoot, []engine.RecentBatch{}, map[string]deliveredFile{}}, Rows: map[string]frozenRow{}, Arrivals: map[string]arrival{}}
	if _, _, err := inspectBatchDir(p); err != nil {
		return c, err
	}
	entries, err := records(p.selectionsDir)
	if err != nil {
		return c, err
	}
	batches := make([]frozenBatch, 0, len(entries))
	for _, e := range entries {
		b, err := readFrozenBatch(filepath.Join(p.selectionsDir, e.Name()))
		if err != nil || validateFrozenBatchForConfig(b, e.Name(), cfg, p) != nil {
			return c, errHandoff
		}
		batches = append(batches, b)
	}
	slices.SortFunc(batches, func(a, b frozenBatch) int { return a.PreparedAt.Compare(b.PreparedAt) })
	for i, b := range batches {
		if i > 0 && batches[i-1].PreparedAt.Equal(b.PreparedAt) {
			return c, errHandoff
		}
		a := engine.RecentBatch{Revision: b.Revision, Window: b.Window}
		for _, r := range b.Selected {
			a.Selected = append(a.Selected, engine.ApprovedLike{SoundCloudID: r.ID, Position: r.Position})
			c.Rows[r.ID] = r
		}
		if err := a.Validate(); err != nil {
			return c, err
		}
		c.Manifest.Batches = append(c.Manifest.Batches, a)
	}
	entries, err = records(p.committedDir)
	if err != nil {
		return c, err
	}
	history, err := catalogHistory(p)
	if err != nil {
		return c, err
	}
	for _, e := range entries {
		r, err := readCommittedRecord(filepath.Join(p.committedDir, e.Name()))
		id := r.SoundCloudID
		row, ok := c.Rows[id]
		if err != nil || !ok || e.Name() != id+".json" || r.LibraryRoot != p.libraryRoot || r.StateFile != p.stateFile || r.ArchiveFile != p.archiveFile || r.Size > maxBytes ||
			(r.SourceDir != filepath.Join(p.holdingDir, transfersDirName, id) && (p.priorHoldingDir == "" || r.SourceDir != p.priorHoldingDir)) {
			return c, errHandoff
		}
		n, err := strconv.ParseUint(id, 10, 64)
		t := track{Title: row.Title, ID: n}
		if err != nil {
			return c, errHandoff
		}
		name, err := publishedFilename(t, filepath.Ext(r.RelativePath))
		if err != nil || name != r.RelativePath {
			return c, errHandoff
		}
		if history[id] != name {
			return c, errHandoff
		}
		info, err := os.Lstat(filepath.Join(p.libraryRoot, name))
		if err != nil || !info.Mode().IsRegular() || info.Size() != r.Size {
			return c, errHandoff
		}
		if n, ok := fileLinkCount(info); ok && n != 1 {
			return c, errHandoff
		}
		c.Manifest.Files[id] = deliveredFile{name, r.Size, r.SHA256}
	}
	data, info, err := readCanonical(filepath.Join(p.holdingDir, "arrivals.json"), historyLimit)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil || !private(info) || decodeStrict(data, &c.Arrivals) != nil || c.Arrivals == nil {
		return c, errHandoff
	}
	for id, item := range c.Arrivals {
		if id != item.ID || !c.matches(item) {
			return c, errHandoff
		}
	}
	return c, nil
}

func (c handoffCatalog) matches(a arrival) bool {
	m, ok := c.Manifest.Files[a.ID]
	return ok && !(a.Blocked && a.ContentKey != "") && m.SHA256 == a.SHA256 && m.Size == a.Size && filepath.IsAbs(a.Path) && filepath.Clean(a.Path) == a.Path && !strings.ContainsRune(a.Path, 0) && filepath.Base(a.Path) == m.Path && (a.ContentKey == "" || revisionPattern.MatchString(a.ContentKey))
}

func (c handoffCatalog) ack(p batchPaths, in io.Reader) error {
	var ack struct {
		Version int       `json:"version"`
		Items   []arrival `json:"items"`
	}
	data, err := io.ReadAll(io.LimitReader(in, historyLimit+1))
	if err != nil || len(data) > historyLimit || decodeStrict(data, &ack) != nil || ack.Version != 1 || ack.Items == nil {
		return errHandoff
	}
	seen := map[string]bool{}
	changed := false
	for _, a := range ack.Items {
		if seen[a.ID] || !c.matches(a) {
			return errHandoff
		}
		seen[a.ID] = true
		old, known := c.Arrivals[a.ID]
		if known && (old.Path != a.Path || old.ContentKey != "" && a.ContentKey != "" && old.ContentKey != a.ContentKey) {
			return errHandoff
		}
		if !known || old.ContentKey == "" && (a.ContentKey != "" || a.Blocked && !old.Blocked) {
			c.Arrivals[a.ID] = a
			changed = true
		}
	}
	if !changed {
		return nil
	}
	data, err = json.Marshal(c.Arrivals)
	if err != nil {
		return err
	}
	return fileops.ReplaceDurable(filepath.Join(p.holdingDir, "arrivals.json"), data)
}

// Index both histories once per request. Refuse noncanonical or ambiguous
// records for committed tracks, just as publication does.
func catalogHistory(p batchPaths) (map[string]string, error) {
	state, _, err := readCanonical(p.stateFile, historyLimit)
	if err != nil || completeLines(state) != nil {
		return nil, errHandoff
	}
	archive, _, err := readCanonical(p.archiveFile, historyLimit)
	if err != nil || completeLines(archive) != nil {
		return nil, errHandoff
	}
	rows, err := engine.ParseSoundCloudStateRows(state)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	exact := map[string]bool{}
	for _, line := range strings.Split(string(archive), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return nil, errHandoff
		}
		if fields[0] == "soundcloud" {
			if !idPattern.MatchString(fields[1]) {
				return nil, errHandoff
			}
			counts[fields[1]]++
			exact[fields[1]] = line == "soundcloud "+fields[1]
		}
	}
	lines := map[string]bool{}
	for _, line := range strings.Split(string(state), "\n") {
		lines[line] = true
	}
	parsed := 0
	names := map[string]int{}
	valid := map[string]string{}
	for id, paths := range rows {
		if !idPattern.MatchString(id) {
			return nil, errHandoff
		}
		parsed += len(paths)
		for _, path := range paths {
			names[fileops.ComparisonKey(filepath.Base(path))]++
		}
	}
	if parsed == 0 || parsed != countRecords(state) {
		return nil, errHandoff
	}
	for id, paths := range rows {
		if len(paths) != 1 || counts[id] != 1 || !exact[id] {
			continue
		}
		name := filepath.Base(paths[0])
		if names[fileops.ComparisonKey(name)] == 1 && paths[0] == filepath.Join(p.libraryRoot, name) && lines["soundcloud "+id+" "+paths[0]] {
			valid[id] = name
		}
	}
	return valid, nil
}
