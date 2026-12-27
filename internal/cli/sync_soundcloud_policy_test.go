package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type policySoundCloudTransport struct{}

func (policySoundCloudTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if scenario := os.Getenv("UDL_TEST_SC_SIGNED"); scenario != "" {
		return signedPolicyResponse(req, scenario)
	}
	wantResource := os.Getenv("UDL_TEST_SC_RESOURCE")
	if req.URL.Host != "api-v2.soundcloud.com" || req.URL.Path != "/resolve" ||
		req.URL.Query().Get("url") != wantResource || req.URL.Query().Get("client_id") != "test-client-id" {
		return nil, fmt.Errorf("unexpected SoundCloud fixture request")
	}
	body := os.Getenv("UDL_TEST_SC_MEMBERSHIP")
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
}

// A separate process gives scdl's cached runtime detection its own fake binary.
func TestSoundCloudSyncCLIHelper(t *testing.T) {
	if os.Getenv("UDL_TEST_SC_HELPER") != "1" {
		return
	}
	http.DefaultTransport = policySoundCloudTransport{}
	app := &AppContext{IO: IOStreams{In: os.Stdin, Out: os.Stdout, ErrOut: os.Stderr}}
	root := newRootCommand(app)
	args := []string{"--config", os.Getenv("UDL_TEST_SC_CONFIG")}
	if os.Getenv("UDL_TEST_INTERACTIVE") != "1" {
		args = append(args, "--no-input")
	}
	if os.Getenv("UDL_TEST_SC_JSON") == "1" {
		args = append(args, "--json")
	}
	args = append(args, "sync", "--progress=never")
	if os.Getenv("UDL_TEST_SC_NO_PREFLIGHT") == "1" {
		args = append(args, "--no-preflight")
	}
	root.SetArgs(args)
	err := root.Execute()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	os.Exit(mapExitCode(err))
}

