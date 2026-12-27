package recentlikes

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jaa/update-downloads/internal/adapters/scdl"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
)

const (
	transferSCDL = "scdl"
	scratchName  = "scdl.partial"
)

var clientIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// transferSCDL saves the track with the normal scdl adapter. Everything that
// scdl reads or writes is in a scratch folder, which is always removed.
func (j *job) transferSCDL(ctx context.Context, t track, revision string, p *progress) (sum string, size int64, err error) {
	return j.transferSCDLIn(ctx, j.cfg.HoldingDir, t, revision, p)
}

func (j *job) transferSCDLIn(ctx context.Context, dir string, t track, revision string, p *progress) (sum string, size int64, err error) {
	// Without a guest ID the adapter would look for the user's own.
	if !clientIDPattern.MatchString(j.clientID) {
		return "", 0, errors.New("SoundCloud did not provide a guest session")
	}
	if err := errors.Join(ctx.Err(), unclaimedIn(dir)); err != nil {
		return "", 0, err
	}
	scratch := filepath.Join(dir, scratchName)
	if err := os.Mkdir(scratch, 0o700); err != nil {
		return "", 0, err
	}
	defer func() {
		if cleanErr := os.RemoveAll(scratch); cleanErr != nil {
			err = errors.Join(err, fmt.Errorf("remove the scratch folder: %w", cleanErr))
		}
	}()
	stage := filepath.Join(scratch, "stage")
	if err := os.Mkdir(stage, 0o700); err != nil {
		return "", 0, err
	}

	rel, sum, err := j.stage(ctx, dir, stage, scratch, t, revision, p)
	if err != nil {
		return "", 0, err
	}
	staged := filepath.Join(stage, rel)
	info, err := os.Lstat(staged)
	if err != nil {
		return "", 0, err
	}
	if info.Size() > maxBytes {
		return "", 0, errTooLarge
	}
	if err := os.Chmod(staged, 0o600); err != nil {
		return "", 0, err
	}
	return sum, info.Size(), j.keepIn(ctx, dir, staged, t, sum, info.Size())
}

var errTooLarge = errors.New("the file size is unreasonable")

func (j *job) stage(ctx context.Context, dir, stage, scratch string, t track, revision string, p *progress) (rel, sum string, err error) {
	restore, err := isolateEnvironment(scratch, j.clientID)
	if err != nil {
		return "", "", err
	}
	defer restore()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var tooLarge atomic.Bool
	grown := func(size int64) {
		p.bytes = size
		p.emit("downloading", "", 0)
		if size > maxBytes {
			tooLarge.Store(true)
			cancel()
		}
	}
	// This address names the track by ID, so it can never open a playlist or
	// another track that took over the public address.
	remote := engine.SoundCloudRemoteTrack{ID: t.id(), Title: t.Title, URL: "https://api.soundcloud.com/tracks/" + t.id()}
	rel, sum, err = engine.StageLike(ctx, stage, remote, grown, func(ctx context.Context, source config.Source) error {
		// yt-dlp checks the filter before it downloads media. The format
		// excludes previews, and the ID is the only name the file needs.
		source.Adapter.ExtraArgs = []string{"--name-format", "%(id)s.%(ext)s",
			"--yt-dlp-args", "--embed-thumbnail --embed-metadata --match-filter id=" + t.id() + " --format ba[format_id!*=preview]"}
		spec, err := scdl.New().BuildExecSpec(source, config.Defaults{}, time.Hour)
		if err != nil {
			return err
		}
		// A missing or incompatible scdl does not use up the only transfer.
		if err := j.claimIn(ctx, dir, t, revision); err != nil {
			return err
		}
		// scdl's own output can contain signed addresses.
		result := engine.NewSubprocessRunner(nil, io.Discard, io.Discard).Run(ctx, spec)
		switch {
		case result.TimedOut:
			return errors.New("scdl took too long")
		case result.Interrupted:
			return engine.ErrInterrupted
		case result.Err != nil || result.ExitCode != 0:
			return fmt.Errorf("scdl failed with exit code %d", result.ExitCode)
		}
		return nil
	})
	if tooLarge.Load() {
		return "", "", errTooLarge
	}
	return rel, sum, err
}

// isolateEnvironment hides the user's settings and credentials from the
// adapter, which reads them from this process, and from scdl, which inherits
// them. Only the means to find the programs remain.
func isolateEnvironment(scratch, clientID string) (restore func(), err error) {
	env := map[string]string{
		// The adapter would otherwise read the client ID from the keychain.
		"SCDL_CLIENT_ID": clientID,
		// This also disables the proxy in the macOS network settings.
		"NO_PROXY": "*", "no_proxy": "*",
	}
	for _, name := range []string{"PATH", "UDL_SCDL_BIN"} {
		if value, ok := os.LookupEnv(name); ok {
			env[name] = value
		}
	}
	for name, dir := range map[string]string{
		"HOME": "home", "TMPDIR": "tmp", "XDG_CONFIG_HOME": "config",
		"XDG_CACHE_HOME": "cache", "XDG_DATA_HOME": "data", "XDG_STATE_HOME": "state",
	} {
		env[name] = filepath.Join(scratch, dir)
		if err := os.Mkdir(env[name], 0o700); err != nil {
			return nil, err
		}
	}
	saved := map[string]string{}
	for _, entry := range os.Environ() {
		name, value, _ := strings.Cut(entry, "=")
		saved[name] = value
	}
	replace := func(env map[string]string) error {
		os.Clearenv()
		var err error
		for name, value := range env {
			err = errors.Join(err, os.Setenv(name, value))
		}
		return err
	}
	restore = func() { _ = replace(saved) }
	if err := replace(env); err != nil {
		restore()
		return nil, err
	}
	return restore, nil
}
