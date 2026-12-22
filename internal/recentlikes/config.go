package recentlikes

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/jaa/update-downloads/internal/fileops"
)

const (
	configVersion = 1
	minMaxPages   = 1
	maxMaxPages   = 20
)

type settings struct {
	Version         int             `json:"version"`
	ProfileURL      string          `json:"profileUrl"`
	UserID          string          `json:"userId"`
	CutoffTrackID   string          `json:"cutoffTrackId"`
	HoldingDir      string          `json:"holdingDir"`
	TransferMode    string          `json:"transferMode,omitempty"` // Omitted by default, which keeps old revisions valid.
	Batch           bool            `json:"batch,omitempty"`
	PriorHoldingDir string          `json:"priorHoldingDir,omitempty"`
	MaxPages        int             `json:"maxPages,omitempty"` // Omitted or 0 preserves single-page behavior and revisions.
	History         historySettings `json:"history"`
}

type historySettings struct {
	ExistingLibrary string   `json:"existingLibrary,omitempty"` // Read-only duplicate check for a separate, initially empty batch destination.
	StateFile       string   `json:"stateFile"`
	ArchiveFile     string   `json:"archiveFile"`    // "" states that the source has none.
	VerifiedRecord  *bool    `json:"verifiedRecord"` // Whether <stateFile>.verified.json must exist.
	ApprovalFiles   []string `json:"approvalFiles"`  // Approvals kept away from the state file.
	LibraryRoots    []string `json:"libraryRoots"`
}

