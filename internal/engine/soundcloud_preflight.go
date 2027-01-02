package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/output"
	"golang.org/x/text/unicode/norm"

	"github.com/jaa/update-downloads/internal/fileops"
)

type soundCloudRemoteTrack struct {
	ID     string
	Title  string
	Artist string
	URL    string
}

type SoundCloudLocalFile struct {
	Stem string
}

type soundCloudLocalFile = SoundCloudLocalFile

type soundCloudLocalMatcher struct {
	files   []soundCloudLocalFile
	used    []bool
	exact   map[string][]int
	idTitle map[string][]int
}

func newSoundCloudLocalMatcher(files []soundCloudLocalFile) soundCloudLocalMatcher {
	m := soundCloudLocalMatcher{
		files: append([]soundCloudLocalFile(nil), files...),
		used:  make([]bool, len(files)), exact: map[string][]int{}, idTitle: map[string][]int{},
	}
	for i, file := range m.files {
		if key := normalizeTrackKey(file.Stem); key != "" {
			m.exact[key] = append(m.exact[key], i)
		}
		if base, id, ok := splitSoundCloudFilenameID(file.Stem); ok {
			key := normalizeTrackKey(base)
			if key != "" {
				m.idTitle[key+"\x00"+id] = append(m.idTitle[key+"\x00"+id], i)
			}
		}
	}
	return m
}

func (m *soundCloudLocalMatcher) consume(title, id string) bool {
	key := normalizeTrackKey(title)
	if key == "" {
		return false
	}
	consume := func(indices []int) bool {
		for _, i := range indices {
			if !m.used[i] {
				m.used[i] = true
				return true
			}
		}
		return false
	}
	if consume(m.exact[key]) {
		return true
	}
	return consume(m.idTitle[key+"\x00"+strings.TrimSpace(id)])
}

type SoundCloudRemoteTrack = soundCloudRemoteTrack

type soundCloudSyncEntry struct {
	RawLine  string
	ID       string
	FilePath string
}

type soundCloudSyncState struct {
	Entries []soundCloudSyncEntry
	ByID    map[string]soundCloudSyncEntry
}

type idSet map[string]struct{}

var enumerateSoundCloudTracksFn = enumerateSoundCloudTracks
var enumerateSoundCloudTracksWithLimitFn = enumerateSoundCloudTracksWithLimit

func effectiveSoundCloudListURL(source config.Source) string {
	base := strings.TrimSpace(source.URL)
	if SoundCloudURLHasResourcePath(base) {
		return base
	}
	mode := detectSoundCloudMode(source.Adapter.ExtraArgs)
	switch mode {
	case "-t":
		return appendURLPath(base, "tracks")
	case "-f":
		return appendURLPath(base, "likes")
	case "-C":
		return appendURLPath(base, "comments")
	case "-p":
		return appendURLPath(base, "sets")
	case "-r":
		return appendURLPath(base, "reposts")
	default:
		return base
	}
}

// SoundCloudURLHasResourcePath distinguishes a user root (where scdl's mode
// selects likes/uploads/etc.) from an explicit track, set, or likes URL.
func SoundCloudURLHasResourcePath(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && len(strings.Split(strings.Trim(parsed.Path, "/"), "/")) > 1
}

// isSoundCloudPageURL reports whether a track's URL is its page, which shows if
// the track has a private link. An API address, or NA, leaves that unknown.
func isSoundCloudPageURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "soundcloud.com", "www.soundcloud.com", "m.soundcloud.com":
		return SoundCloudURLHasResourcePath(raw)
	}
	return false
}

func detectSoundCloudMode(args []string) string {
	if hasFlagArg(args, "-a") {
		return "-a"
	}
	if hasFlagArg(args, "-t") {
		return "-t"
	}
	if hasFlagArg(args, "-f") {
		return "-f"
	}
	if hasFlagArg(args, "-C") {
		return "-C"
	}
	if hasFlagArg(args, "-p") {
		return "-p"
	}
	if hasFlagArg(args, "-r") {
		return "-r"
	}
	// Match scdl default behavior: when no mode is specified, download likes.
	return "-f"
}

func appendURLPath(base string, segment string) string {
	trimmedBase := strings.TrimSuffix(strings.TrimSpace(base), "/")
	if trimmedBase == "" {
		return base
	}
	if strings.HasSuffix(trimmedBase, "/"+segment) {
		return trimmedBase
	}
	return trimmedBase + "/" + segment
}

