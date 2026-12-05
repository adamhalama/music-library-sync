package auth

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// SCDLAuthTokens returns credential values and any credential-bearing
// yt-dlp argument strings for redaction. A nonempty result indicates sign-in.
func SCDLAuthTokens(args []string, workDir string) ([]string, error) {
	var tokens []string
	explicitToken := false
	for i := 0; i < len(args); i++ {
		flag, value, inline := strings.Cut(args[i], "=")
		// docopt accepts unambiguous prefixes of long flags.
		isToken := len(flag) > 2 && strings.HasPrefix("--auth-token", flag)
		ytdlpFlag := strings.TrimSpace(flag)
		isYTDLP := len(ytdlpFlag) > 2 && strings.HasPrefix("--yt-dlp-args", ytdlpFlag)
		if !isToken && !isYTDLP {
			continue
		}
		if !inline && i+1 < len(args) {
			i++
			value = args[i]
		}
		if isToken && value != "" {
			tokens = append(tokens, value)
			explicitToken = true
		} else if isYTDLP {
			if credentials, signedIn := ytdlpCredentials(value); signedIn {
				tokens = append(tokens, value)
				tokens = append(tokens, credentials...)
			}
		}
	}
	if explicitToken {
		return tokens, nil
	}

	root, set := os.LookupEnv("XDG_CONFIG_HOME")
	if !set {
		home, err := os.UserHomeDir()
		if err != nil {
			return tokens, err
		}
		root = filepath.Join(home, ".config")
	}
	if !filepath.IsAbs(root) {
		root = filepath.Join(workDir, root)
	}
	data, err := os.ReadFile(filepath.Join(root, "scdl", "scdl.cfg"))
	if errors.Is(err, os.ErrNotExist) {
		return tokens, nil
	}
	if err != nil {
		return tokens, err
	}
	// Match Python's universal newlines when reading scdl.cfg.
	contents := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(data))
	// RawConfigParser accepts either separator, case-insensitive keys, and
	// indented continuations. Keep each non-empty line available for masking.
	scanner := bufio.NewScanner(strings.NewReader(contents))
	inSCDL := false
	tokenIndent := -1
	for scanner.Scan() {
		line := scanner.Text()
		value := strings.TrimSpace(line)
		if value == "" || strings.HasPrefix(value, "#") || strings.HasPrefix(value, ";") {
			continue
		}
		indent := len(line) - len(strings.TrimLeftFunc(line, unicode.IsSpace))
		if tokenIndent >= 0 && indent > tokenIndent {
			tokens = append(tokens, value)
			continue
		}
		tokenIndent = -1
		if section, _, ok := strings.Cut(value, "]"); ok && strings.HasPrefix(section, "[") {
			inSCDL = section == "[scdl"
			continue
		}
		if separator := strings.IndexAny(value, "=:"); inSCDL && separator >= 0 &&
			strings.EqualFold(strings.TrimSpace(value[:separator]), "auth_token") {
			tokenIndent = indent
			if token := strings.TrimSpace(value[separator+1:]); token != "" {
				tokens = append(tokens, token)
			}
		}
	}
	return tokens, scanner.Err()
}

// yt-dlp uses optparse after scdl splits the nested string with shlex.
func ytdlpCredentials(raw string) ([]string, bool) {
	fields := splitYTDLPArgs(raw)
	var credentials []string
	signedIn := false
	for i := 0; i < len(fields); i++ {
		arg := fields[i]
		flag, value, inline := strings.Cut(arg, "=")
		if flag == "--" {
			break
		}
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") {
			// optparse permits clustered short switches and attached values.
			cluster := arg[1:]
			short := strings.TrimLeft(cluster, "hUi46FqsgejJvwcxkCn")
			signedIn = signedIn || strings.ContainsRune(cluster[:len(cluster)-len(short)], 'n')
			if short == "" || !strings.ContainsRune("up2", rune(short[0])) {
				continue
			}
			flag, value = "-"+short[:1], short[1:]
			inline = value != ""
		}

		kind := ytdlpCredentialKind(flag)
		if kind == "" {
			continue
		}
		if kind == "switch" {
			signedIn = true
			continue
		}
		if !inline && i+1 < len(fields) {
			i++
			value = fields[i]
		}
		if kind == "header" {
			name, content, ok := strings.Cut(value, ":")
			name = strings.TrimSpace(name)
			if !ok || (!strings.EqualFold(name, "authorization") && !strings.EqualFold(name, "cookie")) {
				continue
			}
			value = strings.TrimSpace(content)
		}
		signedIn = true
		if value != "" {
			credentials = append(credentials, value)
		}
	}
	return credentials, signedIn
}

func ytdlpCredentialKind(flag string) string {
	switch flag {
	case "--netrc", "--ap-list-mso":
		return "switch"
	case "-u", "-p", "-2":
		return "value"
	}
	if !strings.HasPrefix(flag, "--") || len(flag) <= 2 {
		return ""
	}
	// optparse also accepts unambiguous prefixes of long options.
	if strings.HasPrefix("--add-headers", flag) {
		return "header"
	}
	if strings.HasPrefix("--ap-list-mso", flag) && strings.HasPrefix(flag, "--ap-l") {
		return "switch"
	}
	if strings.HasPrefix(flag, "--client-certificate") || strings.HasPrefix(flag, "--ap-") {
		return "value"
	}
	for _, option := range []string{
		"--username", "--password", "--twofactor", "--netrc-location", "--netrc-cmd",
		"--cookies", "--cookies-from-browser", "--video-password", "--client-certificate",
	} {
		if strings.HasPrefix(option, flag) {
			return "value"
		}
	}
	return ""
}

func splitYTDLPArgs(raw string) []string {
	var fields []string
	var field strings.Builder
	var quote byte
	started := false
	flush := func() {
		if started {
			fields = append(fields, field.String())
			field.Reset()
			started = false
		}
	}
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if ch == '\\' && i+1 < len(raw) && (quote == 0 || (quote == '"' && (raw[i+1] == '"' || raw[i+1] == '\\'))) {
			i++
			field.WriteByte(raw[i])
			started = true
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else {
				field.WriteByte(ch)
			}
			continue
		}
		switch ch {
		case '\'', '"':
			quote = ch
			started = true
		case ' ', '\t', '\r', '\n':
			flush()
		default:
			field.WriteByte(ch)
			started = true
		}
	}
	flush()
	return fields
}
