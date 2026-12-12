package engine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jaa/update-downloads/internal/auth"
	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/output"
)

func TestSoundCloudPrivateOAuthTransport(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	// Stub the clients below their guarded request entry points. No socket
	// opens, even if a product code change removes an important check.
	const fixture = `
import os
import pathlib
import runpy
import sys
import types
import urllib.error
import urllib.request

token = "fixture-secret"
api = "https://api-v2.soundcloud.com/me"
oauth = {"Authorization": "OAuth " + token}

def module(name, **objects):
    result = types.ModuleType(name)
    result.__dict__.update(objects)
    sys.modules[name] = result
    return result

class Downloader:
    def __init__(self, params):
        self.params = params
    def in_download_archive(self, info):
        return False

class Extractor:
    accepted = True
    def _verify_oauth_token(self, value):
        if self.accepted:
            self.report_login()
    def report_login(self):
        pass

class RedirectHandler(urllib.request.HTTPRedirectHandler):
    pass

class CurlSession:
    def request(self, method, url, **kwargs):
        return kwargs

class RequestsSession:
    def send(self, request, **kwargs):
        return request.headers, kwargs

module("yt_dlp", YoutubeDL=Downloader)
module("yt_dlp.extractor")
module("yt_dlp.extractor.soundcloud", SoundcloudBaseIE=Extractor)
module("yt_dlp.utils", DownloadError=RuntimeError)
module("yt_dlp.networking")
module("yt_dlp.networking._urllib", RedirectHandler=RedirectHandler)
module("curl_cffi")
module("curl_cffi.requests", Session=CurlSession)
module("requests", Session=RequestsSession)
urllib.request.OpenerDirector.open = lambda self, request, *args, **kwargs: request

bootstrap, proof = sys.argv[1:]
pathlib.Path(proof).with_name("selection").write_text("301")
mismatch = pathlib.Path(proof).with_name("mismatch")
runpy.run_path(bootstrap)["install"](token, "yt-dlp", proof, mismatch)
opts = Downloader({"match_filter": lambda info, **kwargs: "too long"}).params
assert opts["username"] == "oauth" and opts["password"] == token
assert opts["match_filter"]({"id": "301"}) == "too long"
assert not mismatch.exists()
try:
    opts["match_filter"]({"id": "302"})
except RuntimeError as err:
    assert "track order changed" in str(err)
else:
    raise AssertionError("an unselected track passed the download filter")
assert mismatch.is_file()

sc = Extractor()
sc._verify_oauth_token(token)
assert pathlib.Path(proof).is_file()
sc.accepted = False
sc._verify_oauth_token(token)
assert not pathlib.Path(proof).exists()
try:
    sc._verify_oauth_token("different-token")
except ValueError:
    pass
else:
    raise AssertionError("an alternate sign-in identity reached the extractor")

opener = urllib.request.OpenerDirector()
for target in ("https://untrusted.invalid", "https://api-v2.soundcloud.com.untrusted.invalid",
               "https://api-v2.soundcloud.com@untrusted.invalid", "http://api-v2.soundcloud.com/me"):
    assert not opener.open(urllib.request.Request(target, headers=oauth)).headers
    assert not CurlSession().request("GET", target, headers=oauth)["headers"]
    request = types.SimpleNamespace(url=target, body=None, headers=oauth.copy())
    assert not RequestsSession().send(request)[0]
    try:
        opener.open(urllib.request.Request(target, data=token.encode()))
    except ValueError:
        pass
    else:
        raise AssertionError("an untrusted host received an OAuth body")

    for handler in (RedirectHandler(), urllib.request.HTTPRedirectHandler()):
        for request in (urllib.request.Request(api, headers=oauth), urllib.request.Request(api, data=token.encode())):
            try:
                handler.redirect_request(request, None, 307, "redirect", {}, target)
            except urllib.error.HTTPError:
                pass
            else:
                raise AssertionError("a credentialed redirect was followed")

assert opener.open(urllib.request.Request(api, headers=oauth)).headers == oauth
assert CurlSession().request("GET", api, headers=oauth, allow_redirects=True)["allow_redirects"] is False
assert CurlSession().request("POST", api, data=token.encode())["allow_redirects"] is False
assert RequestsSession().send(types.SimpleNamespace(url=api, body=None, headers=oauth.copy()), allow_redirects=True)[1]["allow_redirects"] is False
`
	dir := t.TempDir()
	path := filepath.Join(dir, "bootstrap.py")
	if err := os.WriteFile(path, soundCloudSignInBootstrap, 0o600); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command(python, "-I", "-S", "-c", fixture, path, filepath.Join(dir, "proof")).CombinedOutput()
	if err != nil {
		t.Fatalf("private OAuth transport fixture: %v\n%s", err, output)
	}
}

