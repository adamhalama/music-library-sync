package output

import (
	"encoding/hex"
	"net/url"
	"regexp"
	"strings"
)

const (
	redactedURL              = "[redacted-url]"
	redactedSoundCloudSecret = "s-REDACTED"
	maxURLEncodingDepth      = 8

	encodedSlash   = `%(?:25)*2f`
	pathSeparator  = `(?:/|` + encodedSlash + `)`
	textPathPart   = `[^\s/"'<>?#&:,;()\[\]{}|\\]+`
	trailingInText = ":,;.)]}`"
)

// Downloaders echo private links as URLs, as encoded URLs inside an API query,
// as "[soundcloud:set] user/sets/name/s-...", and as API parameters. Each part
// can be percent-encoded more than once.
var (
	urlPathSeparator   = regexp.MustCompile(`(?i)` + pathSeparator)
	nestedPercent      = regexp.MustCompile(`(?i)%(?:25)+([0-9a-f]{2})`)
	percentByte        = regexp.MustCompile(`(?i)%[0-9a-f]{2}`)
	plainURL           = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)
	encodedURL         = regexp.MustCompile(`(?i)https?(?:%(?:25)*3a` + pathSeparator + `{2}|:` + encodedSlash + pathSeparator + `|:/` + encodedSlash + `)[^\s"'<>&]+`)
	urlUserinfo        = regexp.MustCompile(`(?i)(https?://)[^\s"'<>/?#]*(?:@|%(?:25)*40)`)
	soundCloudHostPath = regexp.MustCompile(`(?i)((?:^|[^a-z0-9_-]|%(?:25)*(?:2f|40))soundcloud\.com\.?(?::\d+)?)(` + pathSeparator + `+` + textPathPart + `(?:/+` + textPathPart + `)*)`)
	soundCloudLogPath  = regexp.MustCompile(`(?i)(\[soundcloud[^\]\s]*\]\s+)(` + textPathPart + `(?:/+` + textPathPart + `)*)`)
	secretTokenParam   = regexp.MustCompile(`(?i)(secret(?:_|%(?:25)*5f)?token(?:\\*["']|%(?:25)*22)?\s*(?:[=:]|%(?:25)*3[ad])\s*(?:\\*["']|%(?:25)*22)?)[^\s"'&,;}\]\\]+`)
	textWord           = regexp.MustCompile(`[^\s/"'<>?#&=:,;()\[\]{}|\\]+`)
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
		return redactedURL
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
				return redactedURL
			}
			parsed.Path, parsed.RawPath = decoded, path
		}
	}
	return secretTokenParam.ReplaceAllString(parsed.String(), "${1}REDACTED")
}

// RedactURLSecrets removes URL credentials and SoundCloud private-link tokens
// from free text such as downloader output. Plain URLs keep their query, and
// encoded URLs are reduced to their display form.
func RedactURLSecrets(text string) string {
	text = encodedURL.ReplaceAllStringFunc(text, func(match string) string {
		encoded, tail := splitTrailing(match)
		// Decode only as far as the URL itself. Going further would turn
		// escaped characters in a password into URL delimiters.
		for depth := 0; !strings.Contains(encoded, "://"); depth++ {
			decoded, err := url.PathUnescape(encoded)
			if err != nil || decoded == encoded || depth == maxURLEncodingDepth {
				return redactedURL + tail
			}
			encoded = decoded
		}
		display := DisplayURL(encoded)
		if display != redactedURL {
			display = url.QueryEscape(display)
		}
		return display + tail
	})
	text = urlUserinfo.ReplaceAllString(text, "${1}")
	for _, pattern := range []*regexp.Regexp{soundCloudHostPath, soundCloudLogPath} {
		text = replacePath(pattern, text)
	}
	return secretTokenParam.ReplaceAllString(text, "${1}REDACTED")
}