func hasFlagArg(args []string, candidate string) bool {
	for _, arg := range args {
		if strings.TrimSpace(arg) == candidate {
			return true
		}
	}
	return false
}

func enumerateSoundCloudTracks(ctx context.Context, source config.Source) ([]soundCloudRemoteTrack, error) {
	return enumerateSoundCloudTracksWithLimit(ctx, source, 0)
}

func enumerateSoundCloudTracksWithLimit(ctx context.Context, source config.Source, limit int) ([]soundCloudRemoteTrack, error) {
	ctx, err := prepareSoundCloudSignIn(ctx, source)
	if err != nil {
		return nil, err
	}
	listURL := effectiveSoundCloudListURL(source)
	requireComplete := requireCompleteSoundCloudList(ctx)
	if signIn := soundCloudSignInFromContext(ctx); signIn.token != "" {
		args := []string{"--flat-playlist"}
		if limit > 0 {
			args = append(args, "--playlist-end", strconv.Itoa(limit))
		}
		rows, warnings, err := signIn.lookup(ctx, listURL, "%(.{id,title,webpage_url,ie_key,extractor_key})j", args...)
		if err != nil {
			return nil, err
		}
		tracks, complete := parseSoundCloudVerificationRows(rows)
		if !complete {
			return nil, errors.New("signed-in SoundCloud lookup returned unrecognized track rows")
		}
		for _, track := range tracks {
			if strings.Contains(track.Title, signIn.token) || signIn.credentialInURL(track.URL) {
				return nil, errors.New("signed-in SoundCloud lookup returned unsafe track metadata")
			}
		}
		if requireComplete && warnings {
			return tracks, fmt.Errorf("%w (signed-in yt-dlp returned warnings)", errIncompleteSoundCloudList)
		}
		return tracks, nil
	}
	template := "%(id)s\t%(title)s\t%(webpage_url)s"
	if requireComplete {
		// JSON keeps tabs and newlines in titles from shifting the verification
		// fields. The tab form remains the compatibility format for ordinary
		// enumeration callers.
		template = "%(.{id,title,artist,uploader,webpage_url,ie_key})j"
	}
	args := []string{
		"--ignore-config",
		"--no-plugin-dirs",
		"--no-cache-dir",
		"--flat-playlist",
		"--print",
		template,
	}
	if limit > 0 {
		args = append(args, "--playlist-end", strconv.Itoa(limit))
	}
	args = append(args, listURL)
	cmd := exec.CommandContext(ctx, "yt-dlp", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	payload, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil, fmt.Errorf("yt-dlp preflight failed for %s: %s", output.DisplayURL(listURL), redactSoundCloudListError(listURL, strings.TrimSpace(stderr.String())))
		}
		return nil, fmt.Errorf("yt-dlp preflight failed for %s: %w", output.DisplayURL(listURL), err)
	}
	if requireComplete {
		tracks, complete := parseSoundCloudVerificationRows(payload)
		if stderr.Len() != 0 || !complete {
			return tracks, fmt.Errorf("%w (yt-dlp returned warnings or invalid track rows)", errIncompleteSoundCloudList)
		}
		return tracks, nil
	}
	return parseSoundCloudTrackList(payload)
}

// redactSoundCloudListError hides private links in a failed listing. The tracks
// are not known yet, so any word that looks like a token has to go.
func redactSoundCloudListError(listURL, detail string) string {
	return output.PossibleTokenRedactor(listURL)(output.SourceURLRedactor(listURL)(detail))
}

func StreamSoundCloudTracks(ctx context.Context, source config.Source, limit int, onTrack func(SoundCloudRemoteTrack) error) ([]SoundCloudRemoteTrack, error) {
	return enumerateSoundCloudTracksWithLimitStreaming(ctx, source, limit, onTrack)
}

