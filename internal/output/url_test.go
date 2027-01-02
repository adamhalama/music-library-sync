package output

import (
	"net/url"
	"strings"
	"testing"
	"time"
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
		"get /tracks/1?secret%5Ftoken=s%252DTRACK&id=1":                                                        "get /tracks/1?secret_token=REDACTED&id=1",
		"state=%7B%22secret_token%22%3A%22s-TRACK%22%7D&id=1":                                                  "state=%7B%22secret_token%22%3A%22REDACTED%22%7D&id=1",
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
				if decoded, _ := unescapeAll(text); strings.Contains(decoded, "SECRET") || strings.Contains(decoded, "fixture-") {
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

func TestRedactorDecodesNamesAndEmbeddedURLs(t *testing.T) {
	redact := SourceURLRedactor("https://soundcloud.com/user/sets/name/s-PLAYLIST")
	tooDeep := "%" + strings.Repeat("25", maxURLEncodingDepth+1)
	for text, want := range map[string]string{
		"GET /tracks/1?%73ecret_token=%73%2DTRACK":                                               "GET /tracks/1?secret_token=REDACTED",
		"GET /tracks/1?id=1&" + percentEncode("secret_token") + "%3D" + percentEncode("s-TRACK"): "GET /tracks/1?id=1&secret_token=REDACTED",
		"GET /tracks/1?" + tooDeep + "73ecret_token=s-TRACK&id=1":                                "GET /tracks/1?[redacted-url]&id=1",
		"resolve?url=%68ttps%3A%2F%2Fuser%3Apass%40soundcloud.com%2Fu%2Ft":                       "resolve?url=https%3A%2F%2Fsoundcloud.com%2Fu%2Ft",
		"resolve?url=" + percentEncode("https://user:pass@soundcloud.com/u/t/s-TRACK") + "&id=1": "resolve?url=https%3A%2F%2Fsoundcloud.com%2Fu%2Ft%2Fs-REDACTED&id=1",
		"resolve?url=https://%73oundcloud.com/u/t/s-TRACK":                                       "resolve?url=https%3A%2F%2Fsoundcloud.com%2Fu%2Ft%2Fs-REDACTED",
		"resolve?url=https%3A%2F%2Fuser%3A1%2Fpass%40soundcloud.com%2Fu":                         "resolve?url=https%3A%2F%2Fsoundcloud.com%2Fu",
		"resolve?url=" + tooDeep + "68ttps%3A%2F%2Fuser%3Apass%40soundcloud.com":                 "resolve?url=[redacted-url]",
		"GET https://api.test/proxy/%68ttps%3A%2F%2Fuser%3Apass%40x.test%2Fa":                    "GET https://api.test/proxy/https%3A%2F%2Fx.test%2Fa",
		// Encoding that hides nothing private stays as it was.
		"GET https://example.test/caf%C3%A9/100%25-techno?q=a%20b%26c%3Dd": "GET https://example.test/caf%C3%A9/100%25-techno?q=a%20b%26c%3Dd",
		"resolve?url=https%3a%2f%2fsoundcloud.com%2fu%2ft&id=1":            "resolve?url=https%3a%2f%2fsoundcloud.com%2fu%2ft&id=1",
		"[download] 50% of 3MiB, 100%":                                     "[download] 50% of 3MiB, 100%",
	} {
		got := redact(text)
		if got != want {
			t.Errorf("redact(%q) = %q, want %q", text, got, want)
		}
		if again := redact(got); again != got {
			t.Errorf("redaction is not stable: %q became %q", got, again)
		}
	}
	for raw, want := range map[string]string{
		"https://example.test/caf%C3%A9/100%25-techno":              "https://example.test/caf%C3%A9/100%25-techno",
		"https://example.test/%68ttps%3A%2F%2Fuser%3Apass%40x.test": redactedURL,
		"https://soundcloud.com/user/track%25%32%46s-SECRET":        redactedURL,
	} {
		if got := DisplayURL(raw); got != want {
			t.Errorf("DisplayURL(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestSourceURLRedactorCombinesURLs(t *testing.T) {
	redact := SourceURLRedactor("https://soundcloud.com/user/sets/name/s-PLAYLIST", "https://example.test/public", "https://soundcloud.com/user/track/s-TRACK", "https://soundcloud.com/user/track/s-TRACK2")
	const text = "token s-TRACK, %73-TRACK2, s-PLAYLIST; https://soundcloud.com/user/track/s-TRACK2 https://example.test/public"
	const want = "token s-REDACTED, s-REDACTED, s-REDACTED; https://soundcloud.com/user/track/s-REDACTED https://example.test/public"
	if got := redact(text); got != want {
		t.Fatalf("redact = %q, want %q", got, want)
	}
}

func TestExcessiveEncodingIsBoundedAndOpaque(t *testing.T) {
	// Every pass over this input exposes only one more escape.
	const n = 8000
	nested := strings.Repeat("%25", n) + strings.Repeat("3", n+1)
	started := time.Now()
	if text, ok := unescapeAll(nested); ok || len(text) < n {
		t.Fatalf("decoded %d bytes, complete = %t", len(text), ok)
	}
	for name, got := range map[string]string{
		"private link": DisplayURL("https://soundcloud.com/user/track/" + nested),
		"other host":   DisplayURL("https://example.test/" + nested),
		"bare value":   RedactURLSecrets(nested),
		"known token":  redactTokens(nested, []string{"s-SECRET"}),
	} {
		if got != redactedURL {
			t.Errorf("%s: unexpected result of length %d", name, len(got))
		}
	}
	if got := SourceURLRedactor("https://soundcloud.com/user/track/" + nested)("failed: " + nested); got != HiddenText {
		t.Errorf("source echo: unexpected result of length %d", len(got))
	}
	for _, prefix := range []string{"GET https://soundcloud.com/user/track/", "[soundcloud] user/track/"} {
		if got := RedactURLSecrets(prefix + nested); strings.Contains(got, "%25") || !strings.Contains(got, redactedURL) {
			t.Errorf("%s: unexpected result of length %d", prefix, len(got))
		}
	}
	// One pass takes well under a millisecond; decoding to the end takes n.
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("redaction took %v", elapsed)
	}
	// The limit itself still decodes.
	if text, ok := unescapeAll("%" + strings.Repeat("25", maxURLEncodingDepth-1) + "41"); !ok || text != "A" {
		t.Fatalf("decoded %q, complete = %t", text, ok)
	}
}

func TestSourceURLRedactorHidesTextWhenTokenIsUnreadable(t *testing.T) {
	const playlist = "https://soundcloud.com/user/sets/name/s-PLAYLIST"
	const track = "https://soundcloud.com/user/track"
	tooDeep := "%" + strings.Repeat("25", 8)
	for _, raw := range []string{
		track + "?secret_token=" + tooDeep + "73-TRACK",
		track + "?" + tooDeep + "73ecret_token=s-TRACK",
		track + "/" + tooDeep + "73-TRACK",
		track + "%25%32%46s-TRACK",
		track + "?secret_token=%20s-TRACK",
		track + "?secret_token=%zzs-TRACK",
		track + "/s-%FFTRACK",
		track + "#secret_token=s-TRACK",
		track + "?next=%2Ftracks%3Fsecret_token%3Ds-TRACK",
		"https://" + tooDeep + "73oundcloud.com/user/track/s-TRACK",
	} {
		for name, redact := range map[string]func(string) string{
			"track": SourceURLRedactor(raw), "playlist and track": SourceURLRedactor(playlist, raw), "track and playlist": SourceURLRedactor(raw, playlist),
		} {
			for text, want := range map[string]string{
				"token s-TRACK": HiddenText, "line s-TRACK\r\n": HiddenText + "\r\n", "failed: " + raw: HiddenText, HiddenText: HiddenText, "": "", "\n": "\n",
			} {
				if got := redact(text); got != want {
					t.Errorf("%s redactor for %q: redact(%q) = %q, want %q", name, raw, text, got, want)
				}
			}
		}
	}
	// Readable links, and other sites, keep their diagnostics.
	for _, raw := range []string{
		playlist, track + "?secret_token=%73%2DTRACK", track + "?si=%zz", track + "?secret_token=", track + "/s-",
		"https://example.test/a?secret_token=" + tooDeep + "73-TRACK",
	} {
		if got := SourceURLRedactor(raw)("exit status 1"); got != "exit status 1" {
			t.Errorf("redactor for %q hides ordinary text: %q", raw, got)
		}
	}
}

func TestRedactPossibleTokens(t *testing.T) {
	for text, want := range map[string]string{
		"token s-Ab12, 's-Cd34' id=s-Ef56":                                             "token s-REDACTED, 's-REDACTED' id=s-REDACTED",
		"token %73%2DAb12 and %3Ds-Ab12":                                               "token s-REDACTED and s-REDACTED",
		"token %" + strings.Repeat("25", 9) + "73-Ab12":                                "token [redacted-url]",
		"`s-Ab12` token+s-Cd34 (s-Ef56) [s-Gh78] <s-Ij90> \u201cs-Kl12\u201d *s-Mn34*": "`s-REDACTED` token+s-REDACTED (s-REDACTED) [s-REDACTED] <s-REDACTED> \u201cs-REDACTED\u201d *s-REDACTED*",
		`b'x\ns-Ab12' "\u0026s-Cd34" \x60s-Ef56`:                                       `b'x\ns-REDACTED' "\u0026s-REDACTED" \x60s-REDACTED`,
		"\x1b[0;31ms-Ab12\x1b[0m token+%73%2DCd34 `%2573-Ef56` %60s-Gh78%60":           "\x1b[0;31ms-REDACTED\x1b[0m token+s-REDACTED `s-REDACTED` s-REDACTED",
		`\x1b[31ms-Ab12\x1b[0m`:                                                        `\x1b[31ms-REDACTED\x1b[0m`,
		`\u001b[31ms-Ab12\u001b[0m`:                                                    `\u001b[31ms-REDACTED\u001b[0m`,
		`\X1B \x1B[1;31ms-Ab12 \u001B[ms-Cd34 \033[0ms-Ef56 \e[31ms-Gh78`:              `\X1B \x1B[1;31ms-REDACTED \u001B[ms-REDACTED \033[0ms-REDACTED \e[31ms-REDACTED`,
		"\x1b[38:5:1ms-Ab12\x1b[0m \x1b[Ks-Cd34 \x1b(Bs-Ef56":                          "\x1b[38:5:1ms-REDACTED\x1b[0m \x1b[Ks-REDACTED \x1b(Bs-REDACTED",
		"%1B[31ms-Ab12":           "%1B[31ms-REDACTED",
		"[soundcloud] Logging in": "[soundcloud] Logging in",
		"WARNING: Provided authorization token is invalid. Continuing as guest": "WARNING: Provided authorization token is invalid. Continuing as guest",
		"/music/tracks-1.mp3 mix_s-1.m4a artists-only hits-2026":                "/music/tracks-1.mp3 mix_s-1.m4a artists-only hits-2026",
		"tracks-1 .udl-stage-s-x/a%20b 50% s- S-Bahn":                           "tracks-1 .udl-stage-s-x/a%20b 50% s- S-Bahn",
	} {
		got := RedactPossibleTokens(text)
		if got != want {
			t.Errorf("RedactPossibleTokens(%q) = %q, want %q", text, got, want)
		}
		if again := RedactPossibleTokens(got); again != got {
			t.Errorf("redaction is not stable: %q became %q", got, again)
		}
	}
}

func TestPossibleTokenRedactorKeepsKnownNamesInContext(t *testing.T) {
	redact := PossibleTokenRedactor("https://soundcloud.com/s-user/tracks", "https://soundcloud.com/artist/s-house", "https://soundcloud.com/artist/sets/s-mix/s-SECRET", "NA")
	for text, want := range map[string]string{
		"[soundcloud] artist/s-house: Downloading":              "[soundcloud] artist/s-house: Downloading",
		"GET https://soundcloud.com/artist/s-house?x=1":         "GET https://soundcloud.com/artist/s-house?x=1",
		"[soundcloud:set] artist/sets/s-mix/s-SECRET: 404":      "[soundcloud:set] artist/sets/s-mix/s-REDACTED: 404",
		"[soundcloud:user] s-user: see soundcloud.com/s-user/x": "[soundcloud:user] s-user: see soundcloud.com/s-user/x",
		// The same word elsewhere, and other names, can be a token.
		"token s-house": "token s-REDACTED",
		"[soundcloud] artist/s-housed: Downloading":    "[soundcloud] artist/s-REDACTED: Downloading",
		"[soundcloud] artist/s-house/s-Ab12 s-Cd34":    "[soundcloud] artist/s-house/s-REDACTED s-REDACTED",
		"GET https://notsoundcloud.com/artist/s-house": "GET https://notsoundcloud.com/artist/s-REDACTED",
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
