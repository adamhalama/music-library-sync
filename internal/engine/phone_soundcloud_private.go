package engine

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jaa/update-downloads/internal/config"
)

// scdl expects -l on its command line. Supply a placeholder that cannot
// resolve as a URL and fill it in from stdin inside the Python process.
type privateSetAdapter struct {
	Adapter
	secret string
}

const privateSetBootstrap = `import os
import sys

if sys.argv[1:3] == ["-l", "udl-private-track"]:
    try:
        os.environ.pop("PYTHONPATH", None)
        sys.argv[2] = sys.stdin.buffer.read().decode("ascii")
    except Exception:
        os._exit(78)
`

func (a privateSetAdapter) BuildExecSpec(src config.Source, defaults config.Defaults, timeout time.Duration) (ExecSpec, error) {
	spec, err := a.Adapter.BuildExecSpec(src, defaults, timeout)
	if err != nil {
		return ExecSpec{}, err
	}
	if len(spec.Args) < 2 || spec.Args[0] != "-l" || spec.Args[1] != src.URL ||
		spec.prepareCommand != nil || spec.Stdin != nil || !phoneSetSecret.MatchString(a.secret) {
		return ExecSpec{}, errPhone
	}
	spec.Args[1] = "udl-private-track"
	spec.Stdin = strings.NewReader(src.URL + "?secret_token=" + a.secret)
	prior := spec.RedactOutput
	spec.RedactOutput = func(line string) string {
		line = strings.ReplaceAll(line, a.secret, "***")
		if prior != nil {
			return prior(line)
		}
		return line
	}
	spec.prepareCommand = func(cmd *exec.Cmd) (func(), error) {
		tempRoot, err := filepath.Abs(os.TempDir())
		if err != nil {
			return nil, errPhone
		}
		dir, err := os.MkdirTemp(tempRoot, "udl-set-")
		if err != nil {
			return nil, errPhone
		}
		cleanup := func() { _ = os.RemoveAll(dir) }
		if err := os.WriteFile(filepath.Join(dir, "sitecustomize.py"), []byte(privateSetBootstrap), 0o600); err != nil {
			cleanup()
			return nil, errPhone
		}
		cmd.Env = append(cmd.Environ(), "PYTHONPATH="+dir)
		return cleanup, nil
	}
	return spec, nil
}
