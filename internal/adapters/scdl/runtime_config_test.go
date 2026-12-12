package scdl

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jaa/update-downloads/internal/auth"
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
