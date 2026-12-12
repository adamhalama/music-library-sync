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
			if scenario == "different-ids" {
				body = strings.Replace(body, "302", "101", 1)
			}
			break
		}
		body = `{"collection":[{"track":{"kind":"track","id":301}}],"next_href":"https://api-v2.soundcloud.com/users/9/likes?offset=1"}`
		switch scenario {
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

func TestSignedInSoundCloudRemovalConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, scenario, warning string
		configToken, playlist   bool
		upToDate                bool
		tty, json, approve      bool
	}{
		{name: "likes with explicit OAuth", scenario: "success", tty: true, approve: true},
		{name: "private playlist with config OAuth", scenario: "success", configToken: true, playlist: true, tty: true, approve: true},
		{name: "up to date", scenario: "success", upToDate: true, tty: true, approve: true},
		{name: "no terminal", scenario: "success"},
		{name: "plain JSON CLI", scenario: "success", tty: true, json: true},
		{name: "invalid OAuth", scenario: "invalid", tty: true, warning: "could not authenticate"},
		{name: "missing downloader sign-in", scenario: "no-login", tty: true, warning: "downloader sign-in differs"},
		{name: "guest fallback", scenario: "guest", tty: true, warning: "downloader sign-in differs"},
		{name: "ambiguous OAuth", scenario: "ambiguous", tty: true, warning: "with these SoundCloud sign-in settings"},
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
			if code != wantCode || strings.Contains(out, "[y/N]") != tc.approve ||
				strings.Contains(out, policyAuthToken) || strings.Contains(out, "duplicate-token") {
				t.Fatalf("exit=%d (want %d), output:\n%s", code, wantCode, out)
			}
			if tc.warning != "" && (!strings.Contains(out, tc.warning) || !strings.Contains(out, "no removals offered")) {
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
