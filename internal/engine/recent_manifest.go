package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// RecentBatch is one prepared selection from a recent window of the Likes
// listing. Unlike a LikesApproval, it never claims to hold the whole feed.
type RecentBatch struct {
	Revision string `json:"revision"`
	// Selected holds every approved Like, newest first, including the ones
	// whose download failed. Position counts the visible rows only, so it is
	// not an index into Window.
	Selected []ApprovedLike `json:"selected"`
	// Window optionally lists the inspected Likes, newest first, including
	// tracks that were already known.
	Window []string `json:"window,omitempty"`
}

// Order returns the newest-first order the batch is known to have observed.
func (b RecentBatch) Order() []string {
	if len(b.Window) > 0 {
		return b.Window
	}
	order := make([]string, 0, len(b.Selected))
	for _, like := range b.Selected {
		order = append(order, like.SoundCloudID)
	}
	return order
}

// Digest identifies the batch. It excludes Window, so adding that optional
// field later does not turn a reserved batch into a new one.
func (b RecentBatch) Digest(url, library string) string {
	data, _ := json.Marshal(struct { // Strings and integers always marshal.
		Kind     string         `json:"kind"`
		SourceID string         `json:"sourceId"`
		URL      string         `json:"url"`
		Library  string         `json:"library"`
		Revision string         `json:"revision"`
		Selected []ApprovedLike `json:"selected"`
	}{"recent-likes", LikesSourceID, url, library, b.Revision, b.Selected})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func (b RecentBatch) Validate() error {
	if !lowerSHA256(b.Revision) {
		return errors.New("invalid revision")
	}
	if len(b.Selected) == 0 {
		return errors.New("no selected Likes")
	}
	at := make(map[string]int, len(b.Window))
	for i, id := range b.Window {
		if !validLikeID(id) || id[0] == '0' || at[id] != 0 {
			return errors.New("invalid or repeated ID in window")
		}
		at[id] = i + 1
	}
	seen := map[string]bool{}
	position, place := 0, 0
	for _, like := range b.Selected {
		id := like.SoundCloudID
		if !validLikeID(id) || id[0] == '0' || seen[id] {
			return errors.New("invalid or repeated ID in selected")
		}
		if like.Position <= position {
			return errors.New("selected must be newest first with increasing positions")
		}
		if len(b.Window) > 0 && at[id] <= place {
			return errors.New("selected and window disagree")
		}
		seen[id], position, place = true, like.Position, at[id]
	}
	return nil
}

// RecentManifest is the Mac helper's record of its prepared batches and of the
// verified files that have settled in the music folder.
type RecentManifest struct {
	URL     string
	Library string // the server library the batches were prepared for
	Batches []RecentBatch
	Files   map[string]VerifiedMedia
}

// Likes presents the delivered files in the form the reservation checks use.
// Order is the newest partial observation, never a complete feed.
func (m RecentManifest) Likes() VerifiedLikes {
	return VerifiedLikes{Files: m.Files, Order: m.Batches[len(m.Batches)-1].Order()}
}

// recentAudio lists the formats Rekordbox can import.
var recentAudio = []string{".mp3", ".m4a", ".flac", ".wav", ".aiff"}

// ReadRecentManifest reads a private file written by the Mac helper. The file
// is trusted, but every field is checked and an unknown one is refused.
func ReadRecentManifest(path string) (RecentManifest, error) {
	var m RecentManifest
	data, err := readPrivateFile(path)
	if err != nil {
		return m, fmt.Errorf("recent manifest: %w", err)
	}
	var raw struct {
		Version  int           `json:"version"`
		SourceID string        `json:"sourceId"`
		URL      string        `json:"url"`
		Library  string        `json:"library"`
		Batches  []RecentBatch `json:"batches"`
		Files    map[string]struct {
			Path   string `json:"path"`
			Size   int64  `json:"size"`
			SHA256 string `json:"sha256"`
		} `json:"files"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&raw); err != nil {
		return m, fmt.Errorf("invalid recent manifest: %w", err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return m, errors.New("invalid recent manifest: data after the JSON object")
	}
	switch {
	case raw.Version != 1:
		return m, fmt.Errorf("unsupported recent manifest version %d", raw.Version)
	case raw.SourceID != LikesSourceID:
		return m, errors.New("invalid recent manifest: unexpected sourceId")
	case !likesURL.MatchString(raw.URL):
		return m, errors.New("invalid recent manifest: url is not a SoundCloud Likes address")
	case !filepath.IsAbs(raw.Library) || filepath.Clean(raw.Library) != raw.Library:
		return m, errors.New("invalid recent manifest: library must be a clean absolute path")
	case len(raw.Batches) == 0:
		return m, errors.New("invalid recent manifest: no batches")
	case raw.Files == nil:
		return m, errors.New("invalid recent manifest: files is missing")
	}
	selected := map[string]bool{}
	for i, batch := range raw.Batches {
		if err := batch.Validate(); err != nil {
			return m, fmt.Errorf("invalid recent manifest: batch %d: %w", i+1, err)
		}
		for _, like := range batch.Selected {
			selected[like.SoundCloudID] = true
		}
	}
	files := make(map[string]VerifiedMedia, len(raw.Files))
	owners := map[string]bool{}
	for id, file := range raw.Files {
		key := likePathKey(file.Path)
		switch {
		case !selected[id]:
			return m, fmt.Errorf("invalid recent manifest: file %q belongs to no batch", id)
		case strings.Contains(file.Path, "/") || !safePublicationPath(file.Path) || !slices.Contains(recentAudio, strings.ToLower(filepath.Ext(file.Path))):
			return m, fmt.Errorf("invalid recent manifest: file %s needs a plain audio file name", id)
		case file.Size <= 0 || !lowerSHA256(file.SHA256):
			return m, fmt.Errorf("invalid recent manifest: file %s has an invalid size or digest", id)
		case owners[key]:
			return m, fmt.Errorf("invalid recent manifest: file %s shares its name with another Like", id)
		}
		owners[key] = true
		files[id] = VerifiedMedia{Path: file.Path, SHA256: file.SHA256, Size: file.Size}
	}
	return RecentManifest{URL: raw.URL, Library: raw.Library, Batches: slices.Clone(raw.Batches), Files: files}, nil
}

func lowerSHA256(sum string) bool {
	return len(sum) == 64 && strings.Trim(sum, "0123456789abcdef") == ""
}

// readPrivateFile refuses links and files that other users can access.
func readPrivateFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("must be a regular file that only its owner can access (chmod 600)")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		return nil, errors.New("file changed while opening it")
	}
	const limit = 16 << 20
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && len(data) > limit {
		err = errors.New("file is too large")
	}
	return data, err
}
