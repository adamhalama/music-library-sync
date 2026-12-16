package scdl

import (
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jaa/update-downloads/internal/auth"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
)

type Adapter struct{}

var defaultYTDLPArgTokens = []string{"--embed-thumbnail", "--embed-metadata"}

type runtimeInfo struct {
	Bin               string
	Version           string
	SupportsYTDLPArgs bool
}

var (
	detectRuntimeOnce           sync.Once
	detectedRuntime             runtimeInfo
	resolveSoundCloudClientIDFn = auth.ResolveSoundCloudClientID
)

func New() *Adapter {
	return &Adapter{}
}

func (a *Adapter) Kind() string {
	return "scdl"
}

func (a *Adapter) Binary() string {
	return "scdl"
}

func (a *Adapter) MinVersion() string {
	return "3.0.0"
}

func (a *Adapter) RequiredEnv(source config.Source) []string {
	return nil
}

func (a *Adapter) Validate(source config.Source) error {
	if source.Type != config.SourceTypeSoundCloud {
		return fmt.Errorf("scdl adapter only supports soundcloud sources")
	}
	if source.Sync.AppendOnly {
		return config.ValidateAppendOnlySource(source)
	}
	return nil
}

func (a *Adapter) BuildExecSpec(source config.Source, defaults config.Defaults, timeout time.Duration) (engine.ExecSpec, error) {
	if err := config.ValidateDownloaderArgs(source); err != nil {
		return engine.ExecSpec{}, err
	}
	if source.Sync.AppendOnly {
		if err := config.ValidateAppendOnlySource(source); err != nil {
			return engine.ExecSpec{}, err
		}
		if !source.AppendOnlyStaging {
			return engine.ExecSpec{}, fmt.Errorf("sync.append_only requires isolated engine staging")
		}
	}
	runtimeInfo := resolveRuntimeInfo()
	targetDir, err := config.ExpandPath(source.TargetDir)
	if err != nil {
		return engine.ExecSpec{}, err
	}

	stageDir := source.DownloadStageDir
	if source.AppendOnlyStaging {
		stageDir = targetDir
	}
	if stageDir != "" {
		if err := validateStageDir(stageDir); err != nil {
			return engine.ExecSpec{}, err
		}
	}

	if strings.TrimSpace(source.StateFile) == "" {
		return engine.ExecSpec{}, fmt.Errorf("state_file is required for soundcloud source")
	}
	syncFilePath, err := config.ResolveStateFile(defaults.StateDir, source.StateFile)
	if err != nil {
		return engine.ExecSpec{}, err
	}

	var formats []string
	names := source.NameFormats(defaults)
	if names.NameFormat != nil {
		formats = append(formats, "--name-format", *names.NameFormat)
	}
	if names.PlaylistNameFormat != nil {
		formats = append(formats, "--playlist-name-format", *names.PlaylistNameFormat)
	}

	if len(formats) > 0 {
		source.Adapter.ExtraArgs = append(formats, source.Adapter.ExtraArgs...)
	}

	args := []string{"-l", source.URL}
	displayArgs := []string{"-l", sanitizeURL(source.URL)}
	if !source.AppendOnlyStaging && !engine.SoundCloudURLHasResourcePath(source.URL) && !containsSCDLMode(source.Adapter.ExtraArgs) {
		args = append(args, "-f")
		displayArgs = append(displayArgs, "-f")
	}
	if !source.DisableSyncMode {
		args = append(args, "--sync", syncFilePath)
		displayArgs = append(displayArgs, "--sync", syncFilePath)
	}

	extraArgs := stripManagedArgs(source.Adapter.ExtraArgs)
	for _, arg := range extraArgs {
		flag, _, _ := strings.Cut(arg, "=")
		// docopt accepts unambiguous prefixes of long flags.
		if len(flag) > 2 && strings.HasPrefix("--client-id", flag) {
			return engine.ExecSpec{}, fmt.Errorf("scdl client ID must be provided through SCDL_CLIENT_ID, macOS Keychain, or scdl.cfg")
		}
	}
	if engine.SoundCloudURLHasResourcePath(source.URL) {
		filtered := make([]string, 0, len(extraArgs))
		for _, arg := range extraArgs {
			switch arg {
			case "-f", "-t", "-r", "-C", "-p", "-a":
				continue
			}
			filtered = append(filtered, arg)
		}
		extraArgs = filtered
	}
	if source.DownloadStageDir != "" {
		extraArgs, err = stagedSCDLArgs(extraArgs, source.DownloadStageDir, targetDir)
		if err != nil {
			return engine.ExecSpec{}, err
		}
	}
	args = append(args, extraArgs...)
	displayArgs = append(displayArgs, extraArgs...)
	if source.Sync.AppendOnly {
		// Override scdl.cfg's output paths and templates as well as CLI defaults.
		managed := []string{"--path", targetDir, "--name-format", "%(title).180B [%(id)s]", "--playlist-name-format", "%(title).180B [%(id)s]"}
		if !containsArg(extraArgs, "--no-playlist-folder") {
			managed = append(managed, "--no-playlist-folder")
		}
		args = append(args, managed...)
		displayArgs = append(displayArgs, managed...)
	}

	breakOnExisting := true
	if source.Sync.BreakOnExisting != nil {
		breakOnExisting = *source.Sync.BreakOnExisting
	}

	archivePath := strings.TrimSpace(source.DownloadArchivePath)
	if archivePath == "" {
		archivePath, err = config.ResolveArchiveFile(defaults.StateDir, defaults.ArchiveFile, source.ID)
		if err != nil {
			return engine.ExecSpec{}, err
		}
	}

	ytdlpArgs, foundCustomYTDLP := extractYTDLPArgs(source.Adapter.ExtraArgs)
	if source.DownloadStageDir != "" {
		if !foundCustomYTDLP {
			ytdlpArgs = strings.Join(defaultYTDLPArgTokens, " ")
		}
		ytdlpArgs, err = stagedYTDLPArgs(ytdlpArgs, source.DownloadStageDir, archivePath, breakOnExisting, source.SelectedPlaylistIDs)
		if err != nil {
			return engine.ExecSpec{}, err
		}
	} else {
		if !foundCustomYTDLP {
			tokens := append([]string{}, defaultYTDLPArgTokens...)
			tokens = append(tokens, "--download-archive", archivePath)
			ytdlpArgs = strings.Join(tokens[:len(tokens)-1], " ") + " " + quoteYTDLPArg(archivePath)
		} else if !hasDownloadArchive(ytdlpArgs) {
			ytdlpArgs = strings.TrimSpace(ytdlpArgs + " --download-archive " + archivePath)
		}
		ytdlpArgs = normalizeYTDLPBreakArgs(ytdlpArgs, breakOnExisting)
		ytdlpArgs = normalizeYTDLPPlaylistItems(ytdlpArgs, source.SelectedPlaylistIDs)
	}
	ytdlpArgs = ensureSoundCloudDurationFilter(ytdlpArgs, containsArg(extraArgs, "--no-playlist"))
	ytdlpArgs += " --ignore-config --no-plugin-dirs --no-overwrites --no-post-overwrites"
	if !runtimeInfo.Compatible() {
		return engine.ExecSpec{}, fmt.Errorf(
			"scdl binary %q is incompatible: version=%s supports_yt_dlp_args=%t (requires scdl >= 3.0.0 with --yt-dlp-args); set PATH or UDL_SCDL_BIN to a compatible binary",
			runtimeInfo.Bin,
			runtimeInfo.VersionLabel(),
			runtimeInfo.SupportsYTDLPArgs,
		)
	}
	args = append(args, "--yt-dlp-args", ytdlpArgs)
	displayArgs = append(displayArgs, "--yt-dlp-args", ytdlpArgs)

	displayCommand := formatCommand(runtimeInfo.Bin, displayArgs)
	var redactOutput func(string) string
	if tokens, _ := auth.SCDLAuthTokens(args, targetDir); len(tokens) != 0 {
		secrets := append([]string(nil), tokens...)
		// yt-dlp can log an argument list using Python string escapes.
		escape := strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\r", `\r`, "\n", `\n`)
		for _, token := range tokens {
			escaped := escape.Replace(token)
			secrets = append(secrets, strings.ReplaceAll(escaped, "'", `\'`), strings.ReplaceAll(escaped, `"`, `\"`))
			if fields := strings.Fields(token); strings.HasPrefix(token, "OAuth") && len(fields) > 1 {
				secrets = append(secrets, fields[len(fields)-1])
			}
		}
		sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) })
		replacements := make([]string, 0, 2*len(secrets))
		for _, secret := range secrets {
			replacements = append(replacements, secret, "***")
		}
		redactOutput = strings.NewReplacer(replacements...).Replace
		displayCommand = redactOutput(displayCommand)
	}
	return engine.ExecSpec{
		Bin:            runtimeInfo.Bin,
		Args:           args,
		Dir:            targetDir,
		Timeout:        timeout,
		DisplayCommand: displayCommand,
		RedactOutput:   redactOutput,
		PrepareEnvironment: func(env []string) ([]string, func(), error) {
			return prepareEnvironment(env, targetDir)
		},
	}, nil
}

