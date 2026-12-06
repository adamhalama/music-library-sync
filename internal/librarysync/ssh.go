package librarysync

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type sshRunner func(ctx context.Context, args []string, in io.Reader, out io.Writer) error

type sshFS struct {
	host string
	root string
	run  sshRunner
}

func execSSH(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.Stdin, cmd.Stdout = in, out
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ssh: %w (%s)", err, strings.TrimSpace(stderr.String()))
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

func (s sshFS) command(ctx context.Context, script string, in io.Reader, out io.Writer, paths ...string) error {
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
	return s.run(ctx, []string{"-o", "BatchMode=yes", s.host, "--", command}, in, out)
}

func (s sshFS) Check(ctx context.Context) error {
	return s.command(ctx, "true", nil, io.Discard)
}

const listFormat = `'%P\0%s\0%T@\0'`

func (s sshFS) List(ctx context.Context, folder string) ([]File, error) {
	var out bytes.Buffer
	err := s.command(ctx, `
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
	err := s.command(ctx, `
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
	err := s.command(ctx, `resolve "$1" && p=$resolved && regular "$p" && sha256sum < "$p"`, nil, &out, path)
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

func (s sshFS) Read(ctx context.Context, path string, dst io.Writer) error {
	return s.command(ctx, `resolve "$1" && p=$resolved && regular "$p" && cat -- "$p"`, nil, dst, path)
}

func (s sshFS) DeleteStat(ctx context.Context, path string) (*File, error) {
	return s.Stat(ctx, path)
}

func (s sshFS) Delete(ctx context.Context, path string, _ *File) error {
	return s.command(ctx, `resolve "$1" && p=$resolved && regular "$p" && rm -- "$p"`, nil, io.Discard, path)
}

func (s sshFS) Mkdir(ctx context.Context, path string, parents bool) error {
	if parents {
		return s.command(ctx, `resolve "$1" && p=$resolved && mkdir -p -- "$p"`, nil, io.Discard, path)
	}
	return s.command(ctx, `resolve "$1" && p=$resolved && mkdir -m 700 -- "$p"`, nil, io.Discard, path)
}

func (s sshFS) Write(ctx context.Context, path string, src io.Reader) error {
	return s.command(ctx, `resolve "$1" && p=$resolved && set -C && cat > "$p"`, src, io.Discard, path)
}

func (s sshFS) Link(ctx context.Context, from, to string) error {
	return s.command(ctx, `resolve "$1" && a=$resolved && resolve "$2" && b=$resolved && regular "$a" && ln -T -- "$a" "$b"`, nil, io.Discard, from, to)
}

func (s sshFS) RemoveStage(ctx context.Context, folder string) error {
	return s.command(ctx, `resolve "$1" && p=$resolved && rm -f -- "$p/payload" && rmdir -- "$p"`, nil, io.Discard, folder)
}
