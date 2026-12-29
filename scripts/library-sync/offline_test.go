package librarysync_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestOfflineShellScripts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("offline shell tests require a Unix environment (unsupported on Windows)")
	}
	var bashPath string
	for _, tool := range []string{"bash", "jq", "python3"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("skipping offline shell tests: required tool %q not found in PATH", tool)
		}
		if tool == "bash" {
			bashPath = path
		}
	}

	scripts := []string{
		"syncthing-append-only-test.sh",
		"check-legacy-push-test.sh",
	}
	for _, script := range scripts {
		script := script
		t.Run(script, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()

			cmd := exec.CommandContext(ctx, bashPath, filepath.Join(".", script))
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed: %v\n%s", script, err, output)
			}
		})
	}
}
