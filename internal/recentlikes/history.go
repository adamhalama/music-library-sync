package recentlikes

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/fileops"
)

const historyLimit = 64 << 20

var mediaExtensions = []string{".mp3", ".flac", ".wav", ".aif", ".aiff", ".m4a", ".mp4", ".aac", ".ogg", ".opus"}

type history struct {
	ids    map[string]bool // Every downloaded, verified, pending or approved ID.
	names  map[string]bool // Simplified names of the files in the library.
	digest string          // Exact contents of every record.
}

// loadHistory fails if any configured record is missing or damaged. Guessing
// that a track is new would download it twice.
func loadHistory(cfg settings) (history, error) {
	h := history{ids: map[string]bool{}, names: map[string]bool{}}
	digest := sha256.New()
	read := func(path string) ([]byte, error) {
		data, _, err := readCanonical(path, historyLimit)
		if err != nil {
			return nil, fmt.Errorf("download history: %w", err)
		}
		fmt.Fprintf(digest, "%q %x\n", path, sha256.Sum256(data))
		return data, nil
	}
	add := func(id string) error {
		if !idPattern.MatchString(id) {
			return errors.New("the download history contains an invalid track ID")
		}
		h.ids[id] = true
		return nil
	}

	state := cfg.History.StateFile
	data, err := read(state)
	if err != nil {
		return h, err
	}
	if err := completeLines(data); err != nil {
		return h, err
	}
	rows, err := engine.ParseSoundCloudStateRows(data)
	if err != nil {
		return h, err
	}
	parsed := 0
	for id, paths := range rows {
		parsed += len(paths)
		if err := add(id); err != nil {
			return h, err
		}
	}
	if parsed == 0 || parsed != countRecords(data) {
		return h, errors.New("the .scdl state is empty or has an unreadable row")
	}

	if path := cfg.History.ArchiveFile; path != "" {
		if data, err = read(path); err != nil {
			return h, err
		}
		if err := completeLines(data); err != nil {
			return h, err
		}
		for _, line := range bytes.Split(data, []byte("\n")) {
			if n := len(bytes.Fields(line)); n != 0 && n != 2 {
				return h, errors.New("the download archive has an unreadable row")
			}
		}
		archived, err := engine.ParseSoundCloudArchiveIDs(data)
		if err != nil {
			return h, err
		}
		for id := range archived {
			if err := add(id); err != nil {
				return h, err
			}
		}
	}

	if cfg.Batch {
		if *cfg.History.VerifiedRecord {
			return h, errors.New("batch mode does not support history.verifiedRecord")
		}
		if err := checkNoBatchVerifiedRecord(state); err != nil {
			return h, err
		}
	} else if _, err := os.Lstat(state + ".verified.json"); err == nil || !errors.Is(err, fs.ErrNotExist) || *cfg.History.VerifiedRecord {
		if data, err = read(state + ".verified.json"); err != nil {
			return h, err
		}
		var record struct {
			URL     string                          `json:"url"`
			Library string                          `json:"library"`
			Order   []string                        `json:"order"`
			Files   map[string]engine.VerifiedMedia `json:"files"`
		}
		if err := decodeStrict(data, &record); err != nil || record.Files == nil || !cfg.ownsLikes(record.URL) {
			return h, errors.New("the verified record is damaged or belongs to another profile")
		}
		// A file without a .scdl row is a pending publication.
		for id := range record.Files {
			if err := add(id); err != nil {
				return h, err
			}
		}
		for _, id := range record.Order {
			if err := add(id); err != nil {
				return h, err
			}
		}
	}

	approvals := slices.Clone(cfg.History.ApprovalFiles)
	entries, err := os.ReadDir(filepath.Dir(state))
	if err != nil {
		return h, err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), filepath.Base(state)+".") && strings.HasSuffix(e.Name(), ".approval.json") {
			approvals = append(approvals, filepath.Join(filepath.Dir(state), e.Name()))
		}
	}
	for _, path := range approvals {
		if _, err := read(path); err != nil {
			return h, err
		}
		a, err := engine.ReadLikesApproval(path)
		if err != nil || !cfg.ownsLikes(a.URL) {
			return h, errors.New("a Likes approval is damaged or belongs to another profile")
		}
		// Feed lists every Like. Only Tracks were approved.
		for _, t := range a.Tracks {
			if err := add(t.SoundCloudID); err != nil {
				return h, err
			}
		}
	}

	if root := cfg.History.ExistingLibrary; root != "" {
		if err := h.scan(cfg, root); err != nil {
			return h, fmt.Errorf("existing library: %w", err)
		}
	}
	for _, root := range cfg.History.LibraryRoots {
		if err := h.scan(cfg, root); err != nil {
			return h, fmt.Errorf("library: %w", err)
		}
	}
	h.digest = fmt.Sprintf("%x", digest.Sum(nil))
	return h, nil
}

func (c settings) ownsLikes(address string) bool {
	return strings.EqualFold(strings.TrimSuffix(address, "/"), c.ProfileURL+"/likes")
}

func completeLines(data []byte) error {
	if len(data) > 0 && data[len(data)-1] != '\n' {
		return errors.New("a download history file ends mid-line")
	}
	return nil
}

func countRecords(data []byte) int {
	n := 0
	for _, line := range bytes.Split(data, []byte("\n")) {
		if line = bytes.TrimSpace(line); len(line) > 0 && line[0] != '#' {
			n++
		}
	}
	return n
}

// scan indexes names for tracks that no record mentions. An unreadable or
// unmounted library is an error, not an empty one.
func (h *history) scan(cfg settings, root string) error {
	media := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if strings.HasPrefix(name, ".udl-stage-") || strings.HasPrefix(name, ".udl-append-") {
				return fmt.Errorf("unfinished download %q", path)
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(path)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err == nil {
				if info, err := os.Stat(target); err != nil {
					return err
				} else if info.IsDir() && !slices.ContainsFunc(cfg.History.LibraryRoots, func(r string) bool { return within(r, target) }) {
					return fmt.Errorf("linked folder %q leads outside libraryRoots", path)
				}
			}
		}
		if slices.Contains(mediaExtensions, strings.ToLower(filepath.Ext(name))) {
			media++
			stem := strings.TrimSuffix(name, filepath.Ext(name))
			h.names[nameKey(stem)] = true
			for _, digits := range strings.FieldsFunc(stem, func(r rune) bool { return r < '0' || r > '9' }) {
				h.names["#"+digits] = true
			}
		}
		return nil
	})
	if err == nil && media == 0 && !(cfg.Batch && cfg.History.ExistingLibrary != "" && root == cfg.History.LibraryRoots[0]) {
		err = fmt.Errorf("%q contains no music, check that it is available", root)
	}
	return err
}

// nameKey ignores the punctuation that downloaders replace in filenames.
func nameKey(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			return r
		}
		return -1
	}, fileops.ComparisonKey(name))
}

func (h history) hasFile(t track) bool {
	title, artist := nameKey(t.Title), nameKey(t.User.Username)
	return h.names["#"+t.id()] || h.names[title] || h.names[artist+title] || h.names[title+artist]
}
