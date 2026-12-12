package engine

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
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
runpy.run_path(bootstrap)["install"](token, "yt-dlp", proof)
opts = Downloader({"match_filter": lambda info, **kwargs: "too long"}).params
assert opts["username"] == "oauth" and opts["password"] == token
assert opts["match_filter"]({"id": "301"}) == "too long"
try:
    opts["match_filter"]({"id": "302"})
except RuntimeError as err:
    assert "track order changed" in str(err)
else:
    raise AssertionError("an unselected track passed the download filter")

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
