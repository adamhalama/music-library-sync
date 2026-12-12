package auth

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// SCDLNameFormats reads scdl's configured templates so the adapter can
// validate and pin them before launching the staged downloader.
func SCDLNameFormats(workDir string) (map[string]string, error) {
	values, err := scdlConfigValues(workDir, "name_format", "playlist_name_format")
	if err != nil {
		return nil, err
	}
	formats := make(map[string]string, len(values))
	for key, entries := range values {
		if len(entries) != 1 {
			path, _ := SCDLConfigPath(workDir)
			return nil, fmt.Errorf("%s: ambiguous scdl name format for %s", path, key)
		}
		formats["--"+strings.ReplaceAll(key, "_", "-")] = entries[0]
	}
	return formats, nil
}

// SCDLConfigPath mirrors scdl's lookup in the downloader working directory.
func SCDLConfigPath(workDir string) (string, error) {
	root, set := os.LookupEnv("XDG_CONFIG_HOME")
	if !set {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		root = filepath.Join(home, ".config")
	}
	if !filepath.IsAbs(root) {
		root = filepath.Join(workDir, root)
	}
	return filepath.Join(root, "scdl", "scdl.cfg"), nil
}

func scdlConfigValues(workDir string, keys ...string) (map[string][]string, error) {
	path, err := SCDLConfigPath(workDir)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	contents := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(data))
	scanner := bufio.NewScanner(strings.NewReader(contents))
	values := make(map[string][]string, len(keys))
	inSCDL := false
	currentKey, keyIndent := "", -1
	for scanner.Scan() {
		line := scanner.Text()
		value := strings.TrimSpace(line)
		if value == "" || strings.HasPrefix(value, "#") || strings.HasPrefix(value, ";") {
			continue
		}
		indent := len(line) - len(strings.TrimLeftFunc(line, unicode.IsSpace))
		if keyIndent >= 0 && indent > keyIndent {
			if currentKey != "" {
				entries := values[currentKey]
				entries[len(entries)-1] += "\n" + value
			}
			continue
		}
		currentKey, keyIndent = "", -1
		if section, _, ok := strings.Cut(value, "]"); ok && strings.HasPrefix(section, "[") {
			inSCDL = section == "[scdl"
			continue
		}
		if separator := strings.IndexAny(value, "=:"); inSCDL && separator >= 0 {
			keyIndent = indent
			for _, key := range keys {
				if strings.EqualFold(strings.TrimSpace(value[:separator]), key) {
					currentKey = key
					values[key] = append(values[key], strings.TrimSpace(value[separator+1:]))
					break
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read scdl config %s: %w", path, err)
	}
	return values, nil
}
