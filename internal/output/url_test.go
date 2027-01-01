package output

import (
	"net/url"
	"strings"
	"testing"
)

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

// percentEncode escapes every byte, as an encoder is allowed to do.
func percentEncode(text string) string {
	const digits = "0123456789ABCDEF"
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		out.WriteString("%" + string(digits[text[i]>>4]) + string(digits[text[i]&15]))
	}
	return out.String()
}

func TestSourceURLRedactorDecodesDownloaderText(t *testing.T) {
	const source = "https://soundcloud.com/user/sets/name/s-PLAYLIST"
	const track = "https://fixture-user:p%2Ffixture%40ss@soundcloud.com/user/track/s-TRACK?secret_token=s-TRACK"
	const encodedDisplay = "https%3A%2F%2Fsoundcloud.com%2Fuser%2Ftrack%2Fs-REDACTED"
	redact := SourceURLRedactor(source)
	for text, want := range map[string]string{
		"get /tracks/1?secret_token=%73%2DTRACK&id=1":                                                          "get /tracks/1?secret_token=REDACTED&id=1",
		"get /tracks/1?secret%5Ftoken=s%252DTRACK&id=1":                                                        "get /tracks/1?secret%5Ftoken=REDACTED&id=1",
		"state=%7B%22secret_token%22%3A%22s-TRACK%22%7D&id=1":                                                  "state=%7B%22secret_token%22%3A%22REDACTED&id=1",
		`body "{\"secret_token\":\"s-TRACK\"}"`:                                                                `body "{\"secret_token\":\"REDACTED\"}"`,
		"GET https://api.test/resolve?url=" + url.QueryEscape(track) + "&id=1":                                 "GET https://api.test/resolve?url=" + encodedDisplay + "&id=1",
		"resolve?url=" + url.QueryEscape(url.QueryEscape(track)) + "&id=1":                                     "resolve?url=" + encodedDisplay + "&id=1",
		"resolve?url=" + strings.ToLower(url.QueryEscape("https://u:fixture-pw@soundcloud.com/a/b")) + ": 404": "resolve?url=https%3A%2F%2Fsoundcloud.com%2Fa%2Fb: 404",
		"resolve?url=https%3A%2F%2Ffixture-user%zz@soundcloud.com%2Fa":                                         "resolve?url=[redacted-url]",
		"resolve?url=https://fixture-user:pw%40host@soundcloud.com/a?x=1":                                      "resolve?url=https://soundcloud.com/a?x=1",
		"GET https://soundcloud.com/user/track/%73%2DTRACK":                                                    "GET https://soundcloud.com/user/track/s-REDACTED",
		"[soundcloud] user/track/%73-TRACK: Downloading":                                                       "[soundcloud] user/track/s-REDACTED: Downloading",
		"token " + percentEncode("s-PLAYLIST") + " rejected":                                                   "token s-REDACTED rejected",
		"token s-PLAYLIST.": "token s-REDACTED",
		// Only SoundCloud hosts have these paths.
		"GET https://notsoundcloud.com/user/track/s-public":    "GET https://notsoundcloud.com/user/track/s-public",
		"GET https://my-soundcloud.com/user/track/s-public":    "GET https://my-soundcloud.com/user/track/s-public",
		"GET https://soundcloud.com.example.test/a/b/s-public": "GET https://soundcloud.com.example.test/a/b/s-public",
		"GET https://api-v2.soundcloud.com/user/track/s-TRACK": "GET https://api-v2.soundcloud.com/user/track/s-REDACTED",
	} {
		got := redact(text)
		if got != want {
			t.Errorf("redact(%q) = %q, want %q", text, got, want)
		}
		if again := redact(got); again != got {
			t.Errorf("redaction is not stable: %q became %q", got, again)
		}
	}
}

func TestMalformedPrivateLinksNeverPanicOrLeak(t *testing.T) {
	for _, suffix := range []string{"%FF", "%ff%FE", "%zz", "%", "%C3%28", "%00", "(", "\xff", "%255Cq[("} {
		for _, prefix := range []string{"https://soundcloud.com/user/sets/name/", "https://fixture-user:fixture-pw@soundcloud.com/user/track/", "https://soundcloud.com/user/track?secret_token="} {
			raw := prefix + "s-SECRET" + suffix
			redact := SourceURLRedactor(raw)
			for _, text := range []string{
				DisplayURL(raw), redact("failed: " + raw), redact("url=" + url.QueryEscape(raw) + "&id=1"), redact("token s-SECRET" + suffix),
				redact("token s-SECRET\uFFFD"), redact("token " + percentEncode("s-SECRET")), redact("[soundcloud] user/track/s-SECRET" + suffix + ": 404"),
				RedactURLs("failed: " + raw),
			} {
				if strings.Contains(unescapeAll(text), "SECRET") || strings.Contains(unescapeAll(text), "fixture-") {
					t.Errorf("source %q leaks in %q", raw, text)
				}
			}
		}
	}
}

func TestDeeplyEncodedURLFailsClosed(t *testing.T) {
	nested := "https%" + strings.Repeat("25", 50000) + "3A//fixture-user@soundcloud.com/a"
	if got := RedactURLSecrets("url=" + nested); got != "url="+redactedURL {
		t.Fatalf("unexpected result of length %d", len(got))
	}
}
