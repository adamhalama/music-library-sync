package scdl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/auth"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
)

func TestSCDLRunUsesAbsoluteConfigWithRelativeTMPDIR(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("TMPDIR and shell test are POSIX-specific")
	}
	source, _ := setupSCDLTest(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relativeRoot, err := filepath.Rel(cwd, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCDL_CLIENT_ID", "resolved-id")
	t.Setenv("TMPDIR", relativeRoot)

	result := (&engine.SubprocessRunner{}).Run(context.Background(), engine.ExecSpec{
		Bin:  "/bin/sh",
		Args: []string{"-c", `printf '%s\n' "$XDG_CONFIG_HOME"`},
		Dir:  source.TargetDir,
		PrepareEnvironment: func(env []string) ([]string, func(), error) {
			return prepareEnvironment(env, source.TargetDir)
		},
	})
	if result.ExitCode != 0 {
		t.Fatalf("child failed: %+v", result)
	}
	configHome := strings.TrimSpace(result.StdoutTail)
	if !filepath.IsAbs(configHome) || filepath.Dir(configHome) != root {
		t.Errorf("child XDG_CONFIG_HOME = %q, want an absolute directory under %q", configHome, root)
	}
}

func writeTestSCDLConfig(t *testing.T, root, contents string) string {
	t.Helper()
	dir := filepath.Join(root, "scdl")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "scdl.cfg")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSCDLRunUsesPrivateConfig(t *testing.T) {
	for _, outcome := range []string{"success", "failure", "interrupt", "config-only"} {
		t.Run(outcome, func(t *testing.T) {
			source, defaults := setupSCDLTest(t)
			t.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+"/usr/bin:/bin")
			original := "[scdl]\nCLIENT_ID: saved-id\n  continuation\nauth_token = test-token\nname_format = {title}\n"
			path := writeTestSCDLConfig(t, os.Getenv("XDG_CONFIG_HOME"), original)
			t.Setenv("SCDL_CLIENT_ID", "resolved-id")
			t.Setenv("XDG_CACHE_HOME", t.TempDir())
			t.Setenv("UDL_TEST_SCDL_OUTCOME", outcome)
			log := filepath.Join(t.TempDir(), "runtime")
			t.Setenv("UDL_TEST_SCDL_RUNTIME", log)
			t.Setenv("UDL_TEST_SCDL_CLIENT", "client_id = resolved-id")
			if outcome == "config-only" {
				resolveSoundCloudClientIDFn = func() (string, error) { return "", nil }
				t.Cleanup(func() { resolveSoundCloudClientIDFn = auth.ResolveSoundCloudClientID })
				t.Setenv("UDL_TEST_SCDL_CLIENT", "CLIENT_ID: saved-id")
			}
			binary := filepath.Join(filepath.SplitList(os.Getenv("PATH"))[0], "scdl")
			const script = `#!/bin/sh
set -eu
case "$1" in
  --version) echo 3.0.9; exit 0 ;;
  -h) echo --yt-dlp-args; exit 0 ;;
esac
test "${SCDL_CLIENT_ID+x}" = ""
test "$XDG_CACHE_HOME" = "$XDG_CONFIG_HOME"
cfg="$XDG_CONFIG_HOME/scdl/scdl.cfg"
test "$(find "$XDG_CONFIG_HOME" -prune -perm 0700)" = "$XDG_CONFIG_HOME"
test "$(find "$cfg" -prune -perm 0600)" = "$cfg"
grep -Fxq "$UDL_TEST_SCDL_CLIENT" "$cfg"
if [ "$UDL_TEST_SCDL_OUTCOME" != config-only ]; then ! grep -Fq continuation "$cfg" || exit 8; fi
grep -Fxq 'auth_token = test-token' "$cfg"
grep -Fxq 'name_format = {title}' "$cfg"
printf 'child rewrote its config\n' > "$cfg"
printf '%s\n' "$XDG_CONFIG_HOME" > "$UDL_TEST_SCDL_RUNTIME"
case "$UDL_TEST_SCDL_OUTCOME" in
  failure) exit 7 ;;
  interrupt) while :; do sleep 0.1; done ;;
esac
`
			if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			spec, err := New().BuildExecSpec(source, defaults, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if outcome == "interrupt" {
				go func() {
					ticker := time.NewTicker(5 * time.Millisecond)
					defer ticker.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case <-ticker.C:
							if _, err := os.Stat(log); err == nil {
								cancel()
								return
							}
						}
					}
				}()
			}
			result := (&engine.SubprocessRunner{}).Run(ctx, spec)
			want := map[string]int{"success": 0, "failure": 7, "interrupt": 130, "config-only": 0}[outcome]
			if result.ExitCode != want {
				t.Fatalf("exit %d, want %d: %v %s", result.ExitCode, want, result.Err, result.StderrTail)
			}
			runtime, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			runtimeDir := strings.TrimSpace(string(runtime))
			if _, err := os.Stat(runtimeDir); !os.IsNotExist(err) {
				t.Fatalf("runtime dir still present: %v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil || sha256.Sum256(got) != sha256.Sum256([]byte(original)) {
				t.Fatalf("original scdl config changed: %v", err)
			}
		})
	}
}