func enumerateSoundCloudTracksWithLimitStreaming(ctx context.Context, source config.Source, limit int, onTrack func(SoundCloudRemoteTrack) error) ([]soundCloudRemoteTrack, error) {
	ctx, err := prepareSoundCloudSignIn(ctx, source)
	if err != nil {
		return nil, err
	}
	if soundCloudSignInFromContext(ctx).token != "" {
		tracks, err := enumerateSoundCloudTracksWithLimit(ctx, source, limit)
		if err != nil {
			return nil, err
		}
		if onTrack != nil {
			for _, track := range tracks {
				if err := onTrack(track); err != nil {
					return nil, err
				}
			}
		}
		return tracks, nil
	}
	listURL := effectiveSoundCloudListURL(source)
	args := []string{
		"--ignore-config",
		"--no-plugin-dirs",
		"--no-cache-dir",
		"--flat-playlist",
		"--print",
		"%(id)s\t%(title)s\t%(webpage_url)s",
	}
	if limit > 0 {
		args = append(args, "--playlist-end", strconv.Itoa(limit))
	}
	args = append(args, listURL)
	cmd := exec.CommandContext(ctx, "yt-dlp", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("yt-dlp preflight failed for %s: %w", output.DisplayURL(listURL), err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("yt-dlp preflight failed for %s: %w", output.DisplayURL(listURL), err)
	}

	tracks := []soundCloudRemoteTrack{}
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		track, ok := parseSoundCloudTrackLine(scanner.Text())
		if !ok {
			continue
		}
		tracks = append(tracks, track)
		if onTrack != nil {
			if err := onTrack(track); err != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				return nil, err
			}
		}
	}
	if scanErr := scanner.Err(); scanErr != nil && !errors.Is(scanErr, io.EOF) {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, fmt.Errorf("yt-dlp preflight failed for %s: %w", output.DisplayURL(listURL), scanErr)
	}
	if err := cmd.Wait(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return nil, fmt.Errorf("yt-dlp preflight failed for %s: %s", output.DisplayURL(listURL), redactSoundCloudListError(listURL, detail))
		}
		return nil, fmt.Errorf("yt-dlp preflight failed for %s: %w", output.DisplayURL(listURL), err)
	}
	return tracks, nil
}

type completeSoundCloudListKey struct{}

func requireCompleteSoundCloudList(ctx context.Context) bool {
	return ctx.Value(completeSoundCloudListKey{}) == true
}

var errIncompleteSoundCloudList = errors.New("could not verify the full track list")