func writeSoundCloudPythonFixture(t *testing.T, dir string) {
	t.Helper()
	for path, content := range map[string]string{
		"yt_dlp/__init__.py": `
class YoutubeDL:
    def __init__(self, params):
        self.params = params
    def in_download_archive(self, info):
        return info["id"] in self.params.get("archive", ())
`,
		"yt_dlp/extractor/__init__.py": "",
		"yt_dlp/extractor/soundcloud.py": `
class SoundcloudBaseIE:
    def _verify_oauth_token(self, value):
        assert value == "fixture-only-oauth"
        self.report_login()
    def report_login(self):
        pass
`,
		"yt_dlp/networking/__init__.py": "",
		"yt_dlp/networking/_urllib.py":  "from urllib.request import HTTPRedirectHandler as RedirectHandler\n",
		"yt_dlp/utils.py":               "class DownloadError(Exception): pass\n",
		"scdl/__init__.py":              "",
		"scdl/scdl.py": `
def _get_config(path):
    from configparser import ConfigParser
    config = ConfigParser()
    config["scdl"] = {}
    return config
`,
	} {
		stageTestWrite(t, filepath.Join(dir, path), content)
	}
}

func TestSoundCloudSelectionMismatchFailsEvenWhenSCDLExitsZero(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	executable, err := exec.Command(python, "-I", "-S", "-c", "import sys; print(sys.executable)").Output()
	if err != nil {
		t.Fatal(err)
	}
	python = strings.TrimSpace(string(executable))
	for _, mode := range []string{"mismatch", "archived mismatch", "interrupted mismatch", "duration skip"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			writeSoundCloudPythonFixture(t, root)
			t.Setenv("PYTHONPATH", root)
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("FIXTURE_SELECTION_MODE", mode)
			const fixture = `
import json
import os
import pathlib
import sys
from scdl.scdl import _get_config
from yt_dlp import YoutubeDL
from yt_dlp.extractor.soundcloud import SoundcloudBaseIE
from yt_dlp.utils import DownloadError

SoundcloudBaseIE()._verify_oauth_token(_get_config(None)["scdl"]["auth_token"])
stage = pathlib.Path(sys.argv[-1])
mode = os.environ["FIXTURE_SELECTION_MODE"]
downloader = YoutubeDL({"match_filter": lambda info, **kwargs: "too long",
                        "archive": {"302"} if mode == "archived mismatch" else set()})
opts = downloader.params
if mode == "duration skip":
    assert opts["match_filter"]({"id": "301"}) == "too long"
else:
    audio = stage / "selected.mp3"
    audio.write_text("unpublished audio")
    (stage / ".udl-scdl-completed").write_text(json.dumps("301") + "\t" + json.dumps(str(audio)) + "\n")
    try:
        entry = {"id": "302", "ie_key": "Soundcloud"}
        if not downloader.in_download_archive(entry):
            opts["match_filter"](entry)
    except DownloadError:
        pass
    # scdl can exit successfully both after an archive skip and after an error.
`
			if err := os.WriteFile(filepath.Join(root, "fakebin"), []byte("#!"+python+"\n"+fixture), 0o700); err != nil {
				t.Fatal(err)
			}
			target, stateDir := syncerTestDirs(t, root, "selection")
			state := filepath.Join(stateDir, "source.scdl")
			archive := filepath.Join(stateDir, "source-archive.txt")
			tempState := filepath.Join(stateDir, "pending.scdl")
			oldAudio := filepath.Join(target, "old.mp3")
			stageTestWrite(t, oldAudio, "old audio")
			stageTestWrite(t, state, "soundcloud 900 old.mp3\n")
			stageTestWrite(t, archive, "soundcloud 900\n")
			if mode != "duration skip" {
				stageTestWrite(t, tempState, "soundcloud 800 pending.mp3\n")
			}

			source := config.Source{ID: "source", Type: config.SourceTypeSoundCloud,
				TargetDir: target, URL: "https://soundcloud.com/example/sets/fixture", StateFile: "source.scdl",
				DownloadArchivePath: archive, Adapter: config.AdapterSpec{Kind: "scdl"}}
			execution := source
			execution.SelectedPlaylistIDs = []int{1}
			cfg := config.Config{Defaults: config.Defaults{StateDir: stateDir}}
			planned := []soundCloudRemoteTrack{{ID: "301"}}
			swap := soundCloudStateSwap{OriginalSyncPath: state, OriginalArchivePath: archive, RemoteTracks: planned}
			if mode != "duration skip" {
				swap.CanRemoveDeparted, swap.TempSyncPath = true, tempState
			}
			resolve := resolveSoundCloudClientIDWithSourceFn
			t.Cleanup(func() { resolveSoundCloudClientIDWithSourceFn = resolve })
			resolveSoundCloudClientIDWithSourceFn = func() (string, auth.CredentialStorageSource, error) {
				t.Fatal("mismatched selection reached membership verification")
				return "", auth.CredentialStorageSourceNone, nil
			}
			opts := SyncOptions{ConfirmSongChanges: func(string, bool) (bool, error) {
				t.Fatal("mismatched selection reached removal confirmation")
				return true, nil
			}}
			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), soundCloudSignInKey{}, soundCloudSignIn{token: "fixture-only-oauth"}))
			defer cancel()
			runner := stageTestRunner(func(ctx context.Context, spec ExecSpec) ExecResult {
				result := NewSubprocessRunner(nil, nil, nil).Run(ctx, spec)
				if result.ExitCode != 0 {
					t.Fatalf("fixture process exit = %d: %v\n%s", result.ExitCode, result.Err, result.StderrTail)
				}
				if mode == "interrupted mismatch" {
					cancel()
				}
				return result
			})
			events := &captureEventEmitter{}
			syncer := NewSyncer(nil, runner, events)
			outcome := syncer.runSoundCloudSCDL(ctx, cfg, source, fakeAdapter{}, execution, nil, planned, swap, DownloadOrderNewestFirst, opts)
			if mode == "duration skip" {
				if outcome.Succeeded != 1 || outcome.Failed != 0 {
					t.Fatalf("duration skip failed: %+v, %+v", outcome, events.events)
				}
			} else if outcome.Succeeded != 0 || outcome.Failed != 1 || outcome.Interrupted != (mode == "interrupted mismatch") ||
				!stageTestEvent(events.events, output.LevelError, "track order changed") {
				t.Fatalf("mismatch did not fail the source: %+v, %+v", outcome, events.events)
			}
			stageTestAbsent(t, filepath.Join(target, "selected.mp3"))
			stageTestAbsent(t, tempState)
			assertNoDownloadStages(t, target)
			if stageTestRead(t, oldAudio) != "old audio" || stageTestRead(t, state) != "soundcloud 900 old.mp3\n" ||
				stageTestRead(t, archive) != "soundcloud 900\n" {
				t.Fatal("published, removed, or committed data despite a skipped download")
			}
		})
	}
}