const policyFakeSCDL = `#!/bin/sh
if [ "$1" = --version ]; then echo 3.0.4; exit 0; fi
if [ "$1" = -h ]; then echo --yt-dlp-args; exit 0; fi
dir=$PWD
if [ -n "$UDL_TEST_SC_ARGV" ]; then printf '%s\n' "$@" >> "$UDL_TEST_SC_ARGV"; fi
while [ "$#" -gt 0 ]; do
 case "$1" in
  -l) url=$2; shift;;
  --sync) state=$2; shift;;
  --path) dir=$2; shift;;
  --yt-dlp-args) yargs=$2; shift;;
 esac
 shift
done
if [ -n "$UDL_TEST_SC_SIGNED" ]; then
 eval 'auth=$(cat <&'"$UDL_SOUNDCLOUD_AUTH_FD"')'
 [ "$auth" = fixture-auth-token ] || exit 91
 if [ "$UDL_TEST_SC_SIGNED" != no-login ]; then
  echo "[soundcloud:user] Logging in" >&2
  : > "$UDL_SOUNDCLOUD_AUTH_PROOF"
 fi
 if [ "$UDL_TEST_SC_SIGNED" = guest ]; then
  echo 'WARNING: Provided authorization token is invalid. Continuing as guest' >&2
 fi
 # Exercise the adapter's redaction with a credential split over two writes.
 if [ -n "$auth" ]; then
  printf 'auth=%s' "${auth%token}"
  printf 'token\n'
 fi
fi
case "$yargs" in
 *--download-archive\ *) archive=${yargs#*--download-archive }; archive=${archive%% *};;
esac
if [ "$UDL_TEST_SC_FAIL" = 1 ]; then
 printf 'failed audio' > "$dir/vanished.m4a"
 printf 'partial' > "$dir/vanished.m4a.part"
 exit 1
fi
if [ -s "$state" ]; then echo 'sync state was not private and empty' >&2; exit 1; fi
if [ "$UDL_TEST_SC_LONG_ONLY" = 1 ]; then
 case "$yargs" in *--playlist-items*) exit 92;; esac
 case "$yargs" in *'duration<=?1200'*) ;; *) exit 93;; esac
 case "$state" in "$dir"/.udl-scdl-state) ;; *) exit 94;; esac
 case "$dir" in */.udl-stage-*) ;; *) exit 97;; esac
 case "$yargs" in *after_move:*) ;; *) exit 98;; esac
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
     case "$items" in
      2,1) ids='302 301';;
      2) if [ "$UDL_TEST_SC_SIGNED" = selected ]; then ids=301; else ids=302; fi;;
      *) ids='301 302';;
     esac;;
   *) ids='301 302';;
  esac;;
esac
for id in $ids; do
 echo "$id" >> "$UDL_TEST_SC_LOG"
 file="$dir/$id.m4a"
 if [ "$UDL_TEST_SC_ARCHIVE_STOP" = no-state ]; then file="$dir/$id"; fi
 if [ "$id" = 302 ] && [ -n "$UDL_TEST_SC_LONG_NAME" ]; then file="$dir/$UDL_TEST_SC_LONG_NAME"; fi
 state_file="$file"
 if [ "$UDL_TEST_SC_NESTED" = 1 ]; then
  mkdir -p "$dir/Playlist/Artist"
  file="$dir/Playlist/Artist/$id.m4a"
  state_file="$dir/Playlist/Artist/$id.aac"
  printf 'thumbnail' > "$dir/Playlist/Artist/$id.jpg"
  printf 'partial' > "$file.part"
 fi
 if [ "$id" != 302 ] || [ "$UDL_TEST_SC_MISSING_FILE" != 1 ]; then
  printf 'new audio %s\n' "$id" > "$file"
 fi
 if [ -n "$UDL_TEST_SC_ARCHIVE_STOP" ]; then
  grep -qx 'soundcloud 101' "$archive" || exit 99
  if [ "$UDL_TEST_SC_ARCHIVE_STOP" = no-state ]; then exit 0; fi
 fi
 if [ "$UDL_TEST_SC_REMUX" = 1 ]; then state_file="${file%.m4a}.aac"; fi
 if [ "$UDL_TEST_SC_GRACEFUL" != 1 ]; then
  printf 'soundcloud %s %s\n' "$id" "$state_file" >> "$state"
 fi
 printf '"%s"\t"%s"\n' "$id" "$file" >> "$dir/.udl-scdl-completed"
 printf 'soundcloud %s\n' "$id" >> "$archive"
 if [ -n "$UDL_TEST_SC_ARCHIVE_STOP" ]; then break; fi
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
	configureCLIHelper(t)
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
	f.stateBefore = []byte("# preserved comment\n  soundcloud 101 vanished.m4a\n")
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
	writePolicyTrackList(t, filepath.Join(root, "bin", "yt-dlp"), remote, "")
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
	t.Setenv("UDL_SCDL_BIN", bin)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "downloader-config"))
	t.Setenv("SCDL_CLIENT_ID", "test-client-id")
	t.Setenv("UDL_TEST_SC_RESOURCE", "https://soundcloud.com/example")
	t.Setenv("UDL_TEST_SC_MEMBERSHIP", `{"kind":"user","likes_count":2}`)
	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	return f
}

func writePolicyTrackList(t *testing.T, bin, rows, stderr string) {
	t.Helper()
	var structured, indexed strings.Builder
	lines := strings.Split(strings.TrimSuffix(rows, "\n"), "\n")
	for i, line := range lines {
		fields := strings.SplitN(line, "\t", 3)
		row, err := json.Marshal(map[string]any{
			"id": fields[0], "title": fields[1], "webpage_url": fields[2], "ie_key": "Soundcloud",
			"playlist_index": i + 1, "playlist_count": len(lines),
		})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&structured, string(row))
		fmt.Fprintf(&indexed, "%d\t%d\t%s\n", i+1, len(lines), line)
	}
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in *' --ignore-config '*) ;; *) echo 'missing --ignore-config' >&2; exit 1;; esac
case "$*" in
 *'%%(.{'*')j'*) cat <<'TRACKS'
%sTRACKS
 ;;
 *'%%(playlist_index)s'*'%%(playlist_count)s'*) cat <<'TRACKS'
%sTRACKS
 ;;
 *) cat <<'TRACKS'
%sTRACKS
 ;;
esac
%s
`, structured.String(), indexed.String(), rows, stderr)
	writeSongFixture(t, bin, script, 0o755)
}

