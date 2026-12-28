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
