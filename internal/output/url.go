package output

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// HiddenText replaces text that might contain a secret udl cannot recognize.
const HiddenText = "[redacted-output]"

const (
	redactedURL              = "[redacted-url]"
	redactedSoundCloudSecret = "s-REDACTED"
	// Text that needs more decoding passes than this is hidden, not decoded.
	maxURLEncodingDepth = 8

	pathSeparator  = `(?:/|%(?:25)*2f)`
	textESC        = `(?:\x1b|\\(?:x1[bB]|u001[bB]|0?33|e)|%(?:25){0,7}1[bB])`
	textPathPart   = `[^\s/"'<>?#&:,;()\[\]{}|\\]+`
	trailingInText = ":,;.)]}`"
)

// Downloaders echo private links as URLs, as encoded URLs inside an API query,
// as "[soundcloud:set] user/sets/name/s-...", and as API parameters. Most of
// these patterns match decoded text; redactEncoded decodes the rest first.
var (
	urlPathSeparator   = regexp.MustCompile(`(?i)` + pathSeparator)
	encodedText        = regexp.MustCompile(`[^\s"'<>&?#%]*%[0-9a-fA-F]{2}[^\s"'<>&?#]*`)
	literalURLStart    = regexp.MustCompile(`(?i)^https?://[^%]*/`)
	plainURL           = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)
	urlUserinfo        = regexp.MustCompile(`(?i)(https?://)[^\s"'<>/?#]*@`)
	decodedUserinfo    = regexp.MustCompile(`(?is)(https?://)(?:[^/?#:]*:.*|[^/?#]*)@`)
	soundCloudHostPath = regexp.MustCompile(`(?i)((?:^|[^a-z0-9_-])soundcloud\.com\.?(?::\d+)?)(` + pathSeparator + `+` + textPathPart + `(?:/+` + textPathPart + `)*)`)
	soundCloudLogPath  = regexp.MustCompile(`(?i)(\[soundcloud[^\]\s]*\]\s+)(` + textPathPart + `(?:/+` + textPathPart + `)*)`)
	secretTokenParam   = regexp.MustCompile(`(?i)(secret_?token\\*["']?\s*[=:]\s*\\*["']?)[^\s"'&,;}\]\\]+`)
	// A token can follow any character that is not part of a name, or an escape
	// that ends in a letter or digit, such as \n, \u0026 or a terminal sequence,
	// whose ESC can itself be written as text. Names such as "tracks-1" and
	// ".udl-stage-s-1" do not match.
	possibleToken = regexp.MustCompile(`(^|[^a-zA-Z0-9_-]|\\(?:[abfnrtv]|x[0-9a-fA-F]{2}|u[0-9a-fA-F]{4}|[0-7]{1,3})|` + textESC + `(?:\[[0-?]*[ -/]*[@-~]|[()][0-9A-Z]))(?:s|%(?:25){0,7}73)(?:-|%(?:25){0,7}2[dD])[a-zA-Z0-9_%-]+`)
	publicPath    = regexp.MustCompile(`(?i)(?:(?:^|[^a-z0-9_-])soundcloud\.com\.?(?::\d+)?/|\[soundcloud[^\]\s]*\]\s+)(` + textPathPart + `(?:/` + textPathPart + `)*)`)
	textWord      = regexp.MustCompile(`[^\s/"'<>?#&=:,;()\[\]{}|\\]+`)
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
		path, secrets, ok := redactSoundCloudPath(parsed.EscapedPath())
		if !ok {
			return redactedURL
		}
		if len(secrets) > 0 {
			decoded, err := url.PathUnescape(path)
			if err != nil {
				return redactedURL
			}
			parsed.Path, parsed.RawPath = decoded, path
		}
	}
	display := secretTokenParam.ReplaceAllString(parsed.String(), "${1}REDACTED")
	if redactEncoded(display) != display {
		return redactedURL
	}
	return display
}

// RedactURLSecrets removes URL credentials and SoundCloud private-link tokens
// from free text such as downloader output. Plain URLs keep their query, and
// encoded URLs lose theirs.
func RedactURLSecrets(text string) string {
	return redactEncoded(redactDecoded(urlUserinfo.ReplaceAllString(text, "${1}")))
}

// redactDecoded removes private-link tokens that are readable as written.
func redactDecoded(text string) string {
	for _, pattern := range []*regexp.Regexp{soundCloudHostPath, soundCloudLogPath} {
		text = pattern.ReplaceAllStringFunc(text, func(match string) string {
			parts := pattern.FindStringSubmatch(match)
			if parts == nil {
				return redactedURL
			}
			path, _, ok := redactSoundCloudPath(parts[2])
			if !ok {
				path = redactedURL
			}
			return parts[1] + path
		})
	}
	return secretTokenParam.ReplaceAllString(text, "${1}REDACTED")
}