func parseSoundCloudVerificationRows(payload []byte) ([]soundCloudRemoteTrack, bool) {
	scanner := bufio.NewScanner(bytes.NewReader(payload))
	var tracks []soundCloudRemoteTrack
	seen := idSet{}
	complete := true
	for scanner.Scan() {
		var row struct {
			ID           string `json:"id"`
			Title        string `json:"title"`
			Artist       string `json:"artist"`
			Uploader     string `json:"uploader"`
			URL          string `json:"webpage_url"`
			IEKey        string `json:"ie_key"`
			ExtractorKey string `json:"extractor_key"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil || row.ID == "" || row.ID == "NA" {
			complete = false
			continue
		}
		if row.Artist == "" {
			row.Artist = row.Uploader
		}
		tracks = append(tracks, soundCloudRemoteTrack{ID: row.ID, Title: row.Title, Artist: row.Artist, URL: row.URL})
		_, duplicate := seen[row.ID]
		id, err := strconv.ParseUint(row.ID, 10, 64)
		if duplicate || err != nil || id == 0 || row.IEKey != "Soundcloud" && row.ExtractorKey != "Soundcloud" {
			complete = false
		}
		seen[row.ID] = struct{}{}
	}
	return tracks, complete && scanner.Err() == nil
}

func parseSoundCloudTrackList(payload []byte) ([]soundCloudRemoteTrack, error) {
	scanner := bufio.NewScanner(bytes.NewReader(payload))
	tracks := make([]soundCloudRemoteTrack, 0)
	for scanner.Scan() {
		if track, ok := parseSoundCloudTrackLine(scanner.Text()); ok {
			tracks = append(tracks, track)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read yt-dlp track list: %w", err)
	}
	return tracks, nil
}

func parseSoundCloudTrackLine(raw string) (soundCloudRemoteTrack, bool) {
	line := strings.TrimSpace(raw)
	if line == "" {
		return soundCloudRemoteTrack{}, false
	}
	parts := strings.SplitN(line, "\t", 3)
	if len(parts) == 0 {
		return soundCloudRemoteTrack{}, false
	}
	id := strings.TrimSpace(parts[0])
	if id == "" || id == "NA" {
		return soundCloudRemoteTrack{}, false
	}
	title := ""
	url := ""
	if len(parts) > 1 {
		title = strings.TrimSpace(parts[1])
	}
	if len(parts) > 2 {
		url = strings.TrimSpace(parts[2])
	}
	return soundCloudRemoteTrack{ID: id, Title: title, URL: url}, true
}

func parseSoundCloudSyncState(path string) (soundCloudSyncState, error) {
	payload, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return soundCloudSyncState{}, err
	}
	return parseSoundCloudSyncStateBytes(payload)
}

func parseSoundCloudSyncStateBytes(payload []byte) (soundCloudSyncState, error) {
	state := soundCloudSyncState{
		Entries: make([]soundCloudSyncEntry, 0),
		ByID:    map[string]soundCloudSyncEntry{},
	}
	scanner := bufio.NewScanner(bytes.NewReader(payload))
	for scanner.Scan() {
		raw := strings.TrimSpace(scanner.Text())
		if raw == "" {
			continue
		}

		entry := soundCloudSyncEntry{RawLine: scanner.Text()}
		parts := strings.Fields(raw)
		if len(parts) >= 3 && parts[0] == "soundcloud" {
			rest := strings.TrimSpace(raw[len(parts[0]):])
			entry.ID = parts[1]
			entry.FilePath = strings.TrimSpace(rest[len(entry.ID):])
			if entry.ID != "" {
				state.ByID[entry.ID] = entry
			}
		}
		state.Entries = append(state.Entries, entry)
	}
	if err := scanner.Err(); err != nil {
		return state, err
	}
	return state, nil
}

func parseSoundCloudArchive(path string) (idSet, error) {
	payload, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return ParseSoundCloudArchiveIDs(payload)
}

// ParseSoundCloudArchiveIDs reads the provider IDs in an archive snapshot.
func ParseSoundCloudArchiveIDs(payload []byte) (map[string]struct{}, error) {
	known := idSet{}
	scanner := bufio.NewScanner(bytes.NewReader(payload))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if fields[0] != "soundcloud" {
			continue
		}
		id := strings.TrimSpace(fields[1])
		if id == "" {
			continue
		}
		known[id] = struct{}{}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return known, nil
}

func resolveSoundCloudArchivePath(source config.Source, defaults config.Defaults) (string, error) {
	return ResolveSoundCloudArchivePath(source, defaults)
}

// ResolveSoundCloudArchivePath includes a downloader-specific archive override.
func ResolveSoundCloudArchivePath(source config.Source, defaults config.Defaults) (string, error) {
	if raw, ok := extractYTDLPArgs(source.Adapter.ExtraArgs); ok {
		if archiveArg, found := extractDownloadArchiveArg(raw); found {
			return config.ResolveArchiveFile(defaults.StateDir, archiveArg, source.ID)
		}
	}
	return config.ResolveArchiveFile(defaults.StateDir, defaults.ArchiveFile, source.ID)
}

func extractYTDLPArgs(args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		token := strings.TrimSpace(args[i])
		if token == "--yt-dlp-args" {
			if i+1 >= len(args) {
				return "", false
			}
			return strings.TrimSpace(args[i+1]), true
		}
		if strings.HasPrefix(token, "--yt-dlp-args=") {
			return strings.TrimSpace(strings.TrimPrefix(token, "--yt-dlp-args=")), true
		}
	}
	return "", false
}

func extractDownloadArchiveArg(raw string) (string, bool) {
	tokens, err := config.SplitArgumentWords(raw)
	if err != nil {
		return "", false
	}
	path := ""
	for i := 0; i < len(tokens); i++ {
		switch option, value, _ := strings.Cut(tokens[i], "="); option {
		case "--no-download-archive":
			path = ""
		case "--download-archive":
			if tokens[i] == option && i+1 < len(tokens) {
				i++
				value = tokens[i]
			}
			path = value
		}
	}
	return path, path != ""
}

func buildSoundCloudPreflight(
	remoteTracks []soundCloudRemoteTrack,
	state soundCloudSyncState,
	archiveKnownIDs idSet,
	targetDir string,
	mode SoundCloudMode,
) (SoundCloudPreflight, map[string]struct{}, map[string]struct{}, map[string]struct{}) {
	localIndex := map[string]int{}
	var localFiles []soundCloudLocalFile
	if needsSoundCloudLocalIndex(remoteTracks, state, archiveKnownIDs, targetDir) {
		localFiles = scanSoundCloudLocalFiles(targetDir)
		localIndex = localFileTitleCounts(localFiles)
	}

	plan := planSoundCloudPreflightStage(soundCloudPlanStageInput{
		RemoteTracks:   remoteTracks,
		State:          state,
		ArchiveKnownID: archiveKnownIDs,
		LocalIndex:     localIndex,
		LocalFiles:     localFiles,
		TargetDir:      targetDir,
		Mode:           mode,
	})
	return plan.Preflight, plan.ArchiveGapID, plan.KnownGapID, plan.PlannedID
}

func stateEntryHasLocalFile(rawPath, targetDir string) bool {
	fullPath := strings.TrimSpace(rawPath)
	if fullPath == "" {
		return false
	}
	if !filepath.IsAbs(fullPath) {
		fullPath = filepath.Join(targetDir, fullPath)
	}
	if fileops.IsInStagingDir(fullPath) {
		return false
	}
	info, err := os.Stat(fullPath)
	if err != nil || info.IsDir() {
		return false
	}
	return true
}

func writeFilteredSyncStateFile(
	originalPath string,
	state soundCloudSyncState,
	removeIDs map[string]struct{},
) (string, error) {
	stateDir := filepath.Dir(originalPath)
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return "", err
	}

	tempFile, err := os.CreateTemp(stateDir, ".udl-sync-*.scdl")
	if err != nil {
		return "", err
	}
	defer func() {
		_ = tempFile.Close()
	}()

	for _, entry := range state.Entries {
		if entry.ID != "" {
			if _, shouldDrop := removeIDs[entry.ID]; shouldDrop {
				continue
			}
		}
		if _, writeErr := tempFile.WriteString(entry.RawLine + "\n"); writeErr != nil {
			_ = os.Remove(tempFile.Name())
			return "", writeErr
		}
	}

	if err := tempFile.Sync(); err != nil {
		_ = os.Remove(tempFile.Name())
		return "", err
	}
	return tempFile.Name(), nil
}

func writeFilteredArchiveFile(originalPath string, removeIDs map[string]struct{}) (string, error) {
	archiveDir := filepath.Dir(originalPath)
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		return "", err
	}

	tempFile, err := os.CreateTemp(archiveDir, ".udl-archive-*.txt")
	if err != nil {
		return "", err
	}
	defer func() {
		_ = tempFile.Close()
	}()

	payload, readErr := os.ReadFile(originalPath)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		_ = os.Remove(tempFile.Name())
		return "", readErr
	}

	if len(payload) > 0 {
		scanner := bufio.NewScanner(bytes.NewReader(payload))
		for scanner.Scan() {
			raw := scanner.Text()
			line := strings.TrimSpace(raw)
			if line == "" {
				if _, err := tempFile.WriteString("\n"); err != nil {
					_ = os.Remove(tempFile.Name())
					return "", err
				}
				continue
			}

			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == "soundcloud" {
				if _, shouldDrop := removeIDs[fields[1]]; shouldDrop {
					continue
				}
			}
			if _, err := tempFile.WriteString(raw + "\n"); err != nil {
				_ = os.Remove(tempFile.Name())
				return "", err
			}
		}
		if err := scanner.Err(); err != nil {
			_ = os.Remove(tempFile.Name())
			return "", err
		}
	}

	if err := tempFile.Sync(); err != nil {
		_ = os.Remove(tempFile.Name())
		return "", err
	}
	return tempFile.Name(), nil
}

func scanLocalMediaTitleIndex(targetDir string) map[string]int {
	return localFileTitleCounts(scanSoundCloudLocalFiles(targetDir))
}

func scanSoundCloudLocalFiles(targetDir string) []soundCloudLocalFile {
	files := []soundCloudLocalFile{}
	root := strings.TrimSpace(targetDir)
	if root == "" {
		return files
	}
	if _, err := os.Stat(root); err != nil {
		return files
	}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path != root && d.IsDir() && fileops.IsStagingDirName(d.Name()) {
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if !isMediaExt(ext) {
			return nil
		}
		stem := strings.TrimSpace(strings.TrimSuffix(name, ext))
		if normalizeTrackKey(stem) == "" {
			return nil
		}
		files = append(files, soundCloudLocalFile{Stem: stem})
		return nil
	})
	if err != nil {
		return files
	}
	return files
}

func localFileTitleCounts(files []soundCloudLocalFile) map[string]int {
	index := make(map[string]int, len(files))
	for _, file := range files {
		if key := normalizeTrackKey(file.Stem); key != "" {
			index[key]++
		}
	}
	return index
}

func splitSoundCloudFilenameID(stem string) (string, string, bool) {
	trimmed := strings.TrimSpace(stem)
	if len(trimmed) < 4 || !strings.HasSuffix(trimmed, "]") {
		return trimmed, "", false
	}
	open := strings.LastIndex(trimmed, "[")
	if open < 0 || open == len(trimmed)-2 {
		return trimmed, "", false
	}
	id := trimmed[open+1 : len(trimmed)-1]
	if strings.Trim(id, "0123456789") != "" {
		return trimmed, "", false
	}
	base := strings.TrimSpace(trimmed[:open])
	if base == "" {
		return trimmed, "", false
	}
	return base, id, true
}

func isMediaExt(ext string) bool {
	switch ext {
	case ".m4a", ".mp3", ".flac", ".opus", ".ogg", ".oga", ".vorbis", ".wav", ".aac", ".aif", ".aiff", ".alac", ".ape", ".wma", ".wv", ".mka", ".au", ".ac3":
		return true
	default:
		return false
	}
}

func normalizeTrackKey(raw string) string {
	trimmed := strings.TrimSpace(strings.ToLower(raw))
	if trimmed == "" {
		return ""
	}

	var b strings.Builder
	prevSpace := false
	for _, r := range norm.NFD.String(trimmed) {
		r = foldTrackKeyRune(r)
		switch {
		case unicode.Is(unicode.Mn, r):
			continue
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			prevSpace = false
		case unicode.IsSpace(r):
			if !prevSpace {
				b.WriteRune(' ')
				prevSpace = true
			}
		default:
			if !prevSpace {
				b.WriteRune(' ')
				prevSpace = true
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func foldTrackKeyRune(r rune) rune {
	switch r {
	case 'ø', 'Ø':
		return 'o'
	case 'đ', 'Đ':
		return 'd'
	case 'ł', 'Ł':
		return 'l'
	case 'ß':
		return 's'
	case 'æ', 'Æ':
		return 'a'
	case 'œ', 'Œ':
		return 'o'
	default:
		return r
	}
}

func copyTitleCountMap(in map[string]int) map[string]int {
	out := make(map[string]int, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func consumeLocalTitleMatch(available map[string]int, title string) bool {
	key := normalizeTrackKey(title)
	if key == "" {
		return false
	}
	count := available[key]
	if count <= 0 {
		return false
	}
	available[key] = count - 1
	return true
}

// FetchSoundCloudOrder reuses sync preflight enumeration without downloading.
func FetchSoundCloudOrder(ctx context.Context, source config.Source) ([]SoundCloudRemoteTrack, error) {
	return enumerateSoundCloudTracks(ctx, source)
}

// LoadSoundCloudStatePaths returns the ID-to-path mapping written by scdl.
// Paths may be absolute or relative to the configured target directory.
func LoadSoundCloudStatePaths(path string) (map[string]string, error) {
	state, err := parseSoundCloudSyncState(path)
	if err != nil {
		return nil, err
	}
	paths := make(map[string]string, len(state.ByID))
	for id, entry := range state.ByID {
		paths[id] = entry.FilePath
	}
	return paths, nil
}

// ParseSoundCloudStateRows preserves duplicate IDs and pathless IDs. Callers
// checking uniqueness cannot use the last-entry-wins ByID index.
func ParseSoundCloudStateRows(payload []byte) (map[string][]string, error) {
	state, err := parseSoundCloudSyncStateBytes(payload)
	if err != nil {
		return nil, err
	}
	rows := make(map[string][]string, len(state.ByID))
	for _, entry := range state.Entries {
		if id := parseSoundCloudArchiveLineID(entry.RawLine); id != "" {
			rows[id] = append(rows[id], entry.FilePath)
		}
	}
	return rows, nil
}