func quoteYTDLPArg(value string) string {
	if !strings.ContainsAny(value, " \t\r\n'\"\\") {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func formatCommand(bin string, args []string) string {
	parts := []string{bin}
	parts = append(parts, args...)
	return strings.Join(parts, " ")
}

func sanitizeURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}

func containsArg(args []string, needle string) bool {
	for _, candidate := range args {
		if strings.TrimSpace(candidate) == needle {
			return true
		}
	}
	return false
}

func containsSCDLMode(args []string) bool {
	for _, mode := range []string{"-a", "-t", "-f", "-C", "-p", "-r"} {
		if containsArg(args, mode) {
			return true
		}
	}
	return false
}

func containsYTDLPArgs(args []string) bool {
	for _, candidate := range args {
		trimmed := strings.TrimSpace(candidate)
		if trimmed == "--yt-dlp-args" || strings.HasPrefix(trimmed, "--yt-dlp-args=") {
			return true
		}
	}
	return false
}

func extractYTDLPArgs(args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		trimmed := strings.TrimSpace(args[i])
		if trimmed == "--yt-dlp-args" {
			if i+1 >= len(args) {
				return "", false
			}
			return strings.TrimSpace(args[i+1]), true
		}
		if strings.HasPrefix(trimmed, "--yt-dlp-args=") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "--yt-dlp-args=")), true
		}
	}
	return "", false
}

