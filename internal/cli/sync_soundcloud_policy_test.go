package cli

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A separate process gives scdl's cached runtime detection its own fake binary.
func TestSoundCloudSyncCLIHelper(t *testing.T) {
	if os.Getenv("UDL_TEST_SC_HELPER") != "1" {
		return
	}
	app := &AppContext{IO: IOStreams{In: strings.NewReader(""), Out: os.Stdout, ErrOut: os.Stderr}}
	root := newRootCommand(app)
	args := []string{"--config", os.Getenv("UDL_TEST_SC_CONFIG"), "--no-input", "sync"}
	if os.Getenv("UDL_TEST_SC_NO_PREFLIGHT") == "1" {
		args = append(args, "--no-preflight")
	}
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

const policyFakeSCDL = `#!/bin/sh
if [ "$1" = --version ]; then echo 3.0.4; exit 0; fi
if [ "$1" = -h ]; then echo --yt-dlp-args; exit 0; fi
dir=$PWD
archive=$UDL_TEST_SC_ARCHIVE
while [ "$#" -gt 0 ]; do
 case "$1" in
  -l) url=$2; shift;;
  --sync) state=$2; shift;;
  --path) dir=$2; shift;;
  --yt-dlp-args) yargs=$2; shift;;
 esac
 shift
done
case "$yargs" in
 *--download-archive\ *) archive=${yargs#*--download-archive }; archive=${archive%% *};;
esac
if [ "$UDL_TEST_SC_FAIL" = 1 ]; then
 printf 'failed audio' > "$dir/vanished.m4a"
 printf 'partial' > "$dir/vanished.m4a.part"
 exit 1
fi
if [ "$UDL_TEST_SC_LONG_ONLY" = 1 ]; then
 case "$yargs" in *--playlist-items*) exit 92;; esac
 case "$yargs" in *'duration<=?1200'*) ;; *) exit 93;; esac
 [ "$state" = "$UDL_TEST_SC_STATE" ] || exit 94
 case "$dir" in */.udl-stage-*) ;; *) exit 97;; esac
 case "$yargs" in *after_move:*) ;; *) exit 98;; esac
 while read -r provider id file; do
  if [ "$id" = 101 ]; then rm -f "$file" || exit 95; fi
 done < "$state"
 sed '/^soundcloud 101 /d' "$state" > "$state.tmp" && mv "$state.tmp" "$state" || exit 96
 echo '[download] Extended Mix does not pass filter (duration<=?1200), skipping ..'
 exit 0
fi
if [ "$UDL_TEST_SC_FAIL" = partial ]; then
 printf 'partial audio' > "$dir/incomplete.m4a"
 printf 'partial' > "$dir/incomplete.m4a.part"
 printf 'soundcloud 303 %s/incomplete.m4a\n' "$dir" >> "$state"
 printf 'soundcloud 303\n' >> "$archive"
 exit 1
fi
# Model scdl 3.0.4: remove sync files not visited remotely, truncate the state,
# and leave previously recorded yt-dlp archive IDs in place.
if [ "$UDL_TEST_SC_GRACEFUL" != 1 ] && [ -f "$state" ]; then
 while read -r provider id file; do
  if [ "$id" = 101 ]; then rm -f "$file"; fi
 done < "$state"
fi
if [ "$UDL_TEST_SC_GRACEFUL" != 1 ]; then : > "$state"; fi
case "$url" in
 */301) ids=301;;
 */302) ids=302;;
 *)
  case "$yargs" in
   *--playlist-items*) items=${yargs#*--playlist-items }; items=${items%% *};
     case "$items" in 2,1) ids='302 301';; *) ids='301 302';; esac;;
   *) ids='301 302';;
  esac;;
esac
for id in $ids; do
 echo "$id" >> "$UDL_TEST_SC_LOG"
 file="$dir/$id.m4a"
 state_file="$file"
 if [ "$UDL_TEST_SC_NESTED" = 1 ]; then
  mkdir -p "$dir/Playlist/Artist"
  file="$dir/Playlist/Artist/$id.m4a"
  state_file="$dir/Playlist/Artist/$id.aac"
  printf 'thumbnail' > "$dir/Playlist/Artist/$id.jpg"
  printf 'partial' > "$file.part"
 fi
 printf 'new audio %s\n' "$id" > "$file"
 if [ "$UDL_TEST_SC_GRACEFUL" != 1 ]; then
  printf 'soundcloud %s %s\n' "$id" "$state_file" >> "$state"
 fi
 printf '"%s"\t"%s"\n' "$id" "$file" >> "$dir/.udl-scdl-completed"
 printf 'soundcloud %s\n' "$id" >> "$archive"
 if [ "$UDL_TEST_SC_GRACEFUL" = 1 ]; then
  echo 'ExistingVideoReached: stopping due to --break-on-existing' >&2
  exit 1
 fi
done
`

const resolvedPathSCDL = `#!/usr/bin/env python3
import json
import pathlib
import shlex
import sys

if sys.argv[1:] == ["--version"]:
    print("3.0.9")
    raise SystemExit(0)
if sys.argv[1:] == ["-h"]:
    print("--yt-dlp-args")
    raise SystemExit(0)

args = sys.argv[1:]
resolved = pathlib.Path(args[args.index("--path") + 1]).resolve()
state = pathlib.Path(args[args.index("--sync") + 1])
words = shlex.split(args[args.index("--yt-dlp-args") + 1])
archive = pathlib.Path(words[words.index("--download-archive") + 1])
template, report = words[words.index("--print-to-file") + 1:][:2]
if not template.startswith("after_move:"):
    raise SystemExit("expected an after_move completion template")
completed = pathlib.Path(report)

track_id = "301"
audio = resolved / (track_id + ".m4a")
audio.write_text("resolved audio " + track_id + "\n")
with state.open("a") as stream:
    stream.write("soundcloud %s %s\n" % (track_id, audio))
with archive.open("a") as stream:
    stream.write("soundcloud %s\n" % track_id)
with completed.open("a") as stream:
    stream.write(json.dumps(track_id) + "\t" + json.dumps(str(audio)) + "\n")
`

type policyFixture struct {
	target, state, archive, log, config string
	stateBefore, archiveBefore          []byte
}

func newPolicyFixture(t *testing.T, appendOnly bool, order string) policyFixture {
	t.Helper()
	root := t.TempDir()
	f := policyFixture{target: filepath.Join(root, "target"), state: filepath.Join(root, "state", "source.scdl"), archive: filepath.Join(root, "state", "sample.archive.txt"), log: filepath.Join(root, "execution.log"), config: filepath.Join(root, "config.yaml")}
	for _, dir := range []string{f.target, filepath.Dir(f.state), filepath.Join(root, "bin")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if appendOnly {
		alias := filepath.Join(root, "target-alias")
		if err := os.Symlink(f.target, alias); err != nil {
			t.Fatal(err)
		}
		f.target = alias
	}
	old := filepath.Join(f.target, "vanished.m4a")
	if err := os.WriteFile(old, []byte("original vanished audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.stateBefore = []byte("soundcloud 101 " + old + "\n")
	f.archiveBefore = []byte("soundcloud 101\n")
	if appendOnly {
		f.stateBefore = []byte("# preserve spacing and blank lines\r\n\r\nsoundcloud 101 " + old + "\r\n")
		f.archiveBefore = []byte("soundcloud 101\r\n\r\n")
		// Changed metadata and missing local files must not schedule known IDs.
		f.stateBefore = append(f.stateBefore, []byte("soundcloud\t102\tchanged.m4a\nsoundcloud 103 missing.m4a\n")...)
		f.archiveBefore = append(f.archiveBefore, []byte("soundcloud 103\nsoundcloud 104\n")...)
		if err := os.WriteFile(filepath.Join(f.target, "changed.m4a"), []byte("original changed audio"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for path, data := range map[string][]byte{f.state: f.stateBefore, f.archive: f.archiveBefore} {
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(root, "bin", "scdl")
	if err := os.WriteFile(bin, []byte(policyFakeSCDL), 0o755); err != nil {
		t.Fatal(err)
	}
	remote := "301\tNewer\thttps://soundcloud.com/example/301\n302\tOlder\thttps://soundcloud.com/example/302\n"
	if appendOnly {
		remote = "102\tChanged title\thttps://soundcloud.com/example/102\n" + remote + "103\tMissing\thttps://soundcloud.com/example/103\n104\tArchive only\thttps://soundcloud.com/example/104\n"
	}
	fakeYTDLP := "#!/bin/sh\ncat <<'TRACKS'\n" + remote + "TRACKS\n"
	if err := os.WriteFile(filepath.Join(root, "bin", "yt-dlp"), []byte(fakeYTDLP), 0o755); err != nil {
		t.Fatal(err)
	}
	yaml := fmt.Sprintf(`version: 1
defaults:
  state_dir: %q
  archive_file: archive.txt
  threads: 1
  continue_on_error: false
  command_timeout_seconds: 30
sources:
  - id: sample
    type: soundcloud
    enabled: true
    target_dir: %q
    url: https://soundcloud.com/example
    state_file: source.scdl
    sync:
      append_only: %t
      download_order: %q
    adapter:
      kind: scdl
`, filepath.Dir(f.state), f.target, appendOnly, order)
	if err := os.WriteFile(f.config, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("UDL_TEST_SC_HELPER", "1")
	t.Setenv("UDL_TEST_SC_CONFIG", f.config)
	t.Setenv("UDL_TEST_SC_LOG", f.log)
	t.Setenv("UDL_TEST_SC_ARCHIVE", f.archive)
	t.Setenv("UDL_SCDL_BIN", bin)
	t.Setenv("SCDL_CLIENT_ID", "test-client-id")
	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	return f
}

func runPolicySync(t *testing.T) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("non-interactive sync failed: %v\n%s", err, output)
	}
	return string(output)
}

func policyRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestSyncSoundCloudAppendOnlyPreservesExistingBytes(t *testing.T) {
	f := newPolicyFixture(t, true, "oldest_first")
	out := runPolicySync(t)
	t.Log(out)
	if got := policyRead(t, filepath.Join(f.target, "vanished.m4a")); string(got) != "original vanished audio" {
		t.Fatalf("vanished track changed: %q", got)
	}
	if got := policyRead(t, filepath.Join(f.target, "changed.m4a")); string(got) != "original changed audio" {
		t.Fatalf("existing track changed: %q", got)
	}
	publishedTarget, err := filepath.EvalSymlinks(f.target)
	if err != nil {
		t.Fatal(err)
	}
	if got := policyRead(t, f.state); !bytes.Equal(got, append(append([]byte{}, f.stateBefore...), []byte("soundcloud 302 "+filepath.Join(publishedTarget, "302.m4a")+"\nsoundcloud 301 "+filepath.Join(publishedTarget, "301.m4a")+"\n")...)) {
		t.Fatalf("state was rewritten: %q", got)
	}
	if got := policyRead(t, f.archive); !bytes.Equal(got, append(append([]byte{}, f.archiveBefore...), []byte("soundcloud 302\nsoundcloud 301\n")...)) {
		t.Fatalf("archive was rewritten: %q", got)
	}
	if got := string(policyRead(t, f.log)); got != "302\n301\n" {
		t.Fatalf("wrong order or known IDs downloaded: %q", got)
	}
	for _, id := range []string{"301", "302"} {
		if got := string(policyRead(t, filepath.Join(f.target, id+".m4a"))); got != "new audio "+id+"\n" {
			t.Fatalf("new track not added: %q", got)
		}
	}
	// A subsequent run must not invoke scdl or append duplicate state/archive lines.
	state, archive := policyRead(t, f.state), policyRead(t, f.archive)
	runPolicySync(t)
	if !bytes.Equal(state, policyRead(t, f.state)) || !bytes.Equal(archive, policyRead(t, f.archive)) {
		t.Fatal("second run changed existing state/archive")
	}
	if string(policyRead(t, f.log)) != "302\n301\n" {
		t.Fatal("second run re-downloaded known tracks")
	}
	stages, err := filepath.Glob(filepath.Join(f.target, ".udl-stage-*"))
	if err != nil || len(stages) != 0 {
		t.Fatalf("staging files remain: %v %v", stages, err)
	}
}

func TestSyncSoundCloudDefaultStillRemovesVanishedTracks(t *testing.T) {
	f := newPolicyFixture(t, false, "")
	runPolicySync(t)
	if _, err := os.Stat(filepath.Join(f.target, "vanished.m4a")); !os.IsNotExist(err) {
		t.Fatalf("default sync did not remove vanished file: %v", err)
	}
	if bytes.Contains(policyRead(t, f.state), []byte("soundcloud 101")) {
		t.Fatal("default sync retained vanished state")
	}
	if !bytes.HasPrefix(policyRead(t, f.archive), f.archiveBefore) {
		t.Fatal("archive entries changed")
	}
}

func TestSyncSoundCloudLongTrackKeepsFullReconciliation(t *testing.T) {
	f := newPolicyFixture(t, false, "")
	ytDLP := filepath.Join(filepath.Dir(os.Getenv("UDL_SCDL_BIN")), "yt-dlp")
	script := `#!/bin/sh
if [ "$1" = --ignore-config ]; then
 printf '301\t1201\tExtended Mix\n'
else
 printf '301\tExtended Mix\thttps://soundcloud.com/example/301\n303\tExisting\thttps://soundcloud.com/example/303\n'
fi
`
	existing := filepath.Join(f.target, "Existing.m4a")
	existingRow := "soundcloud 303 " + existing + "\n"
	for path, content := range map[string]string{
		ytDLP: script, existing: "original audio",
		f.state:  string(f.stateBefore) + existingRow,
		f.config: strings.Replace(string(policyRead(t, f.config)), "sync:\n", "sync:\n      break_on_existing: false\n", 1),
	} {
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("UDL_TEST_SC_LONG_ONLY", "1")
	state, err := filepath.EvalSymlinks(f.state)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("UDL_TEST_SC_STATE", state)
	for run := 1; run <= 2; run++ {
		if output := runPolicySync(t); !strings.Contains(output, "Skipped 1 SoundCloud track(s) over 20 minutes") ||
			!strings.Contains(output, "[sample] completed") {
			t.Fatalf("run %d: expected reconciliation and a skip summary:\n%s", run, output)
		}
		for _, name := range []string{"vanished.m4a", "301.m4a"} {
			if _, err := os.Stat(filepath.Join(f.target, name)); !os.IsNotExist(err) {
				t.Fatalf("run %d: unexpected %s: %v", run, name, err)
			}
		}
		if string(policyRead(t, existing)) != "original audio" || string(policyRead(t, f.state)) != existingRow ||
			!bytes.Equal(policyRead(t, f.archive), f.archiveBefore) {
			t.Fatalf("run %d: expected only the vanished file and its state entry to be removed", run)
		}
		assertPolicyStageClean(t, f.target)
	}
}

func TestSyncSoundCloudConfiguredOrderNonInteractive(t *testing.T) {
	f := newPolicyFixture(t, false, "oldest_first")
	runPolicySync(t)
	if got := string(policyRead(t, f.log)); got != "302\n301\n" {
		t.Fatalf("configured order ignored: %q", got)
	}
}

func TestSyncSoundCloudAppendOnlyFailurePreservesExistingBytes(t *testing.T) {
	f := newPolicyFixture(t, true, "oldest_first")
	t.Setenv("UDL_TEST_SC_FAIL", "1")
	cmd := exec.Command(os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
	if output, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("failed download reported success: %s", output)
	}
	if string(policyRead(t, filepath.Join(f.target, "vanished.m4a"))) != "original vanished audio" {
		t.Fatal("failure overwrote existing file")
	}
	if _, err := os.Stat(filepath.Join(f.target, "vanished.m4a.part")); !os.IsNotExist(err) {
		t.Fatalf("partial download escaped staging: %v", err)
	}
	if !bytes.Equal(policyRead(t, f.state), f.stateBefore) || !bytes.Equal(policyRead(t, f.archive), f.archiveBefore) {
		t.Fatal("failure changed original state/archive")
	}
	stages, err := filepath.Glob(filepath.Join(f.target, ".udl-stage-*"))
	if err != nil || len(stages) != 0 {
		t.Fatalf("failed staging remains: %v %v", stages, err)
	}
}

func TestValidateCLIRejectsUnsafeAppendOnlyExtraArgs(t *testing.T) {
	f := newPolicyFixture(t, true, "oldest_first")
	payload := string(policyRead(t, f.config))
	payload = strings.Replace(payload, "kind: scdl", "kind: scdl\n      extra_args: [--overwrite]", 1)
	if err := os.WriteFile(f.config, []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}
	out, errOut := &bytes.Buffer{}, &bytes.Buffer{}
	app := &AppContext{IO: IOStreams{In: strings.NewReader(""), Out: out, ErrOut: errOut}}
	root := newRootCommand(app)
	root.SetArgs([]string{"--config", f.config, "validate"})
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "sync.append_only cannot safely use adapter.extra_args") || strings.Contains(out.String(), "Config is valid") {
		t.Fatalf("unsafe config accepted: %v %s %s", err, out, errOut)
	}
}

func assertPolicyStageClean(t *testing.T, target string) {
	t.Helper()
	stages, err := filepath.Glob(filepath.Join(target, ".udl-stage-*"))
	if err != nil || len(stages) > 0 {
		t.Fatalf("unexpected staging directories: %v, %v", stages, err)
	}
}

func TestSyncSoundCloudStagedOrdinaryPublish(t *testing.T) {
	for _, mode := range []string{"preflight", "no preflight", "graceful break"} {
		t.Run(mode, func(t *testing.T) {
			f := newPolicyFixture(t, false, "")
			t.Setenv("UDL_TEST_SC_NESTED", "1")
			switch mode {
			case "no preflight":
				t.Setenv("UDL_TEST_SC_NO_PREFLIGHT", "1")
			case "graceful break":
				t.Setenv("UDL_TEST_SC_GRACEFUL", "1")
			}
			runPolicySync(t)
			realTarget, err := filepath.EvalSymlinks(f.target)
			if err != nil {
				t.Fatal(err)
			}
			final := filepath.Join(realTarget, "Playlist", "Artist", "301.m4a")
			if got := policyRead(t, final); string(got) != "new audio 301\n" {
				t.Fatalf("unexpected final media: %q", got)
			}
			if got := policyRead(t, filepath.Join(filepath.Dir(final), "301.jpg")); string(got) != "thumbnail" {
				t.Fatalf("missing sidecar: %q", got)
			}
			if _, err := os.Stat(final + ".part"); !os.IsNotExist(err) {
				t.Fatalf("temporary file appeared in target: %v", err)
			}
			state := string(policyRead(t, f.state))
			if !strings.Contains(state, "soundcloud 301 "+final+"\n") || strings.Contains(state, ".udl-stage-") {
				t.Fatalf("sync state does not record final file: %q", state)
			}
			if !bytes.Contains(policyRead(t, f.archive), []byte("soundcloud 301\n")) {
				t.Fatal("published track absent from archive")
			}
			assertPolicyStageClean(t, f.target)
		})
	}
}

func TestSyncSoundCloudStagedPublishResolvesScdlPath(t *testing.T) {
	f := newPolicyFixture(t, false, "")
	root := filepath.Dir(f.target)
	// Exercise two explicit symlinks even when the OS temp path has none.
	parentAlias := filepath.Join(root, "parent-alias")
	if err := os.Symlink(".", parentAlias); err != nil {
		t.Fatal(err)
	}
	targetAlias := filepath.Join(parentAlias, "library-alias")
	if err := os.Symlink(filepath.Base(f.target), targetAlias); err != nil {
		t.Fatal(err)
	}
	config := string(policyRead(t, f.config))
	config = strings.Replace(config, fmt.Sprintf("target_dir: %q", f.target), fmt.Sprintf("target_dir: %q", targetAlias), 1)
	if err := os.WriteFile(f.config, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("UDL_SCDL_BIN"), []byte(resolvedPathSCDL), 0o755); err != nil {
		t.Fatal(err)
	}

	out := runPolicySync(t)
	if strings.Contains(out, "invalid completed scdl path") || strings.Contains(out, "outside") {
		t.Fatalf("resolved completion path was rejected:\n%s", out)
	}
	realTarget, err := filepath.EvalSymlinks(f.target)
	if err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(realTarget, "301.m4a")
	if got := string(policyRead(t, final)); got != "resolved audio 301\n" {
		t.Fatalf("unexpected published audio: %q", got)
	}
	if got := string(policyRead(t, f.state)); got != string(f.stateBefore)+"soundcloud 301 "+final+"\n" {
		t.Fatalf("state does not record resolved final path: %q", got)
	}
	assertPolicyStageClean(t, realTarget)
}

func TestSyncSoundCloudStagedOrdinaryFailureDiscardsNewRecords(t *testing.T) {
	f := newPolicyFixture(t, false, "")
	t.Setenv("UDL_TEST_SC_FAIL", "partial")
	cmd := exec.Command(os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
	if output, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("failed download reported success: %s", output)
	}
	for _, name := range []string{"incomplete.m4a", "incomplete.m4a.part"} {
		if _, err := os.Stat(filepath.Join(f.target, name)); !os.IsNotExist(err) {
			t.Fatalf("incomplete download escaped staging: %v", err)
		}
	}
	if !bytes.Equal(policyRead(t, f.state), f.stateBefore) || !bytes.Equal(policyRead(t, f.archive), f.archiveBefore) {
		t.Fatal("failed download was recorded")
	}
	assertPolicyStageClean(t, f.target)
}

func TestSyncSoundCloudStagedClashes(t *testing.T) {
	for _, appendOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("append-only=%t", appendOnly), func(t *testing.T) {
			f := newPolicyFixture(t, appendOnly, "")
			final := filepath.Join(f.target, "301.m4a")
			if err := os.WriteFile(final, []byte("pre-existing audio"), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
			output, err := cmd.CombinedOutput()
			if (err != nil) != appendOnly || !bytes.Contains(output, []byte("301.m4a")) ||
				!bytes.Contains(output, []byte("without overwriting")) {
				t.Fatalf("unexpected clash result: %v\n%s", err, output)
			}
			if got := policyRead(t, final); string(got) != "pre-existing audio" {
				t.Fatalf("collision was overwritten: %q", got)
			}
			if bytes.Contains(policyRead(t, f.state), []byte("soundcloud 301 ")) {
				t.Fatal("clashing track was written to state")
			}
			if hasID := bytes.Contains(policyRead(t, f.archive), []byte("soundcloud 301\n")); hasID != appendOnly {
				t.Fatalf("unexpected archive for clashing track: %s", policyRead(t, f.archive))
			}
			assertPolicyStageClean(t, f.target)
		})
	}
}

func TestSyncSoundCloudAppendOnlyRespectsLegacyLock(t *testing.T) {
	f := newPolicyFixture(t, true, "")
	legacyLock := f.state + ".append.lock"
	if err := os.WriteFile(legacyLock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
	output, err := cmd.CombinedOutput()
	if err == nil || !bytes.Contains(output, []byte(legacyLock)) {
		t.Fatalf("expected legacy lock failure: %v\n%s", err, output)
	}
	policyRead(t, legacyLock)
	if !bytes.Equal(policyRead(t, f.state), f.stateBefore) || !bytes.Equal(policyRead(t, f.archive), f.archiveBefore) {
		t.Fatal("locked run changed state or archive")
	}
	assertPolicyStageClean(t, f.target)
}
