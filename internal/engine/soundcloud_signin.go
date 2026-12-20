package engine

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jaa/update-downloads/internal/auth"
	"github.com/jaa/update-downloads/internal/config"
)

//go:embed soundcloud_signin.py
var soundCloudSignInBootstrap []byte

type soundCloudSignInKey struct{}

type soundCloudSignIn struct {
	token string
	args  []string
}

func soundCloudSignInFromContext(ctx context.Context) soundCloudSignIn {
	signIn, _ := ctx.Value(soundCloudSignInKey{}).(soundCloudSignIn)
	return signIn
}

func prepareSoundCloudSignIn(ctx context.Context, source config.Source) (context.Context, error) {
	if source.Adapter.Kind != "scdl" || ctx.Value(soundCloudSignInKey{}) != nil {
		return ctx, nil
	}
	workDir, err := config.ExpandPath(source.TargetDir)
	if err != nil {
		return ctx, errors.New("udl can't verify SoundCloud sign-in settings")
	}
	token, args, err := auth.ResolveSCDLSignIn(source.Adapter.ExtraArgs, workDir)
	if err != nil {
		return ctx, err
	}
	signIn := soundCloudSignIn{token: token, args: args}
	if token != "" && (!signIn.trustedURL(source.URL) || !signIn.trustedURL(effectiveSoundCloudListURL(source))) {
		return ctx, errUntrustedSoundCloudSignInURL
	}
	return context.WithValue(ctx, soundCloudSignInKey{}, signIn), nil
}

var errUntrustedSoundCloudSignInURL = errors.New("SoundCloud sign-in requires a trusted HTTPS SoundCloud URL")

func soundCloudSignInStillAnonymous(source config.Source) bool {
	workDir, err := config.ExpandPath(source.TargetDir)
	if err != nil {
		return false
	}
	token, _, err := auth.ResolveSCDLSignIn(source.Adapter.ExtraArgs, workDir)
	return err == nil && token == ""
}

func (a soundCloudSignIn) trustedURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Fragment != "" ||
		parsed.RawPath != "" || a.credentialInURL(raw) || strings.ContainsAny(parsed.Path, "\\\r\n\t") {
		return false
	}
	switch parsed.Host {
	case "soundcloud.com", "www.soundcloud.com", "m.soundcloud.com":
		// Avoid player, redirect and shortlink extractors. The normal track,
		// set and user extractors resolve these paths through SoundCloud's API.
		user, _, _ := strings.Cut(strings.TrimPrefix(parsed.Path, "/"), "/")
		return user != "" && strings.Trim(user, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") == ""
	case "api.soundcloud.com", "api-v2.soundcloud.com":
		parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		if len(parts) != 2 || parts[0] != "tracks" && parts[0] != "playlists" {
			return false
		}
		id, err := strconv.ParseUint(parts[1], 10, 64)
		return err == nil && id != 0
	}
	return false
}

func (a soundCloudSignIn) credentialInURL(raw string) bool {
	decoded, err := url.PathUnescape(raw)
	return strings.Contains(raw, a.token) || err == nil && strings.Contains(decoded, a.token)
}