func TestSoundCloudSignedLookupWithYTDLPEntryPoints(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	root := t.TempDir()
	venv := filepath.Join(root, "venv")
	if output, err := exec.Command(python, "-I", "-m", "venv", "--without-pip", venv).CombinedOutput(); err != nil {
		t.Fatalf("create fixture Python environment: %v\n%s", err, output)
	}
	python = filepath.Join(venv, "bin", "python")
	t.Setenv("PYTHONPATH", "")
	if output, err := exec.Command(python, "-c", `import importlib.util; assert importlib.util.find_spec("yt_dlp") is None`).CombinedOutput(); err != nil {
		t.Fatalf("yt-dlp must be absent outside the fixture: %v\n%s", err, output)
	}

	packages := filepath.Join(root, "packages")
	writeSoundCloudPythonFixture(t, packages)
	const entry = `
from yt_dlp import YoutubeDL
from yt_dlp.extractor.soundcloud import SoundcloudBaseIE
opts = YoutubeDL({}).params
assert opts["username"] == "oauth"
SoundcloudBaseIE()._verify_oauth_token(opts["password"])
print("udl-track\t301")
`
	stageTestWrite(t, filepath.Join(packages, "__main__.py"), entry)
	for _, kind := range []string{"installed entry point", "executable zip"} {
		t.Run(kind, func(t *testing.T) {
			bin := t.TempDir()
			launcher := filepath.Join(bin, "yt-dlp")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			if kind == "executable zip" {
				out, err := exec.Command(python, "-m", "zipapp", packages, "-p", python, "-o", launcher).CombinedOutput()
				if err != nil {
					t.Fatalf("create executable yt-dlp zip fixture: %v\n%s", err, out)
				}
			} else {
				t.Setenv("PYTHONPATH", packages)
				if err := os.WriteFile(launcher, []byte(fmt.Sprintf("#!%s\n%s", python, entry)), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			signIn := soundCloudSignIn{token: "fixture-only-oauth"}
			rows, warnings, err := signIn.lookup(context.Background(), "https://soundcloud.com/example/song", "%(id)s")
			if err != nil || warnings || string(rows) != "301\n" {
				t.Fatalf("signed lookup: rows = %q, warnings = %v, error = %v", rows, warnings, err)
			}
		})
	}
}

func TestRecoverRejectedSCDLSelectionDoesNotReplay(t *testing.T) {
	target, stateDir := syncerTestDirs(t, t.TempDir(), "mismatch")
	source := config.Source{ID: "sample", TargetDir: target, StateFile: "sample.scdl", Adapter: config.AdapterSpec{Kind: "scdl"}}
	defaults := config.Defaults{StateDir: stateDir}
	stage, err := openSCDLDownloadStage(source, defaults)
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(stage.dir, "track.mp3")
	stageTestWrite(t, staged, "rejected audio")
	stageTestWrite(t, filepath.Join(stage.dir, SCDLCompletedFile), fmt.Sprintf("%q\t%q\n", "30", staged))
	stageTestWrite(t, filepath.Join(stage.dir, soundCloudSelectionMismatch), "")
	if err := stage.saveArchiveBaseline(); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(stage.dir, scdlPublicationsDir), 0o700); err != nil {
		t.Fatal(err)
	}
	syncer := NewSyncer(nil, noOpRunner{}, nil)
	if err := syncer.recoverDownloadStages(defaults, source, true); err != nil {
		t.Fatal(err)
	}
	assertNoDownloadStages(t, target)
	stageTestAbsent(t, filepath.Join(target, "track.mp3"))
	stageTestAbsent(t, stage.statePath)
	stageTestAbsent(t, stage.archivePath)
}