// redactEncoded finds private values behind percent-encoding. It changes only
// the parts of text that hide one.
func redactEncoded(text string) string {
	return encodedText.ReplaceAllStringFunc(text, func(match string) string {
		// Keep an ordinary parameter name and URL host readable.
		start := strings.LastIndex(match[:strings.Index(match, "%")], "=") + 1
		start += len(literalURLStart.FindString(match[start:]))
		value, tail := splitTrailing(match[start:])
		return match[:start] + redactEncodedValue(value) + tail
	})
}

// redactEncodedValue checks a value after every decoding pass, because one more
// pass can turn escaped characters in a password into URL delimiters.
func redactEncodedValue(value string) string {
	current, private := value, ""
	// The extra pass confirms that nothing is left to decode.
	for range maxURLEncodingDepth + 1 {
		decoded := unescapeOnce(current)
		if decoded == current {
			if private == "" {
				return value
			}
			return strings.ReplaceAll(url.QueryEscape(private), "%3D", "=")
		}
		if !plainURL.MatchString(current) {
			for _, found := range plainURL.FindAllString(decoded, -1) {
				found, _ = splitTrailing(found)
				if parsed, err := url.Parse(found); err != nil || parsed.Hostname() == "" {
					return redactedURL
				}
			}
		}
		clean := decodedUserinfo.ReplaceAllString(decoded, "${1}")
		clean = plainURL.ReplaceAllStringFunc(clean, func(found string) string {
			if end := strings.IndexAny(found, "?#"); end >= 0 {
				return found[:end]
			}
			return found
		})
		clean = redactDecoded(clean)
		if strings.Contains(clean, redactedURL) {
			return redactedURL
		}
		if clean != decoded {
			private = clean
		}
		current = clean
	}
	return redactedURL
}

// RedactURLs reduces every URL in text to its display form. Use it where URL
// queries have no diagnostic value.
func RedactURLs(text string) string {
	return plainURL.ReplaceAllStringFunc(RedactURLSecrets(text), func(match string) string {
		raw, tail := splitTrailing(match)
		return DisplayURL(raw) + tail
	})
}

