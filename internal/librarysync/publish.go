package librarysync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/jaa/update-downloads/internal/engine"
)

const (
	publishMaxNameBytes = 255
	publishTempPrefix   = ".udl-publish-"
	publishTempSuffix   = ".tmp"
)

var publishSourceIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// PublishTrack copies one verified track from scratch/relative into
// library/sourceID/relative with exact on-disk spelling and no-clobber
// installation. It returns added=false, nil when an exact regular destination
// file with the same verified SHA-256 already exists.
func PublishTrack(ctx context.Context, scratch, library, sourceID, relative, sha256Hex string) (bool, error) {
	return publishTrack(ctx, scratch, library, sourceID, relative, sha256Hex, sourceID == engine.LikesSourceID)
}

func publishTrack(ctx context.Context, scratch, library, sourceID, relative, sha256Hex string, allowM4A bool) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !validPublishSourceID(sourceID) {
		return false, fmt.Errorf("invalid source id %q", sourceID)
	}
	if len(sha256Hex) != 64 || strings.Trim(sha256Hex, "0123456789abcdef") != "" {
		return false, fmt.Errorf("invalid verified sha256 %q", sha256Hex)
	}
	relParts, err := validatePublishMedia(relative, allowM4A)
	if err != nil {
		return false, err
	}
	if err := errors.Join(validateCanonicalRoot("scratch", scratch), validateCanonicalRoot("library", library)); err != nil {
		return false, err
	}
	if err := validateDisjointRoots(scratch, library); err != nil {
		return false, err
	}
	return publishTrackPlatform(ctx, scratch, library, relParts, append([]string{sourceID}, relParts...), sha256Hex)
}

func validPublishSourceID(id string) bool {
	return id != "" && len(id) <= publishMaxNameBytes && publishSourceIDPattern.MatchString(id) &&
		!ignoredPath(id) && !isBlockedPublishSegment(id)
}

func validatePublishRelative(sourceID, relative string) ([]string, error) {
	return validatePublishMedia(relative, sourceID == engine.LikesSourceID)
}

func validatePublishMedia(relative string, allowM4A bool) ([]string, error) {
	if relative == "" || relative == "." || strings.Contains(relative, "\\") ||
		strings.ContainsFunc(relative, unicode.IsControl) || !validRelative(relative) || ignoredPath(relative) {
		return nil, fmt.Errorf("unsafe or ignored scratch-relative path %q", relative)
	}
	parts := strings.Split(relative, "/")
	for _, part := range parts {
		if len(part) > publishMaxNameBytes || isBlockedPublishSegment(part) {
			return nil, fmt.Errorf("staged or unsafe path %q cannot be published", relative)
		}
	}
	base := parts[len(parts)-1]
	rawExt := path.Ext(base)
	if ext := strings.ToLower(rawExt); ext != ".mp3" && ext != ".flac" && !(allowM4A && ext == ".m4a") {
		return nil, fmt.Errorf("unsupported media path %q", relative)
	}
	if strings.Trim(strings.TrimSuffix(base, rawExt), ".") == "" {
		return nil, fmt.Errorf("unsafe media filename %q", relative)
	}
	return parts, nil
}

func isBlockedPublishSegment(part string) bool {
	folded := comparisonKey(part)
	if strings.HasPrefix(folded, ".syncthing.") || strings.Contains(folded, ".sync-conflict-") {
		return true
	}
	for _, suffix := range []string{".temp", ".crdownload", ".udl.bak"} {
		if strings.HasSuffix(folded, suffix) {
			return true
		}
	}
	if i := strings.LastIndex(folded, ".part-frag"); i >= 0 {
		n := folded[i+len(".part-frag"):]
		return n != "" && strings.Trim(n, "0123456789") == ""
	}
	return false
}

func validateCanonicalRoot(label, root string) error {
	if root == "" || !filepath.IsAbs(root) || strings.ContainsFunc(root, unicode.IsControl) || filepath.Clean(root) != root {
		return fmt.Errorf("%s root %q must be a canonical absolute directory", label, root)
	}
	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("%s root %q: %w", label, root, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s root %q: %w", label, root, errSymlink)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s root %q is not a directory", label, root)
	}
	if resolved, err := filepath.EvalSymlinks(root); err != nil {
		return fmt.Errorf("resolve %s root %q: %w", label, root, err)
	} else if resolved != root {
		return fmt.Errorf("%s root %q is not canonical (resolves to %q)", label, root, resolved)
	}
	return nil
}

func validateDisjointRoots(scratch, library string) error {
	sInfo, sErr := os.Lstat(scratch)
	lInfo, lErr := os.Lstat(library)
	if err := errors.Join(sErr, lErr); err != nil {
		return err
	}
	s, l := filepath.ToSlash(scratch), filepath.ToSlash(library)
	if s == "/" || l == "/" || containsPath(s, l) || containsPath(l, s) ||
		hasSameFileAncestor(library, sInfo) || hasSameFileAncestor(scratch, lInfo) {
		return fmt.Errorf("scratch root %q and library root %q must be disjoint", scratch, library)
	}
	return nil
}

func hasSameFileAncestor(p string, target os.FileInfo) bool {
	for cur := p; ; cur = filepath.Dir(cur) {
		if info, err := os.Lstat(cur); err == nil && os.SameFile(info, target) {
			return true
		}
		if parent := filepath.Dir(cur); parent == cur {
			return false
		}
	}
}

var errPathAlias = errors.New("ambiguous path alias")

func checkDirEntryAliases(entries []string, want string) (bool, error) {
	wantKey, hasExact := comparisonKey(want), false
	for _, entry := range entries {
		if entry == want {
			hasExact = true
		} else if comparisonKey(entry) == wantKey {
			return false, fmt.Errorf("%w %q for %q", errPathAlias, entry, want)
		}
	}
	return hasExact, nil
}
