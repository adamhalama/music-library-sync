package librarysync

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	sshSmallTimeout      = 2 * time.Minute
	sshTransferTimeout   = 30 * time.Minute
	sshWaitDelay         = 5 * time.Second
	DefaultAppendTimeout = 15 * time.Minute
)

type sshRunner func(ctx context.Context, args []string, in io.Reader, out io.Writer) error

type sshFS struct {
	host string
	root string
	run  sshRunner
}

type transportError struct{ err error }

func (e *transportError) Error() string { return e.err.Error() }
func (e *transportError) Unwrap() error { return e.err }

func isTransportError(err error) bool {
	if err == nil {
		return false
	}
	var te *transportError
	if errors.As(err, &te) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 255
}

func sshBaseArgs(host string) []string {
	return []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		host, "--",
	}
}

func withSSHDeadline(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, timeout)
}

func execSSH(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.WaitDelay = sshWaitDelay
	cmd.Stdin, cmd.Stdout = in, out
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if ctxErr := ctx.Err(); ctxErr != nil {
			if msg != "" {
				return &transportError{fmt.Errorf("ssh: %w (%s)", ctxErr, msg)}
			}
			return &transportError{fmt.Errorf("ssh: %w", ctxErr)}
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 255 {
			return &transportError{fmt.Errorf("ssh: %w (%s)", err, msg)}
		}
		return fmt.Errorf("ssh: %w (%s)", err, msg)
	}
	return nil
}

func shellQuote(arg string) string {
	return "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
}

