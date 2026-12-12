package cli

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const policyAuthToken = "fixture-auth-token"

func signedPolicyResponse(req *http.Request, scenario string) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != "api-v2.soundcloud.com" ||
		req.Header.Get("Authorization") != "OAuth "+policyAuthToken ||
		req.URL.Query().Get("client_id") != "test-client-id" {
		panic("unexpected authenticated SoundCloud fixture request")
	}

	status, body := http.StatusOK, ""
	header := make(http.Header)
	switch req.URL.Path {
	case "/me":
		if scenario == "invalid" {
			status = http.StatusUnauthorized
		}
		if scenario == "redirect" {
			status = http.StatusTemporaryRedirect
			header.Set("Location", "https://untrusted.invalid/credential")
		}
		body = `{"kind":"user","id":9}`
	case "/resolve":
		resource := req.URL.Query().Get("url")
		switch resource {
		case "https://soundcloud.com/example":
			body = `{"kind":"user","id":9,"permalink_url":"https://soundcloud.com/example","likes_count":2}`
			if scenario == "wrong-resource" {
				body = strings.Replace(body, "/example", "/someone-else", 1)
			}
		case "https://soundcloud.com/example/sets/fixture/s-test":
			body = `{"kind":"playlist","id":12,"permalink_url":"https://soundcloud.com/example/sets/fixture","track_count":2,"tracks":[{"id":301},{"id":302}]}`
		}
	case "/users/9/likes":
		if req.URL.Query().Get("offset") == "1" {
			body = `{"collection":[{"track":{"kind":"track","id":302}}],"next_href":null}`
			if scenario == "selected" {
				body = strings.Replace(body, "302", "301", 1)
			}
			if scenario == "different-ids" {
				body = strings.Replace(body, "302", "101", 1)
			}
			break
		}
		body = `{"collection":[{"track":{"kind":"track","id":301}}],"next_href":"https://api-v2.soundcloud.com/users/9/likes?offset=1"}`
		switch scenario {
		case "selected":
			body = strings.Replace(body, "301", "302", 1)
		case "incomplete":
			body = `{"collection":[{"track":{"kind":"track","id":301}}],"next_href":null}`
		case "untrusted-page":
			body = strings.Replace(body, "api-v2.soundcloud.com", "untrusted.invalid", 1)
		case "missing-page-metadata":
			body = `{"collection":[{"track":{"kind":"track","id":301}},{"track":{"kind":"track","id":302}}]}`
		}
	}
	if body == "" {
		return nil, fmt.Errorf("unexpected authenticated SoundCloud fixture resource")
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: header}, nil
}

func writeSignedSoundCloudLookup(t *testing.T, path string) {
	t.Helper()
	writeSongFixture(t, path, `#!/bin/sh
printf '%s\n' "$@" >> "$UDL_TEST_SC_ARGV"
case " $* " in *' --ignore-config '*) ;; *) exit 92;; esac
if [ -z "$UDL_SOUNDCLOUD_AUTH_FD" ]; then
 printf '301\tFirst guest track\thttps://soundcloud.com/example/301\n302\tSecond guest track\thttps://soundcloud.com/example/302\n'
 exit 0
fi
eval 'auth=$(cat <&'"$UDL_SOUNDCLOUD_AUTH_FD"')'
[ "$auth" = fixture-auth-token ] || exit 91
if [ "$UDL_TEST_SC_SIGNED" = lookup-guest ]; then
 # A normal-looking log line cannot substitute for extractor proof.
 echo '[soundcloud:user] Logging in' >&2
else
 : > "$UDL_SOUNDCLOUD_AUTH_PROOF"
fi
case " $* " in
 *' --flat-playlist '*)
  ids='301 302'
  if [ "$UDL_TEST_SC_SIGNED" = selected ]; then ids='302 301'; fi
  for id in $ids; do
   printf 'udl-track\t{"id":"%s","title":"Track %s","webpage_url":"https://soundcloud.com/example/%s","ie_key":"Soundcloud"}\n' "$id" "$id" "$id"
  done;;
 *)
  for last do :; done
  printf 'udl-track\t%s\t60\tTrack %s\n' "${last##*/}" "${last##*/}";;
esac
echo "signed lookup debug: $auth" >&2
`, 0o755)
}

func TestSignedInSoundCloudRemovalConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, scenario, warning string
		configToken, playlist   bool
		upToDate, fail          bool
		tty, json, approve      bool
	}{
		{name: "likes with explicit OAuth", scenario: "success", tty: true, approve: true},
		{name: "private playlist with config OAuth", scenario: "success", configToken: true, playlist: true, tty: true, approve: true},
		{name: "up to date", scenario: "success", upToDate: true, tty: true, approve: true},
		{name: "no terminal", scenario: "success"},
		{name: "plain JSON CLI", scenario: "success", tty: true, json: true},
		{name: "invalid OAuth", scenario: "invalid", tty: true, warning: "could not authenticate"},
		{name: "missing downloader sign-in", scenario: "no-login", tty: true, warning: "downloader sign-in differs", fail: true},
		{name: "guest fallback", scenario: "guest", tty: true, warning: "downloader sign-in differs", fail: true},
		{name: "guest lookup", scenario: "lookup-guest", tty: true, warning: "sign-in could not be confirmed", fail: true},
		{name: "ambiguous OAuth", scenario: "ambiguous", tty: true, warning: "with these SoundCloud sign-in settings", fail: true},
		{name: "redirect", scenario: "redirect", tty: true, warning: "could not authenticate"},
		{name: "different resource", scenario: "wrong-resource", tty: true, warning: "resolved a different resource"},
		{name: "different IDs", scenario: "different-ids", tty: true, warning: "differ from authenticated membership"},
		{name: "missing tracks", scenario: "incomplete", tty: true, warning: "did not return the expected full membership"},
		{name: "missing pagination", scenario: "missing-page-metadata", tty: true, warning: "omitted pagination"},
		{name: "external continuation", scenario: "untrusted-page", tty: true, warning: "untrusted or invalid SoundCloud continuation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPolicyFixture(t, false, "")
			t.Setenv("UDL_TEST_INTERACTIVE", "1")
			t.Setenv("UDL_TEST_SC_SIGNED", tc.scenario)
			argv := filepath.Join(t.TempDir(), "argv")
			t.Setenv("UDL_TEST_SC_ARGV", argv)
			writeSignedSoundCloudLookup(t, filepath.Join(filepath.Dir(f.config), "bin", "yt-dlp"))
			if tc.json {
				t.Setenv("UDL_TEST_SC_JSON", "1")
			}
			configDir := filepath.Join(t.TempDir(), "scdl")
			if err := os.Mkdir(configDir, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("XDG_CONFIG_HOME", filepath.Dir(configDir))
			cfg := string(policyRead(t, f.config))
			if tc.upToDate {
				writeSongFixture(t, filepath.Join(f.target, "existing.m4a"), "existing audio", 0o600)
				writeSongFixture(t, f.state, string(f.stateBefore)+"soundcloud 301 existing.m4a\n", 0o600)
			}
			if tc.playlist {
				cfg = strings.Replace(cfg, "url: https://soundcloud.com/example", "url: https://soundcloud.com/example/sets/fixture/s-test", 1)
			}
			switch {
			case tc.configToken:
				writeSongFixture(t, filepath.Join(configDir, "scdl.cfg"), "[scdl]\nauth_token = OAuth "+policyAuthToken+"\n", 0o600)
			case tc.scenario == "ambiguous":
				cfg += "      extra_args: [--auth-token, " + policyAuthToken + ", --auth-token, duplicate-token]\n"
			default:
				cfg += "      extra_args: [--auth-token, " + policyAuthToken + "]\n"
			}
			writeSongFixture(t, f.config, cfg, 0o600)
			out, code := runSongCommand(t, tc.tty, "y\n", os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
			wantCode := 0
			if !tc.approve && tc.warning == "" {
				wantCode = 5
			}
			if (!tc.fail && code != wantCode || tc.fail && code == 0) || strings.Contains(out, "[y/N]") != tc.approve ||
				strings.Contains(out, policyAuthToken) || strings.Contains(out, "duplicate-token") {
				t.Fatalf("exit=%d (want %d), output:\n%s", code, wantCode, out)
			}
			if tc.warning != "" && (!strings.Contains(out, tc.warning) || !tc.fail && !strings.Contains(out, "no removals offered")) {
				t.Fatalf("missing verification warning %q:\n%s", tc.warning, out)
			}
			if !tc.approve && tc.warning == "" && !strings.Contains(out, "kept") {
				t.Fatalf("refusal was not reported:\n%s", out)
			}
			if tc.upToDate {
				if _, err := os.Stat(f.log); !os.IsNotExist(err) || !strings.Contains(out, "no new downloads planned") {
					t.Fatalf("up-to-date sync ran the downloader: stat=%v\n%s", err, out)
				}
			}
			if args, err := os.ReadFile(argv); err == nil && bytes.Contains(args, []byte(policyAuthToken)) {
				t.Fatal("credential was passed on subprocess argv")
			}
			path := filepath.Join(f.target, "vanished.m4a")
			if tc.approve {
				if _, err := os.Stat(path); !os.IsNotExist(err) || bytes.Contains(policyRead(t, f.state), []byte("soundcloud 101 ")) {
					t.Fatalf("approved track file or state remains: %v", err)
				}
			} else if string(policyRead(t, path)) != "original vanished audio" || !bytes.HasPrefix(policyRead(t, f.state), f.stateBefore) {
				t.Fatal("unapproved song or state changed")
			}
			if !bytes.HasPrefix(policyRead(t, f.archive), f.archiveBefore) {
				t.Fatal("archive entries changed")
			}
		})
	}
}