func TestSCDLRunCombinesPrivateConfigWithVerifiedOAuth(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	executable, err := exec.Command(py, "-I", "-S", "-c", "import sys; print(sys.executable)").Output()
	if err != nil {
		t.Fatal(err)
	}
	source, defaults := setupSCDLTest(t)
	source.Enabled = true
	source.URL = "https://soundcloud.com/fixture/sets/songs"
	const original = "[scdl]\nclient_id = old-id\nAUTH_TOKEN: fixture-oauth\nname_format = {title}\n[other]\nvalue = preserved\n"
	configPath := writeTestSCDLConfig(t, os.Getenv("XDG_CONFIG_HOME"), original)
	t.Setenv("SCDL_CLIENT_ID", "fixture-client-id")
	packages := t.TempDir()
	t.Setenv("PYTHONPATH", packages)
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("FIXTURE_RUNTIME_LOG", filepath.Join(t.TempDir(), "runtime"))
	if err := os.Mkdir(filepath.Join(packages, "scdl"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"scdl/scdl.py": `
def _get_config(path):
    from configparser import RawConfigParser
    config = RawConfigParser()
    config.read(path)
    return config
`,
		"yt_dlp.py": `
import sys
import types
from urllib.request import HTTPRedirectHandler

class YoutubeDL:
    def __init__(self, params):
        self.params = params

class Extractor:
    def _verify_oauth_token(self, value):
        assert value == "fixture-oauth"
        self.report_login()
    def report_login(self):
        pass

for name, attrs in {
    "extractor": {},
    "extractor.soundcloud": {"SoundcloudBaseIE": Extractor},
    "networking": {},
    "networking._urllib": {"RedirectHandler": HTTPRedirectHandler},
    "utils": {"DownloadError": RuntimeError},
}.items():
    child = types.ModuleType("yt_dlp." + name)
    child.__dict__.update(attrs)
    sys.modules[child.__name__] = child
`,
	} {
		if err := os.WriteFile(filepath.Join(packages, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const launcher = `
import os
import pathlib
import sys
if "--version" in sys.argv:
    print("3.0.9")
    sys.exit(0)
if "-h" in sys.argv:
    print("--yt-dlp-args")
    sys.exit(0)
from scdl.scdl import _get_config
from yt_dlp.extractor.soundcloud import SoundcloudBaseIE

home = pathlib.Path(os.environ["XDG_CONFIG_HOME"])
assert home == pathlib.Path(os.environ["XDG_CACHE_HOME"])
config = home / "scdl" / "scdl.cfg"
assert "fixture-oauth" not in config.read_text()
options = _get_config(config)
assert options["other"]["value"] == "preserved"
assert options["scdl"]["client_id"] == "fixture-client-id"
assert "SCDL_CLIENT_ID" not in os.environ
args = " ".join(sys.argv)
assert "fixture-client-id" not in args and "fixture-oauth" not in args
assert sys.argv[sys.argv.index("--name-format") + 1] == "{title}"
bootstrap = pathlib.Path(os.environ["PYTHONPATH"].split(os.pathsep)[0])
pathlib.Path(os.environ["FIXTURE_RUNTIME_LOG"]).write_text(str(home) + "\n" + str(bootstrap) + "\n")
token = options["scdl"]["auth_token"]
SoundcloudBaseIE()._verify_oauth_token(token)
assert (bootstrap / "signed-in").is_file()
with config.open("w") as file:
    options.write(file)
assert token == options["scdl"]["auth_token"]
assert token not in config.read_text()
print("oauth=" + token)
`
	binary := filepath.Join(os.Getenv("PATH"), "scdl")
	if err := os.WriteFile(binary, []byte("#!"+strings.TrimSpace(string(executable))+"\n"+launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	syncer := engine.NewSyncer(map[string]engine.Adapter{"scdl": New()}, engine.NewSubprocessRunner(nil, &stdout, &stderr), nil)
	result, err := syncer.Sync(context.Background(), config.Config{Defaults: defaults, Sources: []config.Source{source}}, engine.SyncOptions{NoPreflight: true})
	if err != nil || result.Succeeded != 1 || result.Failed != 0 || !strings.Contains(stdout.String(), "oauth=***") ||
		strings.Contains(stdout.String()+stderr.String(), "fixture-oauth") {
		t.Fatalf("signed scdl run failed or leaked OAuth: %+v, %v, stdout=%q, stderr=%q", result, err, stdout.String(), stderr.String())
	}
	runtime, err := os.ReadFile(os.Getenv("FIXTURE_RUNTIME_LOG"))
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range strings.Split(strings.TrimSpace(string(runtime)), "\n") {
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatalf("runtime directory still present: %s (%v)", dir, err)
		}
	}
	if got, err := os.ReadFile(configPath); err != nil || string(got) != original {
		t.Fatalf("original config changed: %v", err)
	}
}