func validSSHHost(host string) bool {
	return host != "" && !strings.HasPrefix(host, "-") &&
		strings.IndexFunc(host, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

const sshRoot = `
# Preserve trailing newlines in filenames through command substitution.
root=$(realpath -e -- "$1" && printf .) || exit 1
root=${root%??}
[ -d "$root" ] || exit 1
shift
resolve() {
    if [ "$1" = . ]; then
        resolved=$root
        return
    fi
    candidate=${root%/}/$1
    actual=$(realpath -m -- "$candidate" && printf .) || return
    actual=${actual%??}
    if [ "$actual" != "$candidate" ]; then
        printf 'symlink in library path: %s\n' "$candidate" >&2
        return 1
    fi
    resolved=$candidate
}
regular() {
    if [ -f "$1" ] && [ ! -L "$1" ]; then return; fi
    printf 'not a regular file: %s\n' "$1" >&2
    return 1
}
`

func (s sshFS) command(ctx context.Context, timeout time.Duration, script string, in io.Reader, out io.Writer, paths ...string) error {
	if !validSSHHost(s.host) {
		return fmt.Errorf("invalid library_sync.peer.ssh_host")
	}
	command := "sh -c " + shellQuote(sshRoot+script) + " sh " + shellQuote(s.root)
	for _, path := range paths {
		if !validRelative(path) {
			return fmt.Errorf("invalid library-relative path %q", path)
		}
		command += " " + shellQuote(path)
	}
	callCtx, cancel := withSSHDeadline(ctx, timeout)
	defer cancel()
	return s.run(callCtx, append(sshBaseArgs(s.host), command), in, out)
}

func (s sshFS) Check(ctx context.Context) error {
	return s.command(ctx, sshSmallTimeout, "true", nil, io.Discard)
}

const listFormat = `'%P\0%s\0%T@\0'`

func (s sshFS) List(ctx context.Context, folder string) ([]File, error) {
	var out bytes.Buffer
	err := s.command(ctx, sshSmallTimeout, `
resolve "$1" || exit 1
base=$resolved
if [ ! -e "$base" ] && [ ! -L "$base" ]; then exit 0; fi
[ -d "$base" ] || exit 1
find "$base" -mindepth 1 \( -iname '.udl-*' -o -iname '.stversions' -o -iname '.stfolder' -o -iname '.stignore' -o -iname '.ds_store' -o -iname '._*' -o -iname '*.part' -o -iname '*.partial' -o -iname '*.tmp' -o -iname '*.ytdl' \) -prune -o -type f -printf `+listFormat, nil, &out, folder)
	if err != nil {
		return nil, err
	}
	files, err := parseSSHFiles(out.Bytes(), folder)
	if err != nil {
		return nil, err
	}
	var visible []File
	for _, file := range files {
		if !ignoredPath(file.Path) {
			visible = append(visible, file)
		}
	}
	return visible, nil
}

func parseSSHFiles(payload []byte, folder string) ([]File, error) {
	if len(payload) == 0 {
		return nil, nil
	}
	fields := strings.Split(string(payload), "\x00")
	if len(fields)%3 != 1 || fields[len(fields)-1] != "" {
		return nil, fmt.Errorf("invalid peer file listing")
	}
	files := make([]File, 0, len(fields)/3)
	for i := 0; i < len(fields)-1; i += 3 {
		path := fields[i]
		switch {
		case path == "":
			path = folder
		case folder != ".":
			path = folder + "/" + path
		}
		size, sizeErr := strconv.ParseInt(fields[i+1], 10, 64)
		seconds, fraction, _ := strings.Cut(fields[i+2], ".")
		sec, secErr := strconv.ParseInt(seconds, 10, 64)
		ns, nsErr := strconv.ParseInt((fraction + "000000000")[:9], 10, 64)
		if strings.HasPrefix(seconds, "-") {
			ns = -ns
		}
		if sizeErr != nil || secErr != nil || nsErr != nil || size < 0 || !validRelative(path) {
			return nil, fmt.Errorf("invalid peer file listing")
		}
		files = append(files, File{Path: path, Size: size, ModTime: time.Unix(sec, ns)})
	}
	return files, nil
}

func (s sshFS) Stat(ctx context.Context, path string) (*File, error) {
	var out bytes.Buffer
	err := s.command(ctx, sshSmallTimeout, `
resolve "$1" || { printf "L"; exit 0; }
p=$resolved
if [ ! -e "$p" ] && [ ! -L "$p" ]; then exit 0; fi
if [ ! -f "$p" ] || [ -L "$p" ]; then printf '!'; exit 0; fi
find "$p" -maxdepth 0 -type f -printf `+listFormat, nil, &out, path)
	if err != nil {
		return nil, err
	}
	if out.String() == "L" {
		return nil, fmt.Errorf("%q: %w", path, errSymlink)
	}
	if out.String() == "!" {
		return nil, fmt.Errorf("%q: %w", path, errNotRegular)
	}
	files, err := parseSSHFiles(out.Bytes(), path)
	if err != nil || len(files) == 0 {
		return nil, err
	}
	return &files[0], nil
}

func (s sshFS) Hash(ctx context.Context, path string) (string, error) {
	var out bytes.Buffer
	err := s.command(ctx, sshTransferTimeout, `resolve "$1" && p=$resolved && regular "$p" && sha256sum < "$p"`, nil, &out, path)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out.String())
	if len(fields) != 2 || len(fields[0]) != 64 || fields[1] != "-" {
		return "", fmt.Errorf("invalid SHA-256 from peer")
	}
	if _, err := hex.DecodeString(fields[0]); err != nil {
		return "", fmt.Errorf("invalid SHA-256 from peer")
	}
	return fields[0], nil
}

func (s sshFS) HashMany(ctx context.Context, paths []string) (map[string]string, map[string]error, error) {
	hashes := make(map[string]string, len(paths))
	errs := make(map[string]error)
	if len(paths) == 0 {
		return hashes, errs, nil
	}
	requested := make(map[string]bool, len(paths))
	var stdin bytes.Buffer
	for _, p := range paths {
		if !validRelative(p) || p == "." {
			return nil, nil, fmt.Errorf("invalid library-relative path %q", p)
		}
		if requested[p] {
			continue
		}
		requested[p] = true
		stdin.WriteString(p)
		stdin.WriteByte(0)
	}
	var out bytes.Buffer
	err := s.command(ctx, sshTransferTimeout, `cd -- "$root" && xargs -0 -r sha256sum -z --`, &stdin, &out)
	partial := false
	if err != nil {
		if isTransportError(err) {
			return nil, nil, err
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 123 {
			partial = true
		} else {
			return nil, nil, err
		}
	}
	parsed, parseErr := parseSSHHashes(out.Bytes(), requested)
	if parseErr != nil {
		return nil, nil, parseErr
	}
	for p := range requested {
		if sum, ok := parsed[p]; ok {
			hashes[p] = sum
		} else if partial {
			errs[p] = fmt.Errorf("failed to hash peer file %q", p)
		} else {
			return nil, nil, fmt.Errorf("missing peer SHA-256 for %q", p)
		}
	}
	return hashes, errs, nil
}

func parseSSHHashes(payload []byte, requested map[string]bool) (map[string]string, error) {
	hashes := make(map[string]string, len(requested))
	if len(payload) == 0 {
		return hashes, nil
	}
	if payload[len(payload)-1] != 0 {
		return nil, fmt.Errorf("invalid batch SHA-256 output from peer")
	}
	records := bytes.Split(payload[:len(payload)-1], []byte{0})
	for _, rec := range records {
		if len(rec) < 67 || rec[64] != ' ' || (rec[65] != ' ' && rec[65] != '*') {
			return nil, fmt.Errorf("invalid batch SHA-256 entry from peer")
		}
		sum := string(rec[:64])
		if !validSHA256Hex(sum) {
			return nil, fmt.Errorf("invalid batch SHA-256 digest from peer")
		}
		name := string(rec[66:])
		if !requested[name] {
			return nil, fmt.Errorf("unexpected peer SHA-256 path %q", name)
		}
		if _, dup := hashes[name]; dup {
			return nil, fmt.Errorf("duplicate peer SHA-256 path %q", name)
		}
		hashes[name] = sum
	}
	return hashes, nil
}

func (s sshFS) Read(ctx context.Context, path string, dst io.Writer) error {
	return s.command(ctx, sshTransferTimeout, `resolve "$1" && p=$resolved && regular "$p" && cat -- "$p"`, nil, dst, path)
}

func (s sshFS) DeleteStat(ctx context.Context, path string) (*File, error) {
	return s.Stat(ctx, path)
}