func runPolicySync(t *testing.T) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
	output, err := cmd.CombinedOutput()
	if err != nil && (!strings.Contains(string(output), "sync kept ") || !strings.Contains(string(output), "failed=0")) {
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
	t.Setenv("UDL_TEST_INTERACTIVE", "1")
	out, code := runSongCommand(t, true, "y\n", os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
	if code != 0 || strings.Contains(out, "[y/N]") || strings.Contains(out, "kept_songs=1") {
		t.Fatalf("append-only offered a song change, exit=%d: %s", code, out)
	}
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

func TestSyncSoundCloudRemovalConfirmation(t *testing.T) {
	for _, tc := range songConfirmationCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPolicyFixture(t, false, "")
			if !tc.noInput {
				t.Setenv("UDL_TEST_INTERACTIVE", "1")
			}
			out, code := runSongCommand(t, tc.tty, tc.answer, os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
			tc.check(t, out, code, "vanished.m4a")
			path := filepath.Join(f.target, "vanished.m4a")
			hasState := bytes.Contains(policyRead(t, f.state), []byte("soundcloud 101 "))
			if tc.approve {
				if _, err := os.Stat(path); !os.IsNotExist(err) || hasState {
					t.Fatalf("approved file or state remains: stat=%v state=%v", err, hasState)
				}
			} else if string(policyRead(t, path)) != "original vanished audio" || !bytes.HasPrefix(policyRead(t, f.state), f.stateBefore) || !hasState {
				t.Fatal("declined file or state changed")
			}
			if !bytes.HasPrefix(policyRead(t, f.archive), f.archiveBefore) {
				t.Fatal("archive entries changed")
			}
			if tc.name == "default-no" || tc.approve {
				_, statErr := os.Stat(path)
				t.Logf("CLI CAPTURE BEGIN\nInput: %s\n%sExit code: %d\nSong file present: %t\nState entry present: %t\nCLI CAPTURE END",
					tc.name, strings.ReplaceAll(out, "\r\n", "\n"), code, statErr == nil, hasState)
			}
		})
	}
}

