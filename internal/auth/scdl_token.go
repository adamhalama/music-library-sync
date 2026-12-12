package auth

import (
	"errors"
	"strings"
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

	values, err := scdlConfigValues(workDir, "auth_token")
	for _, value := range values["auth_token"] {
		for _, line := range strings.Split(value, "\n") {
			if line != "" {
				tokens = append(tokens, line)
			}
		}
	}
	return tokens, err
}

// ResolveSCDLSignIn returns scdl's effective OAuth token and arguments with
// the credential removed. Empty OAuth settings use the anonymous path.
func ResolveSCDLSignIn(args []string, workDir string) (string, []string, error) {
	unsupported := errors.New("udl can't verify the signed-in track list with these SoundCloud sign-in settings")
	var explicit []string
	var safeArgs []string
	for i := 0; i < len(args); i++ {
		rawFlag, value, inline := strings.Cut(args[i], "=")
		flag := strings.TrimSpace(rawFlag)
		switch {
		case len(flag) > 2 && strings.HasPrefix("--auth-token", flag):
			if flag != "--auth-token" || flag != rawFlag {
				return "", nil, unsupported
			}
			if !inline && i+1 < len(args) {
				i++
				value = args[i]
			}
			explicit = append(explicit, value)
			continue
		case len(flag) > 2 && strings.HasPrefix("--yt-dlp-args", flag):
			if flag != "--yt-dlp-args" || flag != rawFlag {
				return "", nil, unsupported
			}
			if !inline && i+1 < len(args) {
				safeArgs = append(safeArgs, args[i])
				i++
				value = args[i]
			}
			if _, signedIn := ytdlpCredentials(value); signedIn {
				return "", nil, unsupported
			}
		}
		safeArgs = append(safeArgs, args[i])
	}
	var candidates []string
	if len(explicit) != 0 {
		candidates = explicit
	} else {
		values, err := scdlConfigValues(workDir, "auth_token")
		if err != nil {
			return "", nil, unsupported
		}
		candidates = values["auth_token"]
		if len(candidates) == 0 || len(candidates) == 1 && candidates[0] == "" {
			return "", safeArgs, nil
		}
	}
	if len(candidates) != 1 || strings.ContainsAny(candidates[0], "\r\n") {
		return "", nil, unsupported
	}
	token := candidates[0]
	if prefix, value, ok := strings.Cut(token, " "); ok && prefix == "OAuth" {
		token = strings.TrimSpace(value)
	}
	if token == "" || len(token) > 2048 || strings.ContainsAny(token, " \t") || strings.HasPrefix(token, "OAuth") ||
		strings.Trim(token, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~") != "" {
		return "", nil, unsupported
	}
	for _, arg := range safeArgs {
		if strings.Contains(arg, token) {
			return "", nil, unsupported
		}
	}
	return token, safeArgs, nil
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