// RedactURLs reduces every URL in text to its display form. Use it where URL
// queries have no diagnostic value.
func RedactURLs(text string) string {
	return plainURL.ReplaceAllStringFunc(RedactURLSecrets(text), func(match string) string {
		raw, tail := splitTrailing(match)
		return DisplayURL(raw) + tail
	})
}

// SourceURLRedactor removes the private parts of one source URL from text.
// Downloaders may echo it without its fragment or query, or repeat only the
// private-link token, so strip those forms too.
func SourceURLRedactor(raw string) func(string) string {
	raw = strings.TrimSpace(raw)
	display := DisplayURL(raw)
	if raw == display {
		return RedactURLSecrets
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
	tokens := soundCloudTokens(raw)
	return func(text string) string {
		text = RedactURLSecrets(replacer.Replace(text))
		if len(tokens) == 0 {
			return text
		}
		return textWord.ReplaceAllStringFunc(text, func(word string) string {
			return redactTokens(word, tokens)
		})
	}
}

// soundCloudTokens reads private-link tokens from a source URL. It does not use
// url.Parse, so a malformed URL still gives up its token for redaction. Only the
// leading token characters are kept, because downloaders differ in how they
// print invalid bytes; redactTokens then removes the whole word.
func soundCloudTokens(raw string) []string {
	_, rest, _ := strings.Cut(raw, "://")
	rest, _, _ = strings.Cut(rest, "#")
	rest, query, _ := strings.Cut(rest, "?")
	authority, path, _ := strings.Cut(rest, "/")
	host, _, _ := strings.Cut(authority[strings.LastIndex(authority, "@")+1:], ":")
	if !isSoundCloudHost(host) {
		return nil
	}
	_, secrets := redactSoundCloudPath(path)
	for _, pair := range strings.Split(query, "&") {
		if name, value, _ := strings.Cut(pair, "="); strings.EqualFold(unescapeAll(name), "secret_token") {
			secrets = append(secrets, unescapeAll(value))
		}
	}
	var tokens []string
	for _, secret := range secrets {
		end := 0
		for end < len(secret) && (isAlphanumeric(secret[end]) || secret[end] == '-' || secret[end] == '_') {
			end++
		}
		if end > len("s-") {
			tokens = append(tokens, secret[:end])
		}
	}
	return tokens
}

func redactTokens(word string, tokens []string) string {
	decoded := unescapeAll(word)
	for _, token := range tokens {
		for start := 0; ; start++ {
			offset := strings.Index(decoded[start:], token)
			if offset < 0 {
				break
			}
			start += offset
			// "tracks-1" does not contain the token "s-1".
			if start > 0 && isAlphanumeric(decoded[start-1]) {
				continue
			}
			if decoded != word {
				return redactedSoundCloudSecret
			}
			return word[:start] + redactedSoundCloudSecret
		}
	}
	return word
}

func isAlphanumeric(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

func isSoundCloudHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == "soundcloud.com" || strings.HasSuffix(host, ".soundcloud.com")
}

func replacePath(pattern *regexp.Regexp, text string) string {
	return pattern.ReplaceAllStringFunc(text, func(match string) string {
		parts := pattern.FindStringSubmatch(match)
		if parts == nil {
			return redactedURL
		}
		path, _ := redactSoundCloudPath(parts[2])
		return parts[1] + path
	})
}

// splitTrailing separates sentence punctuation from a URL found in text.
func splitTrailing(match string) (string, string) {
	raw := strings.TrimRight(match, trailingInText)
	return raw, match[len(raw):]
}

// unescapeAll decodes every level of percent-encoding and leaves malformed
// escapes as they are. The result can be invalid UTF-8.
func unescapeAll(text string) string {
	for strings.Contains(text, "%") {
		next := percentByte.ReplaceAllStringFunc(nestedPercent.ReplaceAllString(text, "%${1}"), func(escape string) string {
			decoded, err := hex.DecodeString(escape[1:])
			if err != nil {
				return escape
			}
			return string(decoded)
		})
		if next == text {
			break
		}
		text = next
	}
	return text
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
		name := unescapeAll(raw)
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