func TestSyncSoundCloudLongTrackKeepsFullReconciliation(t *testing.T) {
	f := newPolicyFixture(t, false, "")
	ytDLP := filepath.Join(filepath.Dir(os.Getenv("UDL_SCDL_BIN")), "yt-dlp")
	writePolicyTrackList(t, ytDLP, "301\tExtended Mix\thttps://soundcloud.com/example/301\n303\tExisting\thttps://soundcloud.com/example/303\n", "")
	listScript := string(policyRead(t, ytDLP))
	writeSongFixture(t, ytDLP, strings.Replace(listScript, "#!/bin/sh\n", "#!/bin/sh\ncase \"$*\" in *duration*) printf '301\\t1201\\tExtended Mix\\n'; exit 0;; esac\n", 1), 0o755)
	existing := filepath.Join(f.target, "Existing.m4a")
	existingRow := "soundcloud 303 " + existing + "\n"
	for path, content := range map[string]string{
		existing: "original audio",
		f.state:  string(f.stateBefore) + existingRow,
		f.config: strings.Replace(string(policyRead(t, f.config)), "sync:\n", "sync:\n      break_on_existing: false\n", 1),
	} {
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("UDL_TEST_SC_LONG_ONLY", "1")
	t.Setenv("UDL_TEST_INTERACTIVE", "1")
	for run := 1; run <= 2; run++ {
		output, code := runSongCommand(t, true, "y\n", os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
		if code != 0 || !strings.Contains(output, "Skipped 1 SoundCloud track(s) over 20 minutes") ||
			!strings.Contains(output, "[sample] completed") {
			t.Fatalf("run %d: expected reconciliation and a skip summary:\n%s", run, output)
		}
		for _, name := range []string{"vanished.m4a", "301.m4a"} {
			if _, err := os.Stat(filepath.Join(f.target, name)); !os.IsNotExist(err) {
				t.Fatalf("run %d: unexpected %s: %v", run, name, err)
			}
		}
		if string(policyRead(t, existing)) != "original audio" || string(policyRead(t, f.state)) != "# preserved comment\n"+existingRow ||
			!bytes.Equal(policyRead(t, f.archive), f.archiveBefore) {
			t.Fatalf("run %d: expected only the vanished file and its state entry to be removed", run)
		}
		assertPolicyStageClean(t, f.target)
	}
}

func TestSyncSoundCloudConfiguredOrderNonInteractive(t *testing.T) {
	f := newPolicyFixture(t, false, "oldest_first")
	out, code := runSongCommand(t, false, "", os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
	if code != 5 {
		t.Fatalf("expected partial success, got %d: %s", code, out)
	}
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

func TestSyncSoundCloudIncompleteEnumerationKeepsFilesWithoutPrompt(t *testing.T) {
	f := newPolicyFixture(t, false, "")
	t.Setenv("UDL_TEST_INTERACTIVE", "1")
	bin := filepath.Join(filepath.Dir(f.config), "bin", "yt-dlp")
	writePolicyTrackList(t, bin, "301\tPartial\thttps://soundcloud.com/example/301\n",
		"echo 'WARNING: track listing could not fetch the next page' >&2")
	out, code := runSongCommand(t, true, "y\n", os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
	if code != 0 || strings.Contains(out, "[y/N]") || !strings.Contains(out, "could not verify the full track list") {
		t.Fatalf("partial enumeration result: exit=%d, output=%s", code, out)
	}
	if !bytes.HasPrefix(policyRead(t, f.state), f.stateBefore) ||
		string(policyRead(t, filepath.Join(f.target, "vanished.m4a"))) != "original vanished audio" {
		t.Fatal("partial enumeration changed the old song or state")
	}
}

func TestSyncSoundCloudSilentListingOmissionKeepsFilesWithoutPrompt(t *testing.T) {
	for _, tc := range []struct {
		name, resource, membership, reason string
	}{
		{"likes count", "https://soundcloud.com/example", `{"kind":"user","likes_count":2}`, "listed 1, SoundCloud reports 2"},
		{"private playlist count", "https://soundcloud.com/example/sets/fixture/s-fixture",
			`{"kind":"playlist","track_count":2,"tracks":[{"id":301},{"id":101}]}`, "listed 1, SoundCloud reports 2"},
		{"playlist IDs", "https://soundcloud.com/example/sets/fixture",
			`{"kind":"playlist","track_count":1,"tracks":[{"id":101}]}`, "listed track IDs differ"},
		{"unavailable membership", "https://soundcloud.com/example", `unavailable`, "invalid SoundCloud resource"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPolicyFixture(t, false, "")
			t.Setenv("UDL_TEST_INTERACTIVE", "1")
			t.Setenv("UDL_TEST_SC_RESOURCE", tc.resource)
			t.Setenv("UDL_TEST_SC_MEMBERSHIP", tc.membership)
			conf := strings.Replace(string(policyRead(t, f.config)), "url: https://soundcloud.com/example", "url: "+tc.resource, 1)
			writeSongFixture(t, f.config, conf, 0o644)
			bin := filepath.Join(filepath.Dir(f.config), "bin", "yt-dlp")
			writePolicyTrackList(t, bin, "301\tNew\thttps://soundcloud.com/example/301\n", "")
			out, code := runSongCommand(t, true, "y\n", os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
			if code != 0 || strings.Contains(out, "[y/N]") || !strings.Contains(out, "could not verify the full track list") ||
				!strings.Contains(out, tc.reason) || !strings.Contains(out, "no removals offered") {
				t.Fatalf("unverified listing: exit=%d, output=%s", code, out)
			}
			if !bytes.HasPrefix(policyRead(t, f.state), f.stateBefore) ||
				string(policyRead(t, filepath.Join(f.target, "vanished.m4a"))) != "original vanished audio" {
				t.Fatal("unverified listing changed the old song or state")
			}
			if got := string(policyRead(t, f.log)); got != "301\n302\n" {
				t.Fatalf("membership verification changed downloads: %q", got)
			}
			if tc.name == "private playlist count" {
				t.Logf("CLI CAPTURE BEGIN\nScenario: yt-dlp listed one track and the SoundCloud playlist reported two\n%sExit code: %d\nCLI CAPTURE END",
					strings.ReplaceAll(out, "\r\n", "\n"), code)
			}
		})
	}
}

func TestSyncSoundCloudArchiveStopPreservesNewAudio(t *testing.T) {
	for _, mode := range []string{"state-written", "no-state"} {
		t.Run(mode, func(t *testing.T) {
			f := newPolicyFixture(t, false, "")
			t.Setenv("UDL_TEST_SC_ARCHIVE_STOP", mode)
			bin := filepath.Join(filepath.Dir(f.config), "bin", "yt-dlp")
			writePolicyTrackList(t, bin, "301\tNew\thttps://soundcloud.com/example/301\n101\tArchived\thttps://soundcloud.com/example/101\n", "")
			out, code := runSongCommand(t, false, "", os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
			stages, err := filepath.Glob(filepath.Join(f.target, ".udl-stage-*"))
			if err != nil {
				t.Fatal(err)
			}
			if mode == "no-state" {
				if code != 5 || len(stages) != 1 || strings.Contains(out, "[sample] completed") ||
					!strings.Contains(out, "kept SoundCloud staging directory") || !strings.Contains(out, filepath.Base(stages[0])) {
					t.Fatalf("stage was not retained and reported: exit=%d, stages=%v, output=%s", code, stages, out)
				}
				if got := string(policyRead(t, filepath.Join(stages[0], "301"))); got != "new audio 301\n" {
					t.Fatalf("unrecorded download was changed: %q", got)
				}
				if !bytes.Equal(policyRead(t, f.state), f.stateBefore) || !bytes.Equal(policyRead(t, f.archive), f.archiveBefore) {
					t.Fatal("unpublished download changed state or archive")
				}
				log := policyRead(t, f.log)
				retryOut, retryCode := runSongCommand(t, false, "", os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
				if retryCode != 5 || !strings.Contains(retryOut, stages[0]) ||
					!strings.Contains(retryOut, "move or delete the retained files") || !bytes.Equal(log, policyRead(t, f.log)) {
					t.Fatalf("retry did not refuse to download: exit=%d, output=%s", retryCode, retryOut)
				}
				if got := string(policyRead(t, filepath.Join(stages[0], "301"))); got != "new audio 301\n" {
					t.Fatalf("retry changed the retained audio: %q", got)
				}
				t.Logf("CLI CAPTURE BEGIN\nScenario: next run found retained SoundCloud audio\n%sExit code: %d\nCLI CAPTURE END", retryOut, retryCode)
				t.Logf("CLI CAPTURE BEGIN\nScenario: scdl left unrecorded audio\n%sExit code: %d\nCLI CAPTURE END", out, code)
				return
			}
			if code != 0 || len(stages) != 0 {
				t.Fatalf("archive stop did not publish and clean up: exit=%d, stages=%v, output=%s", code, stages, out)
			}
			published, err := filepath.EvalSymlinks(filepath.Join(f.target, "301.m4a"))
			if err != nil {
				t.Fatal(err)
			}
			if got := string(policyRead(t, published)); got != "new audio 301\n" {
				t.Fatalf("download was not published: %q", got)
			}
			if !bytes.Contains(policyRead(t, f.state), []byte("soundcloud 301 "+published+"\n")) ||
				!bytes.Contains(policyRead(t, f.archive), []byte("soundcloud 301\n")) {
				t.Fatal("published track was not recorded in state and archive")
			}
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
			if err == nil || !bytes.Contains(output, []byte("301.m4a")) ||
				(appendOnly && !bytes.Contains(output, []byte("without overwriting"))) ||
				(!appendOnly && !bytes.Contains(output, []byte("301 (1).m4a"))) {
				t.Fatalf("unexpected clash result: %v\n%s", err, output)
			}
			if got := policyRead(t, final); string(got) != "pre-existing audio" {
				t.Fatalf("collision was overwritten: %q", got)
			}
			if hasID := bytes.Contains(policyRead(t, f.state), []byte("soundcloud 301 ")); hasID == appendOnly {
				t.Fatal("unexpected state for clashing track")
			}
			if !bytes.Contains(policyRead(t, f.archive), []byte("soundcloud 301\n")) {
				t.Fatalf("unexpected archive for clashing track: %s", policyRead(t, f.archive))
			}
			assertPolicyStageClean(t, f.target)
		})
	}
}

func TestSyncSoundCloudRecordsOnlyPublishedFilesWhenPublicationFails(t *testing.T) {
	for _, missing := range []bool{true, false} {
		name := "later link fails"
		if missing {
			name = "later staged file missing"
		}
		t.Run(name, func(t *testing.T) {
			f := newPolicyFixture(t, false, "")
			if missing {
				t.Setenv("UDL_TEST_SC_MISSING_FILE", "1")
			} else {
				// The initial link collides. Adding a number exceeds NAME_MAX.
				longName := strings.Repeat("x", 251) + ".m4a"
				t.Setenv("UDL_TEST_SC_LONG_NAME", longName)
				writeSongFixture(t, filepath.Join(f.target, longName), "existing audio", 0o600)
			}
			out, code := runSongCommand(t, false, "", os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
			if code != 5 || !strings.Contains(out, "kept SoundCloud staging directory") || !strings.Contains(out, "failed=1") {
				t.Fatalf("publication failure was not reported: exit=%d, output=%s", code, out)
			}
			first := filepath.Join(f.target, "301.m4a")
			state, archive := policyRead(t, f.state), policyRead(t, f.archive)
			if missing {
				if _, err := os.Stat(first); !os.IsNotExist(err) || !bytes.Equal(state, f.stateBefore) || !bytes.Equal(archive, f.archiveBefore) {
					t.Fatalf("first file was published before validating every staged file: stat=%v, state=%q, archive=%q", err, state, archive)
				}
				return
			}
			if got := string(policyRead(t, first)); got != "new audio 301\n" {
				t.Fatalf("first file was not published: %q", got)
			}
			published, err := filepath.EvalSymlinks(first)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(state, append(bytes.Clone(f.stateBefore), []byte("soundcloud 301 "+published+"\n")...)) ||
				!bytes.Equal(archive, append(bytes.Clone(f.archiveBefore), []byte("soundcloud 301\n")...)) {
				t.Fatalf("recorded IDs do not match the successful links: state=%q, archive=%q", state, archive)
			}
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

func TestSyncSoundCloudStagesDownloadsAndPublishesCollisionsSeparately(t *testing.T) {
	f := newPolicyFixture(t, false, "")
	t.Setenv("UDL_TEST_SC_REMUX", "1")
	original := filepath.Join(f.target, "301.m4a")
	writeSongFixture(t, original, "existing audio and tags", 0o644)
	out, code := runSongCommand(t, false, "", os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
	if code != 5 || !strings.Contains(out, "because '301.m4a' already exists") {
		t.Fatalf("collision was not reported, exit=%d:\n%s", code, out)
	}
	if got := string(policyRead(t, original)); got != "existing audio and tags" {
		t.Fatalf("downloader modified the existing track: %q", got)
	}
	sibling := filepath.Join(f.target, "301 (1).m4a")
	if got := string(policyRead(t, sibling)); got != "new audio 301\n" {
		t.Fatalf("new track was not published separately: %q", got)
	}
	state := string(policyRead(t, f.state))
	if !strings.Contains(state, "301 (1).m4a") || strings.Contains(state, ".udl-scdl-") {
		t.Fatalf("state did not record the published path: %q", state)
	}
}
