package output

import (
	"net/url"
	"regexp"
	"strings"
)

const redactedSoundCloudSecret = "s-REDACTED"

var (
	urlPathSeparator = regexp.MustCompile(`(?i)/|%2f`)
	// Downloaders echo private links as URLs, as encoded URLs inside an API
	// query, as "[soundcloud:set] user/sets/name/s-...", and as API parameters.
	soundCloudTextPath = regexp.MustCompile(`(?i)(soundcloud\.com\.?(?::\d+)?|\[soundcloud[^\]\s]*\]\s+)((?:/|%2f)?[^\s/"'<>?#&:,;()\[\]{}|\\]+(?:(?:/|%2f)+[^\s/"'<>?#&:,;()\[\]{}|\\]+)+)`)
	secretTokenParam   = regexp.MustCompile(`(?i)(secret_?token["']?\s*(?:=|%3d|:)\s*["']?)[^\s"'&,;%}\]]+`)
)

// DisplayURL keeps only the public parts of an HTTP source URL. Never return
// parse errors here: they can include the entire input.
func DisplayURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" {
		return "[redacted-url]"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	if isSoundCloudHost(parsed.Hostname()) {
		if path, secrets := redactSoundCloudPath(parsed.EscapedPath()); len(secrets) > 0 {
			decoded, err := url.PathUnescape(path)
			if err != nil {
				return "[redacted-url]"
			}
			parsed.Path, parsed.RawPath = decoded, path
		}
	}
	return parsed.String()
}

// RedactSoundCloudSecrets removes private-link tokens from free text such as
// downloader output and errors, leaving everything else unchanged.
func RedactSoundCloudSecrets(text string) string {
	text = soundCloudTextPath.ReplaceAllStringFunc(text, func(match string) string {
		parts := soundCloudTextPath.FindStringSubmatch(match)
		path, _ := redactSoundCloudPath(parts[2])
		return parts[1] + path
	})
	return secretTokenParam.ReplaceAllString(text, "${1}REDACTED")
}

// SourceURLRedactor removes the private parts of one source URL from text.
// Downloaders may echo it without its fragment or query, or repeat only the
// private-link token, so strip those forms too.
func SourceURLRedactor(raw string) func(string) string {
	raw = strings.TrimSpace(raw)
	display := DisplayURL(raw)
	if raw == display {
		return RedactSoundCloudSecrets
	}
	withoutFragment, _, _ := strings.Cut(raw, "#")
	base, _, _ := strings.Cut(withoutFragment, "?")
	pairs := []string{raw, display}
	if withoutFragment != "" && withoutFragment != raw {
		pairs = append(pairs, withoutFragment, display)
	}
	if base != "" && base != withoutFragment && base != display {
		pairs = append(pairs, base, display)
	}
	replacer := strings.NewReplacer(pairs...)
	var tokens []*regexp.Regexp
	if parsed, err := url.Parse(raw); err == nil && isSoundCloudHost(parsed.Hostname()) {
		_, secrets := redactSoundCloudPath(parsed.EscapedPath())
		for _, secret := range append(secrets, parsed.Query()["secret_token"]...) {
			if len(secret) > len("s-") {
				tokens = append(tokens, regexp.MustCompile(`(?i)(^|%2f|%3d|[^a-z0-9])`+regexp.QuoteMeta(secret)))
			}
		}
	}
	return func(text string) string {
		text = replacer.Replace(text)
		for _, token := range tokens {
			text = token.ReplaceAllString(text, "${1}"+redactedSoundCloudSecret)
		}
		return RedactSoundCloudSecrets(text)
	}
}

func isSoundCloudHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == "soundcloud.com" || strings.HasSuffix(host, ".soundcloud.com")
}

// redactSoundCloudPath replaces private-link tokens in an escaped path. They
// follow the resource: /user/track/s-X or /user/sets/name/s-X. An "s-" prefix
// earlier in the path is an ordinary user, track or set name.
func redactSoundCloudPath(path string) (string, []string) {
	var out strings.Builder
	var secrets []string
	index, first := 0, 2
	segment := func(raw string) {
		if raw == "" {
			return
		}
		name, err := url.PathUnescape(raw)
		if err != nil {
			name = raw
		}
		if index == 1 && strings.EqualFold(name, "sets") {
			first = 3
		}
		if index >= first && len(name) >= 2 && strings.EqualFold(name[:2], "s-") {
			secrets = append(secrets, name)
			raw = redactedSoundCloudSecret
		}
		out.WriteString(raw)
		index++
	}
	start := 0
	for _, separator := range urlPathSeparator.FindAllStringIndex(path, -1) {
		segment(path[start:separator[0]])
		out.WriteString(path[separator[0]:separator[1]])
		start = separator[1]
	}
	segment(path[start:])
	return out.String(), secrets
}
