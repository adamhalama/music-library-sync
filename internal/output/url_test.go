package output

import "testing"

func TestDisplayURL(t *testing.T) {
	for raw, want := range map[string]string{
		"": "",
		" https://fixture-user:p%40ss@example.test:8443/a%2Fb?key=fixture-query#fixture-fragment ": "https://example.test:8443/a%2Fb",
		"http://fixture-user@example.test/path?":                                                   "http://example.test/path",
		"https://fixture-user:fixture-pass@example.test/%zz?key=fixture-query":                     "[redacted-url]",
		"https:fixture-user:fixture-pass@example.test":                                             "[redacted-url]",
		"fixture-user:fixture-pass@example.test/list":                                              "[redacted-url]",
		"https:///fixture-user:fixture-pass@example.test":                                          "[redacted-url]",
	} {
		if got := DisplayURL(raw); got != want {
			t.Errorf("DisplayURL(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestDisplayURLRedactsPrivateSoundCloudLinks(t *testing.T) {
	for raw, want := range map[string]string{
		"https://soundcloud.com/user/sets/name/s-SECRET":                             "https://soundcloud.com/user/sets/name/s-REDACTED",
		"https://soundcloud.com/user/track/s-SECRET":                                 "https://soundcloud.com/user/track/s-REDACTED",
		"https://fixture:pw@m.SoundCloud.com:443//user//track//s-SECRET/?key=x#frag": "https://m.SoundCloud.com:443//user//track//s-REDACTED/",
		"https://soundcloud.com/user/sets/name/%73%2DSECRET":                         "https://soundcloud.com/user/sets/name/s-REDACTED",
		"https://soundcloud.com/user/sets%2Fname%2Fs-SECRET":                         "https://soundcloud.com/user/sets%2Fname%2Fs-REDACTED",
		"https://soundcloud.com/user/sets/name/s-REDACTED":                           "https://soundcloud.com/user/sets/name/s-REDACTED",
		"https://api.soundcloud.com/playlists/123?secret_token=s-SECRET":             "https://api.soundcloud.com/playlists/123",
		"https://soundcloud.com/user/s-bahn":                                         "https://soundcloud.com/user/s-bahn",
		"https://soundcloud.com/s-user/sets/s-bahn":                                  "https://soundcloud.com/s-user/sets/s-bahn",
		"https://example.test/user/track/s-public":                                   "https://example.test/user/track/s-public",
		"https://notsoundcloud.com/user/track/s-public":                              "https://notsoundcloud.com/user/track/s-public",
	} {
		if got := DisplayURL(raw); got != want {
			t.Errorf("DisplayURL(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestSourceURLRedactorRemovesPrivateLinkTokens(t *testing.T) {
	redact := SourceURLRedactor("https://soundcloud.com/user/sets/name/s-SECRET")
	for text, want := range map[string]string{
		"get https://soundcloud.com/user/sets/name/s-SECRET: 404":                       "get https://soundcloud.com/user/sets/name/s-REDACTED: 404",
		"ERROR: [soundcloud:set] user/sets/name/s-SECRET: Unable to download":           "ERROR: [soundcloud:set] user/sets/name/s-REDACTED: Unable to download",
		"resolve?url=https%3A%2F%2Fsoundcloud.com%2Fuser%2Fsets%2Fname%2Fs-SECRET&id=1": "resolve?url=https%3A%2F%2Fsoundcloud.com%2Fuser%2Fsets%2Fname%2Fs-REDACTED&id=1",
		"token s-SECRET": "token s-REDACTED",
		// Tracks in the list have their own tokens.
		"[soundcloud] user/track/s-OTHER: Downloading info JSON":    "[soundcloud] user/track/s-REDACTED: Downloading info JSON",
		"open 'https://soundcloud.com/user/track/s-OTHER'":          "open 'https://soundcloud.com/user/track/s-REDACTED'",
		"/tracks/1?secret_token=s-OTHER&client_id=x":                "/tracks/1?secret_token=REDACTED&client_id=x",
		`{"secret_token":"s-OTHER","id":1}`:                         `{"secret_token":"REDACTED","id":1}`,
		"[download] Destination: /music/a/b/s-bahn.mp3":             "[download] Destination: /music/a/b/s-bahn.mp3",
		"[soundcloud] Extracting URL: https://soundcloud.com/u/s-b": "[soundcloud] Extracting URL: https://soundcloud.com/u/s-b",
	} {
		if got := redact(text); got != want {
			t.Errorf("redact(%q) = %q, want %q", text, got, want)
		}
	}
}