var (
	profilePattern   = regexp.MustCompile(`^https://soundcloud\.com/[a-zA-Z0-9_-]+$`)
	permalinkPattern = regexp.MustCompile(`^https://soundcloud\.com/[a-zA-Z0-9_-]+/[a-zA-Z0-9_-]+$`)
	idPattern        = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	revisionPattern  = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func loadConfig(path string) (settings, error) {
	var c settings
	data, info, err := readCanonical(path, 64<<10)
	if err != nil {
		return c, err
	}
	if !private(info) {
		return c, errors.New("the configuration must be readable by its owner only (chmod 600)")
	}
	if err := decodeStrict(data, &c); err != nil {
		return c, err
	}
	h := c.History
	switch {
	case c.Version != configVersion:
		return c, fmt.Errorf("version must be %d", configVersion)
	case !profilePattern.MatchString(c.ProfileURL):
		return c, errors.New("profileUrl must be https://soundcloud.com/<name>")
	case !idPattern.MatchString(c.UserID) || !idPattern.MatchString(c.CutoffTrackID):
		return c, errors.New("userId and cutoffTrackId must be numeric provider IDs in quotes")
	case c.TransferMode != "" && c.TransferMode != transferSCDL:
		return c, fmt.Errorf("transferMode must be omitted or %q", transferSCDL)
	case c.TransferMode == transferSCDL && (strings.ContainsAny(c.HoldingDir, `%$\`) || strings.ContainsFunc(c.HoldingDir, unicode.IsControl)):
		return c, errors.New("scdl cannot use a holdingDir with %, $, a backslash or control characters")
	case !c.Batch && c.PriorHoldingDir != "":
		return c, errors.New("priorHoldingDir requires batch: true")
	case c.Batch && c.TransferMode != transferSCDL:
		return c, fmt.Errorf("batch mode requires transferMode %q", transferSCDL)
	case !strings.HasSuffix(h.StateFile, ".scdl"):
		return c, errors.New("history.stateFile must name the source's .scdl file")
	case h.VerifiedRecord == nil || h.ApprovalFiles == nil || len(h.LibraryRoots) == 0:
		return c, errors.New("history needs verifiedRecord, approvalFiles and at least one libraryRoots entry")
	case c.Batch && len(h.LibraryRoots) != 1:
		return c, errors.New("batch mode requires exactly one libraryRoots entry")
	case c.Batch && h.ArchiveFile == "":
		return c, errors.New("batch mode requires history.archiveFile")
	case c.Batch && *h.VerifiedRecord:
		return c, errors.New("batch mode does not support history.verifiedRecord")
	}
	var raw struct {
		MaxPages json.RawMessage            `json:"maxPages"`
		History  map[string]json.RawMessage `json:"history"`
	}
	if json.Unmarshal(data, &raw) != nil || raw.History["archiveFile"] == nil || bytes.Equal(raw.History["archiveFile"], []byte("null")) {
		return c, errors.New("history.archiveFile is required, use \"\" if the source has no archive")
	}
	if bytes.Equal(bytes.TrimSpace(raw.MaxPages), []byte("null")) {
		return c, fmt.Errorf("maxPages must be an integer between %d and %d", minMaxPages, maxMaxPages)
	}
	if _, err := effectiveMaxPages(c); err != nil {
		return c, err
	}
	dirs := append([]string{c.HoldingDir}, h.LibraryRoots...)
	if h.ExistingLibrary != "" {
		if !c.Batch || within(h.ExistingLibrary, h.LibraryRoots[0]) || within(h.LibraryRoots[0], h.ExistingLibrary) {
			return c, errors.New("existingLibrary requires a separate batch library")
		}
		dirs = append(dirs, h.ExistingLibrary)
	}
	if c.PriorHoldingDir != "" {
		dirs = append(dirs, c.PriorHoldingDir)
	}
	for _, dir := range dirs {
		if err := canonicalDir(dir); err != nil {
			return c, err
		}
	}
	info, err = os.Lstat(c.HoldingDir)
	if err != nil || !private(info) {
		return c, errors.New("holdingDir must be accessible by its owner only (chmod 700)")
	}
	if c.PriorHoldingDir != "" {
		info, err = os.Lstat(c.PriorHoldingDir)
		if err != nil || !private(info) {
			return c, errors.New("priorHoldingDir must be accessible by its owner only (chmod 700)")
		}
	}
	separate := append([]string{filepath.Dir(h.StateFile)}, h.LibraryRoots...)
	if h.ExistingLibrary != "" {
		separate = append(separate, h.ExistingLibrary)
	}
	for _, file := range append([]string{h.ArchiveFile}, h.ApprovalFiles...) {
		if file != "" {
			separate = append(separate, filepath.Dir(file))
		}
	}
	for _, dir := range separate {
		if within(dir, c.HoldingDir) || within(c.HoldingDir, dir) {
			return c, errors.New("holdingDir must be separate from the library and every history folder")
		}
	}
	if within(c.HoldingDir, filepath.Dir(path)) {
		return c, errors.New("the configuration must be outside holdingDir")
	}
	if c.PriorHoldingDir != "" {
		if within(c.HoldingDir, c.PriorHoldingDir) || within(c.PriorHoldingDir, c.HoldingDir) {
			return c, errors.New("priorHoldingDir must be separate from holdingDir")
		}
		for _, dir := range separate {
			if within(dir, c.PriorHoldingDir) || within(c.PriorHoldingDir, dir) {
				return c, errors.New("priorHoldingDir must be separate from the library and every history folder")
			}
		}
		if within(c.PriorHoldingDir, filepath.Dir(path)) {
			return c, errors.New("the configuration must be outside priorHoldingDir")
		}
	}
	if c.Batch {
		stateDir, archiveDir := filepath.Dir(h.StateFile), filepath.Dir(h.ArchiveFile)
		if err := canonicalDir(stateDir); err != nil {
			return c, err
		}
		if err := canonicalDir(archiveDir); err != nil {
			return c, err
		}
		if fileops.ComparisonKey(filepath.Clean(h.StateFile)) == fileops.ComparisonKey(filepath.Clean(h.ArchiveFile)) {
			return c, errors.New("history.stateFile and history.archiveFile must be different files")
		}
		if sInfo, sErr := os.Stat(h.StateFile); sErr == nil {
			if aInfo, aErr := os.Stat(h.ArchiveFile); aErr == nil && os.SameFile(sInfo, aInfo) {
				return c, errors.New("history.stateFile and history.archiveFile must be different files")
			}
		}
		lib := h.LibraryRoots[0]
		for _, dir := range []string{stateDir, archiveDir} {
			if within(lib, dir) || within(dir, lib) {
				return c, errors.New("history.stateFile and history.archiveFile must be separate from the library")
			}
		}
		if within(lib, filepath.Dir(path)) {
			return c, errors.New("the configuration must be outside the library")
		}
	}
	return c, nil
}

// within reports whether path is root or below it, under any name.
func within(root, path string) bool {
	info, err := os.Stat(root)
	if err != nil {
		return true
	}
	for {
		if other, err := os.Stat(path); err == nil && os.SameFile(info, other) {
			return true
		}
		if path == filepath.Dir(path) {
			return false
		}
		path = filepath.Dir(path)
	}
}

func canonicalDir(dir string) error {
	stored, err := fileops.CanonicalDir(dir)
	if err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(dir) || stored != dir || !info.IsDir() {
		return fmt.Errorf("expected an absolute, canonical directory instead of %q", dir)
	}
	return nil
}

// readCanonical refuses symlinks and alternative spellings, so that the lock
// and the records beside a file are the ones its owner uses.
func readCanonical(path string, limit int64) ([]byte, os.FileInfo, error) {
	if err := canonicalDir(filepath.Dir(path)); err != nil {
		return nil, nil, err
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return nil, nil, err
	}
	if filepath.Clean(path) != path || !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == filepath.Base(path) }) {
		return nil, nil, fmt.Errorf("%q: %w", path, os.ErrNotExist)
	}
	before, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%q must be a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, nil, err
	}
	after, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > limit || !os.SameFile(before, after) || after.Size() != int64(len(data)) {
		return nil, nil, fmt.Errorf("%q is too large or changed while it was read", path)
	}
	return data, after, nil
}

// decodeStrict accepts one JSON value with known, unrepeated keys.
func decodeStrict(data []byte, into any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if err := uniqueKeys(d); err != nil {
		return err
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("unexpected data after the JSON value")
	}
	return nil
}

func uniqueKeys(d *json.Decoder) error {
	tok, err := d.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for d.More() {
		if delim == '{' {
			key, err := d.Token()
			if err != nil {
				return err
			}
			// Field matching ignores case, so repeated keys must too.
			name := strings.ToLower(key.(string))
			if seen[name] {
				return fmt.Errorf("repeated key %q", key)
			}
			seen[name] = true
		}
		if err := uniqueKeys(d); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

func readSelection(in io.Reader, batch bool) (revision string, ids []string, err error) {
	limit := int64(4096)
	if batch {
		limit = 256 << 10
	}
	data, err := io.ReadAll(io.LimitReader(in, limit+1))
	var s struct {
		Revision string   `json:"revision"`
		IDs      []string `json:"ids"`
	}
	if err != nil || int64(len(data)) > limit || decodeStrict(data, &s) != nil ||
		!revisionPattern.MatchString(s.Revision) || len(s.IDs) == 0 {
		if batch {
			return "", nil, fmt.Errorf("expected a revision and one or more unique track IDs on stdin\n%w", errUsage)
		}
		return "", nil, fmt.Errorf("expected a revision and exactly one track ID on stdin\n%w", errUsage)
	}
	if !batch && len(s.IDs) != 1 {
		return "", nil, fmt.Errorf("expected a revision and exactly one track ID on stdin\n%w", errUsage)
	}
	seen := make(map[string]bool, len(s.IDs))
	for _, id := range s.IDs {
		if !idPattern.MatchString(id) || seen[id] {
			if batch {
				return "", nil, fmt.Errorf("expected a revision and one or more unique track IDs on stdin\n%w", errUsage)
			}
			return "", nil, fmt.Errorf("expected a revision and exactly one track ID on stdin\n%w", errUsage)
		}
		seen[id] = true
	}
	return s.Revision, s.IDs, nil
}