func stripManagedArgs(args []string) []string {
	filtered := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		trimmed := strings.TrimSpace(args[i])
		if trimmed == "--yt-dlp-args" || trimmed == "--sync" {
			i++
			continue
		}
		if strings.HasPrefix(trimmed, "--yt-dlp-args=") || strings.HasPrefix(trimmed, "--sync=") {
			continue
		}
		filtered = append(filtered, args[i])
	}
	return filtered
}

func normalizeYTDLPBreakArgs(raw string, breakOnExisting bool) string {
	parts := strings.Fields(strings.TrimSpace(raw))
	filtered := make([]string, 0, len(parts)+1)
	for _, token := range parts {
		if token == "--break-on-existing" || token == "--no-break-on-existing" {
			continue
		}
		filtered = append(filtered, token)
	}
	if breakOnExisting {
		filtered = append(filtered, "--break-on-existing")
	} else {
		filtered = append(filtered, "--no-break-on-existing")
	}
	return strings.Join(filtered, " ")
}

func normalizeYTDLPPlaylistItems(raw string, selected []int) string {
	parts := strings.Fields(strings.TrimSpace(raw))
	filtered := make([]string, 0, len(parts)+2)
	for i := 0; i < len(parts); i++ {
		token := parts[i]
		if token == "--playlist-items" {
			i++
			continue
		}
		if strings.HasPrefix(token, "--playlist-items=") {
			continue
		}
		filtered = append(filtered, token)
	}
	if len(selected) == 0 {
		return strings.Join(filtered, " ")
	}

	unique := map[int]struct{}{}
	ordered := make([]int, 0, len(selected))
	for _, idx := range selected {
		if idx <= 0 {
			continue
		}
		if _, seen := unique[idx]; seen {
			continue
		}
		unique[idx] = struct{}{}
		ordered = append(ordered, idx)
	}
	if len(ordered) == 0 {
		return strings.Join(filtered, " ")
	}

	partsOut := make([]string, 0, len(ordered))
	for _, idx := range ordered {
		partsOut = append(partsOut, strconv.Itoa(idx))
	}
	filtered = append(filtered, "--playlist-items", strings.Join(partsOut, ","))
	return strings.Join(filtered, " ")
}

