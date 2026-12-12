package scdl

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/jaa/update-downloads/internal/auth"
	"github.com/jaa/update-downloads/internal/fileops"
)

func prepareEnvironment(env []string, workDir string) ([]string, func(), error) {
	childEnv := make([]string, 0, len(env)+2)
	authFromPipe := false
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "SCDL_CLIENT_ID", "XDG_CONFIG_HOME", "XDG_CACHE_HOME":
			continue
		case "UDL_SOUNDCLOUD_AUTH_FD":
			authFromPipe = true
		}
		childEnv = append(childEnv, entry)
	}
	clientID, _ := resolveSoundCloudClientIDFn()
	clientID = strings.TrimSpace(clientID)
	if strings.ContainsAny(clientID, "\r\n") {
		return nil, nil, fmt.Errorf("SoundCloud client ID must be a single line")
	}

	originalPath, err := auth.SCDLConfigPath(workDir)
	if err != nil {
		return nil, nil, err
	}
	existing, err := os.ReadFile(originalPath)
	if err != nil && !os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("read scdl config: %w", err)
	}
	if clientID != "" {
		existing = []byte(withSCDLConfigOption(string(existing), "client_id", clientID))
	}
	if authFromPipe {
		// The guarded Python entry point injects OAuth in memory.
		existing = []byte(withSCDLConfigOption(string(existing), "auth_token", ""))
	}

	tempRoot, err := filepath.Abs(os.TempDir())
	if err != nil {
		return nil, nil, fmt.Errorf("resolve scdl temp directory: %w", err)
	}
	tempRoot, err = fileops.ResolveSymlinks(tempRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve scdl temp directory: %w", err)
	}
	runtimeDir, err := os.MkdirTemp(tempRoot, "udl-scdl-")
	if err != nil {
		return nil, nil, fmt.Errorf("create scdl runtime directory: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(runtimeDir) }
	configDir := filepath.Join(runtimeDir, "scdl")
	if err := os.Mkdir(configDir, 0o700); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("create scdl config directory: %w", err)
	}
	configPath := filepath.Join(configDir, "scdl.cfg")
	if err := os.WriteFile(configPath, existing, 0o600); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("write scdl config: %w", err)
	}
	return append(childEnv, "XDG_CONFIG_HOME="+runtimeDir, "XDG_CACHE_HOME="+runtimeDir), cleanup, nil
}

// Preserve the other sections and options of scdl's original configuration.
func withSCDLConfigOption(config, key, value string) string {
	config = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(config)
	lines := strings.Split(config, "\n")
	option := key + " = " + value
	inSCDL, found := false, false
	optionIndent := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		indent := len(line) - len(strings.TrimLeftFunc(line, unicode.IsSpace))
		if optionIndent >= 0 && indent > optionIndent {
			continue
		}
		optionIndent = -1
		if section, _, ok := strings.Cut(trimmed, "]"); ok && strings.HasPrefix(section, "[") {
			if inSCDL && !found {
				lines[i] = option + "\n" + line
				found = true
			}
			inSCDL = section == "[scdl"
			continue
		}
		separator := strings.IndexAny(trimmed, "=:")
		if !inSCDL || separator < 0 {
			continue
		}
		optionIndent = indent
		if !strings.EqualFold(strings.TrimSpace(trimmed[:separator]), key) {
			continue
		}
		lines[i] = line[:indent] + option
		found = true
		for j := i + 1; j < len(lines); j++ {
			continuation := strings.TrimSpace(lines[j])
			if continuation == "" || strings.HasPrefix(continuation, "#") || strings.HasPrefix(continuation, ";") {
				continue
			}
			if len(lines[j])-len(strings.TrimLeftFunc(lines[j], unicode.IsSpace)) <= indent {
				break
			}
			lines[j] = ""
		}
	}
	if found {
		return strings.Join(lines, "\n")
	}
	if !inSCDL {
		lines = append(lines, "[scdl]")
	}
	return strings.Join(append(lines, option, ""), "\n")
}