// Only the Python process gets the token, through an anonymous pipe. The
// temporary directory holds the bootstrap and its private result files.
func (a soundCloudSignIn) prepareCommand(cmd *exec.Cmd, scdl bool, selection []soundCloudRemoteTrack, mismatchPath string, signedIn func()) (func(), error) {
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	tempRoot, err := filepath.Abs(os.TempDir())
	if err != nil {
		return nil, errors.New("could not prepare private SoundCloud sign-in")
	}
	dir, err := os.MkdirTemp(tempRoot, "udl-soundcloud-")
	if err != nil {
		return nil, errors.New("could not prepare private SoundCloud sign-in")
	}
	r, w, err := os.Pipe()
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, errors.New("could not prepare private SoundCloud sign-in")
	}
	proof := filepath.Join(dir, "signed-in")
	cleanup := func() {
		if info, err := os.Lstat(proof); err == nil && info.Mode().IsRegular() {
			signedIn()
		}
		_ = r.Close()
		_ = os.RemoveAll(dir)
	}
	_, writeErr := w.WriteString(a.token)
	if err := errors.Join(writeErr, w.Close(), os.WriteFile(filepath.Join(dir, "sitecustomize.py"), soundCloudSignInBootstrap, 0o600)); err != nil {
		cleanup()
		return nil, errors.New("could not prepare private SoundCloud sign-in")
	}
	if len(selection) > 0 {
		var ids strings.Builder
		for _, track := range selection {
			ids.WriteString(track.ID + "\n")
		}
		if err := os.WriteFile(filepath.Join(dir, "selection"), []byte(ids.String()), 0o600); err != nil {
			cleanup()
			return nil, errors.New("could not prepare private SoundCloud selection")
		}
	}
	pythonPath := dir
	if existing := os.Getenv("PYTHONPATH"); existing != "" {
		pythonPath += string(os.PathListSeparator) + existing
	}
	env := append(cmd.Environ(), "PYTHONPATH="+pythonPath,
		fmt.Sprintf("UDL_SOUNDCLOUD_AUTH_FD=%d", 3+len(cmd.ExtraFiles)),
		"UDL_SOUNDCLOUD_AUTH_PROOF="+proof)
	if scdl {
		env = append(env, "UDL_SOUNDCLOUD_AUTH_MODE=scdl")
	} else {
		// Pass the resolved executable, never argv[0] or a path relative to the
		// child's working directory. Standard yt-dlp zipapps need it at startup.
		launcher, err := filepath.Abs(cmd.Path)
		if err != nil {
			cleanup()
			return nil, errors.New("could not resolve the SoundCloud downloader")
		}
		env = append(env, "UDL_SOUNDCLOUD_AUTH_MODE=yt-dlp", "UDL_SOUNDCLOUD_AUTH_LAUNCHER="+launcher)
	}
	env = append(env, "UDL_SOUNDCLOUD_SELECTION_MISMATCH="+mismatchPath)
	cmd.Env = env
	cmd.ExtraFiles = append(cmd.ExtraFiles, r)
	return cleanup, nil
}

const soundCloudGuestFallback = "Provided authorization token is invalid. Continuing as guest"

func (a soundCloudSignIn) lookup(ctx context.Context, resource, template string, options ...string) ([]byte, bool, error) {
	if !a.trustedURL(resource) {
		return nil, false, errUntrustedSoundCloudSignInURL
	}
	const rowPrefix = "udl-track\t"
	args := []string{"--ignore-config", "--no-plugin-dirs", "--no-cache-dir", "--no-quiet", "--no-progress", "--simulate", "--print", rowPrefix + template}
	args = append(args, options...)
	args = append(args, "--", resource)
	cmd := exec.CommandContext(ctx, "yt-dlp", args...)
	signedIn := false
	cleanup, err := a.prepareCommand(cmd, false, nil, "", func() { signedIn = true })
	if err != nil {
		return nil, false, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	cleanup()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, false, err
		}
		return nil, false, errors.New("signed-in SoundCloud lookup failed")
	}
	var rows, log bytes.Buffer
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		if row, ok := bytes.CutPrefix(line, []byte(rowPrefix)); ok {
			if bytes.Contains(row, []byte(a.token)) {
				return nil, false, errors.New("signed-in SoundCloud lookup returned unsafe track metadata")
			}
			rows.Write(row)
			rows.WriteByte('\n')
		} else {
			log.Write(line)
			log.WriteByte('\n')
		}
	}
	log.Write(stderr.Bytes())
	if !signedIn || bytes.Contains(log.Bytes(), []byte(soundCloudGuestFallback)) {
		return nil, false, errors.New("SoundCloud sign-in could not be confirmed during track lookup")
	}
	return rows.Bytes(), bytes.Contains(log.Bytes(), []byte("WARNING:")), nil
}

const soundCloudSelectionMismatch = ".udl-scdl-selection-mismatch"

var errSoundCloudSelectionMismatch = errors.New("SoundCloud track order changed after selection; rebuild the plan")

func (stage downloadStage) checkSelectionMismatch() error {
	_, err := os.Lstat(filepath.Join(stage.dir, soundCloudSelectionMismatch))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("check SoundCloud selection: %w", err)
	default:
		return errSoundCloudSelectionMismatch
	}
}

func (stage *scdlDownloadStage) verifySelectedTracks(planned []soundCloudRemoteTrack) error {
	selected := idSet{}
	for _, track := range planned {
		selected[track.ID] = struct{}{}
	}
	completed, err := stage.completedFiles()
	if err != nil {
		return err
	}
	for _, track := range completed {
		if _, ok := selected[track.ID]; !ok {
			return errSoundCloudSelectionMismatch
		}
	}
	return nil
}