func hasDownloadArchive(raw string) bool {
	tokens := strings.Fields(strings.TrimSpace(raw))
	for i := 0; i < len(tokens); i++ {
		token := tokens[i]
		if token == "--download-archive" {
			return i+1 < len(tokens)
		}
		if strings.HasPrefix(token, "--download-archive=") {
			return strings.TrimSpace(strings.TrimPrefix(token, "--download-archive=")) != ""
		}
	}
	return false
}

func resolveRuntimeInfo() runtimeInfo {
	detectRuntimeOnce.Do(func() {
		detectedRuntime = detectRuntimeInfo()
	})
	if strings.TrimSpace(detectedRuntime.Bin) == "" {
		return runtimeInfo{
			Bin:               "scdl",
			SupportsYTDLPArgs: true,
		}
	}
	return detectedRuntime
}

func detectRuntimeInfo() runtimeInfo {
	if override := strings.TrimSpace(os.Getenv("UDL_SCDL_BIN")); override != "" {
		return inspectRuntimeInfo(override)
	}

	candidates := discoverSCDLCandidates()
	if len(candidates) == 0 {
		return runtimeInfo{
			Bin:               "scdl",
			SupportsYTDLPArgs: true,
		}
	}

	fallback := candidates[0]
	fallbackInfo := inspectRuntimeInfo(fallback)
	for _, candidate := range candidates {
		info := inspectRuntimeInfo(candidate)
		if info.Compatible() {
			return info
		}
	}

	return fallbackInfo
}

func discoverSCDLCandidates() []string {
	seen := map[string]struct{}{}
	candidates := []string{}
	addCandidate := func(path string) {
		cleaned := filepath.Clean(strings.TrimSpace(path))
		if cleaned == "" {
			return
		}
		if _, ok := seen[cleaned]; ok {
			return
		}
		info, err := os.Stat(cleaned)
		if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
			return
		}
		seen[cleaned] = struct{}{}
		candidates = append(candidates, cleaned)
	}

	if lookup, err := exec.LookPath("scdl"); err == nil {
		addCandidate(lookup)
	}

	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		addCandidate(filepath.Join(dir, "scdl"))
	}

	return candidates
}

func supportsYTDLPArgs(binary string) bool {
	cmd := exec.Command(binary, "-h")
	output, err := cmd.CombinedOutput()
	if err != nil && len(output) == 0 {
		return false
	}
	return strings.Contains(strings.ToLower(string(output)), "--yt-dlp-args")
}

func inspectRuntimeInfo(binary string) runtimeInfo {
	return runtimeInfo{
		Bin:               binary,
		Version:           readSCDLVersion(binary),
		SupportsYTDLPArgs: supportsYTDLPArgs(binary),
	}
}

func readSCDLVersion(binary string) string {
	cmd := exec.Command(binary, "--version")
	output, err := cmd.CombinedOutput()
	if err != nil && len(output) == 0 {
		return ""
	}
	return extractSCDLVersion(string(output))
}

func extractSCDLVersion(raw string) string {
	for _, token := range strings.Fields(raw) {
		token = strings.TrimPrefix(strings.TrimSpace(token), "v")
		if isSCDLSemver(token) {
			return token
		}
	}
	return ""
}

func isSCDLSemver(raw string) bool {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

func (r runtimeInfo) Compatible() bool {
	return r.SupportsYTDLPArgs && compareSCDLVersions(r.Version, "3.0.0") >= 0
}

func (r runtimeInfo) VersionLabel() string {
	if strings.TrimSpace(r.Version) == "" {
		return "unknown"
	}
	return r.Version
}

func compareSCDLVersions(lhs string, rhs string) int {
	left := parseSCDLVersion(lhs)
	right := parseSCDLVersion(rhs)
	for i := 0; i < len(left); i++ {
		if left[i] < right[i] {
			return -1
		}
		if left[i] > right[i] {
			return 1
		}
	}
	return 0
}

func parseSCDLVersion(raw string) [3]int {
	parts := strings.Split(raw, ".")
	parsed := [3]int{}
	for i := 0; i < len(parts) && i < len(parsed); i++ {
		value, err := strconv.Atoi(parts[i])
		if err != nil {
			return [3]int{}
		}
		parsed[i] = value
	}
	return parsed
}

func resetRuntimeDetectionForTests() {
	detectRuntimeOnce = sync.Once{}
	detectedRuntime = runtimeInfo{}
}