// SourceURLRedactor removes the private parts of the given URLs from text.
// Downloaders may echo one without its fragment or query, or repeat only its
// private-link token, so strip those forms too. If a URL's token cannot be read,
// the redactor hides all text, because it could not recognize the token there.
func SourceURLRedactor(rawURLs ...string) func(string) string {
	forms := map[string]string{}
	var tokens []string
	for _, raw := range rawURLs {
		raw = strings.TrimSpace(raw)
		display := DisplayURL(raw)
		if raw == display {
			continue
		}
		withoutFragment, _, _ := strings.Cut(raw, "#")
		base, _, _ := strings.Cut(withoutFragment, "?")
		for _, form := range []string{raw, withoutFragment, base} {
			if form != "" && form != display {
				forms[form] = display
			}
		}
		urlTokens, ok := soundCloudTokens(raw)
		if !ok {
			return hideText
		}
		for _, token := range urlTokens {
			if !slices.Contains(tokens, token) {
				tokens = append(tokens, token)
			}
		}
	}
	if len(forms) == 0 {
		return RedactURLSecrets
	}
	// The longest form goes first, so one URL cannot hide the end of another.
	ordered := make([]string, 0, len(forms))
	for form := range forms {
		ordered = append(ordered, form)
	}
	slices.SortFunc(ordered, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	pairs := make([]string, 0, 2*len(ordered))
	for _, form := range ordered {
		pairs = append(pairs, form, forms[form])
	}
	replacer := strings.NewReplacer(pairs...)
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

// RedactPossibleTokens hides everything that looks like a SoundCloud private-link
// token. Use it for output about tracks whose URLs are not known. It can also
// hide an ordinary name that starts with "s-".
func RedactPossibleTokens(text string) string {
	text = possibleToken.ReplaceAllString(text, "${1}"+redactedSoundCloudSecret)
	// What is left can hide the character before the token, as in "%3Ds-...".
	return textWord.ReplaceAllStringFunc(text, func(word string) string {
		decoded, ok := unescapeAll(word)
		switch {
		case !ok:
			return redactedURL
		case decoded == word, possibleToken.ReplaceAllString(decoded, "${1}"+redactedSoundCloudSecret) == decoded:
			return word
		}
		return redactedSoundCloudSecret
	})
}

// PossibleTokenRedactor is RedactPossibleTokens for output about some known URLs.
// It keeps their public user, track and set names where a SoundCloud address or
// extractor message shows them.
func PossibleTokenRedactor(rawURLs ...string) func(string) string {
	public := map[string]bool{}
	for _, raw := range rawURLs {
		parsed, err := url.Parse(DisplayURL(raw))
		if err != nil || !isSoundCloudHost(parsed.Hostname()) {
			continue
		}
		parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		// A private-link token can only follow these parts.
		names := 2
		if len(parts) > 1 && parts[1] == "sets" {
			names = 3
		}
		for i := range min(names, len(parts)) {
			if path := strings.Join(parts[:i+1], "/"); strings.HasPrefix(path, "s-") || strings.Contains(path, "/s-") {
				public[path] = true
			}
		}
	}
	if len(public) == 0 {
		return RedactPossibleTokens
	}
	return func(text string) string {
		var out strings.Builder
		done := 0
		for _, match := range publicPath.FindAllStringSubmatchIndex(text, -1) {
			path := strings.TrimRight(text[match[2]:match[3]], ".")
			for path != "" && !public[path] {
				path = path[:max(strings.LastIndex(path, "/"), 0)]
			}
			if path != "" {
				out.WriteString(RedactPossibleTokens(text[done:match[2]]))
				out.WriteString(path)
				done = match[2] + len(path)
			}
		}
		out.WriteString(RedactPossibleTokens(text[done:]))
		return out.String()
	}
}

// soundCloudTokens reads private-link tokens from a source URL. It reports false
// when the URL can hold a token that it cannot read. It does not use url.Parse,
// so a malformed URL still gives up its token for redaction. Only the leading
// token characters are kept, because downloaders differ in how they print
// invalid bytes; redactTokens then removes the whole word.
func soundCloudTokens(raw string) ([]string, bool) {
	rest := raw
	if _, after, found := strings.Cut(raw, "://"); found {
		rest = after
	}
	decoded, readable := unescapeAll(rest)
	rest, _, _ = strings.Cut(rest, "#")
	rest, query, _ := strings.Cut(rest, "?")
	authority, path, _ := strings.Cut(rest, "/")
	host, _, _ := strings.Cut(authority[strings.LastIndex(authority, "@")+1:], ":")
	host, hostReadable := unescapeAll(host)
	if hostReadable && !isSoundCloudHost(host) {
		return nil, true
	}
	_, secrets, pathReadable := redactSoundCloudPath(path)
	parameters := 0
	for _, pair := range strings.Split(query, "&") {
		name, value, _ := strings.Cut(pair, "=")
		if name, _ = unescapeAll(name); strings.EqualFold(name, "secret_token") {
			parameters++
			value, _ = unescapeAll(value)
			secrets = append(secrets, value)
		}
	}
	// Another mention is a token in a fragment, a path or a nested query.
	if !readable || !hostReadable || !pathReadable || strings.Count(strings.ToLower(decoded), "secret_token") != parameters {
		return nil, false
	}
	var tokens []string
	for _, secret := range secrets {
		end := 0
		for end < len(secret) && (isAlphanumeric(secret[end]) || secret[end] == '-' || secret[end] == '_') {
			end++
		}
		if end > len("s-") {
			tokens = append(tokens, secret[:end])
		} else if end < len(secret) {
			return nil, false
		}
	}
	return tokens, true
}

// hideText replaces all of text but its line ending.
func hideText(text string) string {
	if strings.TrimSpace(text) == "" {
		return text
	}
	return HiddenText + text[len(strings.TrimRight(text, "\r\n")):]
}

func redactTokens(word string, tokens []string) string {
	decoded, ok := unescapeAll(word)
	if !ok {
		return redactedURL
	}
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

// splitTrailing separates sentence punctuation from a URL found in text.
func splitTrailing(match string) (string, string) {
	raw := strings.TrimRight(match, trailingInText)
	return raw, match[len(raw):]
}

// unescapeAll decodes nested percent-encoding. It reports false, with the text
// only partly decoded, when that takes more than maxURLEncodingDepth passes.
func unescapeAll(text string) (string, bool) {
	for range maxURLEncodingDepth {
		decoded := unescapeOnce(text)
		if decoded == text {
			return text, true
		}
		text = decoded
	}
	return text, unescapeOnce(text) == text
}

// unescapeOnce decodes one level of percent-encoding and leaves malformed
// escapes as they are. The result can be invalid UTF-8.
func unescapeOnce(text string) string {
	first := strings.IndexByte(text, '%')
	if first < 0 {
		return text
	}
	out := append(make([]byte, 0, len(text)), text[:first]...)
	for i := first; i < len(text); i++ {
		if text[i] == '%' && i+2 < len(text) {
			high, low := unhex(text[i+1]), unhex(text[i+2])
			if high >= 0 && low >= 0 {
				out = append(out, byte(high<<4|low))
				i += 2
				continue
			}
		}
		out = append(out, text[i])
	}
	return string(out)
}

func unhex(c byte) int {
	switch {
	case '0' <= c && c <= '9':
		return int(c - '0')
	case 'a' <= c && c <= 'f':
		return int(c-'a') + 10
	case 'A' <= c && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

// redactSoundCloudPath replaces private-link tokens in an escaped path. They
// follow the resource: /user/track/s-X or /user/sets/name/s-X. An "s-" prefix
// earlier in the path is an ordinary user, track or set name. It reports false
// when the encoding hides where the segments are.
func redactSoundCloudPath(path string) (string, []string, bool) {
	var out strings.Builder
	var secrets []string
	index, first, readable := 0, 2, true
	segment := func(raw string) {
		if raw == "" {
			return
		}
		name, ok := unescapeAll(raw)
		if !ok || strings.Contains(name, "/") {
			readable = false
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
	return out.String(), secrets, readable
}