func TestSignedInSoundCloudSelectionUsesAuthenticatedOrder(t *testing.T) {
	f := newPolicyFixture(t, false, "newest_first")
	t.Setenv("UDL_TEST_SC_SIGNED", "selected")
	t.Setenv("UDL_TEST_INTERACTIVE", "1")
	argv := filepath.Join(t.TempDir(), "argv")
	t.Setenv("UDL_TEST_SC_ARGV", argv)
	writeSignedSoundCloudLookup(t, filepath.Join(filepath.Dir(f.config), "bin", "yt-dlp"))
	cfg := strings.Replace(string(policyRead(t, f.config)), "    sync:\n", "    sync:\n      break_on_existing: false\n", 1)
	cfg += "      extra_args: [--auth-token=fixture-auth-token]\n"
	writeSongFixture(t, f.config, cfg, 0o600)
	writeSongFixture(t, filepath.Join(f.target, "existing.m4a"), "existing audio", 0o600)
	writeSongFixture(t, f.state, string(f.stateBefore)+"soundcloud 302 existing.m4a\n", 0o600)
	out, code := runSongCommand(t, true, "y\n", os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
	if code != 0 || !strings.Contains(out, "[y/N]") || strings.Contains(out, policyAuthToken) {
		t.Fatalf("signed-in selection failed, exit=%d:\n%s", code, out)
	}
	if got := string(policyRead(t, f.log)); got != "301\n" {
		t.Fatalf("downloaded %q, want only the track at authenticated position 2", got)
	}
	args := string(policyRead(t, argv))
	if strings.Contains(args, policyAuthToken) || !strings.Contains(args, "--playlist-items 2") ||
		strings.Contains(string(policyRead(t, f.state)), policyAuthToken) || strings.Contains(string(policyRead(t, f.archive)), policyAuthToken) {
		t.Fatal("selected command did not use authenticated position 2 or leaked OAuth")
	}
	if got := string(policyRead(t, filepath.Join(f.target, "existing.m4a"))); got != "existing audio" {
		t.Fatal("existing track changed")
	}
}

func TestSignedInSoundCloudRefusesUntrustedSourceBeforeLaunching(t *testing.T) {
	for _, resource := range []string{
		"https://untrusted.invalid/example",
		"https://soundcloud.com@untrusted.invalid/example",
		"https://soundcloud.com.untrusted.invalid/example",
		"http://soundcloud.com/example",
		"https://soundcloud.com/example?key=fixture-auth-token",
		"https://soundcloud.com/example?key=%66ixture-auth-token",
	} {
		t.Run(strings.Split(resource, "?")[0], func(t *testing.T) {
			f := newPolicyFixture(t, false, "")
			t.Setenv("UDL_TEST_SC_SIGNED", "success")
			argv := filepath.Join(t.TempDir(), "argv")
			t.Setenv("UDL_TEST_SC_ARGV", argv)
			writeSignedSoundCloudLookup(t, filepath.Join(filepath.Dir(f.config), "bin", "yt-dlp"))
			cfg := strings.Replace(string(policyRead(t, f.config)), "url: https://soundcloud.com/example", fmt.Sprintf("url: %q", resource), 1)
			cfg += "      extra_args: [--auth-token=fixture-auth-token]\n"
			writeSongFixture(t, f.config, cfg, 0o600)
			out, code := runSongCommand(t, false, "", os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
			if code == 0 || !strings.Contains(out, "trusted HTTPS SoundCloud URL") || strings.Contains(out, policyAuthToken) {
				t.Fatalf("unsafe URL was not refused safely, exit=%d:\n%s", code, out)
			}
			if _, err := os.Stat(argv); !os.IsNotExist(err) {
				t.Fatal("unsafe URL reached a subprocess")
			}
		})
	}
}

func TestSignedInAppendOnlySoundCloudKeepsExistingFilesAndRecords(t *testing.T) {
	f := newPolicyFixture(t, true, "oldest_first")
	t.Setenv("UDL_TEST_SC_SIGNED", "success")
	t.Setenv("UDL_TEST_INTERACTIVE", "1")
	argv := filepath.Join(t.TempDir(), "argv")
	t.Setenv("UDL_TEST_SC_ARGV", argv)
	writeSignedSoundCloudLookup(t, filepath.Join(filepath.Dir(f.config), "bin", "yt-dlp"))
	configDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "scdl")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSongFixture(t, filepath.Join(configDir, "scdl.cfg"), "[scdl]\nauth_token = "+policyAuthToken+"\n", 0o600)
	out, code := runSongCommand(t, true, "y\n", os.Args[0], "-test.run=^TestSoundCloudSyncCLIHelper$")
	if code != 0 || strings.Contains(out, "[y/N]") || strings.Contains(out, policyAuthToken) ||
		bytes.Contains(policyRead(t, argv), []byte(policyAuthToken)) {
		t.Fatalf("signed append-only sync failed, exit=%d:\n%s", code, out)
	}
	if got := string(policyRead(t, f.log)); got != "302\n301\n" {
		t.Fatalf("unexpected append-only downloads %q", got)
	}
	if !bytes.HasPrefix(policyRead(t, f.state), f.stateBefore) || !bytes.HasPrefix(policyRead(t, f.archive), f.archiveBefore) ||
		string(policyRead(t, filepath.Join(f.target, "vanished.m4a"))) != "original vanished audio" {
		t.Fatal("signed append-only sync changed existing files or records")
	}
}
