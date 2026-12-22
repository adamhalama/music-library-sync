package config

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/jaa/update-downloads/internal/fileops"
	"gopkg.in/yaml.v3"
)

type LibrarySyncConfig struct {
	PublishSource string           `yaml:"publish_source,omitempty"`
	Root          string           `yaml:"root,omitempty"`
	Peer          LibraryPeer      `yaml:"peer,omitempty"`
	Syncthing     LibrarySyncthing `yaml:"syncthing,omitempty"`
	Navidrome     LibraryNavidrome `yaml:"navidrome,omitempty"`
}

type LibraryPeer struct {
	UDLPath   string `yaml:"udl_path,omitempty"`
	UDLConfig string `yaml:"udl_config,omitempty"`
	SSHHost   string `yaml:"ssh_host,omitempty"`
	Root      string `yaml:"root,omitempty"`
}

type LibrarySyncthing struct {
	FolderID   string `yaml:"folder_id,omitempty"`
	APIURL     string `yaml:"api_url,omitempty"`
	APIKeyFile string `yaml:"api_key_file,omitempty"`
}

type LibraryNavidrome struct {
	URL           string `yaml:"url,omitempty"`
	Username      string `yaml:"username,omitempty"`
	PasswordFile  string `yaml:"password_file,omitempty"`
	ScanLock      string `yaml:"scan_lock,omitempty"`
	SettleSeconds int    `yaml:"settle_seconds,omitempty"`
	ScanAfterSync bool   `yaml:"scan_after_sync,omitempty"`
}

func (cfg *LibrarySyncConfig) UnmarshalYAML(node *yaml.Node) error {
	// Keep strict decoding scoped to this block. A decode error can echo a
	// supplied value, so use a fixed diagnostic that never prints credentials.
	body, err := yaml.Marshal(node)
	if err != nil {
		return fmt.Errorf("invalid library_sync block")
	}
	type plain LibrarySyncConfig
	decoder := yaml.NewDecoder(bytes.NewReader(body))
	decoder.KnownFields(true)
	if err := decoder.Decode((*plain)(cfg)); err != nil {
		return fmt.Errorf("invalid library_sync field or value (use api_key_file and password_file for credentials)")
	}
	return nil
}

// LoadPublicationConfig uses only the named file. In particular a service
// must not inherit the interactive user's state directory or source overrides.
func LoadPublicationConfig(path string) (Config, error) {
	cfg := DefaultConfig()
	cfg.Defaults.StateDir = ""
	if resolved, err := filepath.EvalSymlinks(path); err != nil || resolved != path || !filepath.IsAbs(path) {
		return Config{}, fmt.Errorf("publication requires a canonical configuration path")
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	fc, err := parseFileConfig(payload, path)
	if err != nil {
		return Config{}, err
	}
	// Ordinary sync defaults to enabled. A server Likes job requires an
	// explicit source opt-in in addition to the publication allowlist.
	if fc.Sources != nil {
		for _, source := range *fc.Sources {
			if source.Type == SourceTypeSoundCloud && source.Enabled == nil {
				return Config{}, fmt.Errorf("SoundCloud publication requires explicit enabled: true")
			}
		}
	}
	applyFileConfig(&cfg, fc)
	normalize(&cfg)
	return cfg, nil
}

// ResolveLibrarySync expands and validates paths without opening either library.
func ResolveLibrarySync(cfg Config) (LibrarySyncConfig, error) {
	if problems := librarySyncProblems(cfg); len(problems) > 0 {
		return LibrarySyncConfig{}, &ValidationError{Problems: problems}
	}
	if cfg.LibrarySync == nil {
		return LibrarySyncConfig{}, nil
	}
	library := *cfg.LibrarySync
	library.Root, _ = ExpandPath(library.Root)
	library.Peer.Root, _ = ExpandPath(library.Peer.Root)
	library.Syncthing.APIKeyFile, _ = ExpandPath(library.Syncthing.APIKeyFile)
	library.Navidrome.PasswordFile, _ = ExpandPath(library.Navidrome.PasswordFile)
	library.Navidrome.ScanLock, _ = ExpandPath(library.Navidrome.ScanLock)
	return library, nil
}

func librarySyncProblems(cfg Config) []string {
	if cfg.LibrarySync == nil {
		return nil
	}
	library := cfg.LibrarySync
	var problems []string
	absolute := func(name, raw string) string {
		if strings.TrimSpace(raw) == "" {
			return ""
		}
		path, err := ExpandPath(raw)
		if err != nil || !filepath.IsAbs(path) {
			problems = append(problems, "library_sync."+name+" must resolve to an absolute path")
			return ""
		}
		return path
	}
	root := absolute("root", library.Root)
	peer := absolute("peer.root", library.Peer.Root)
	// Peer paths are literal single arguments. Never expand them on this host.
	for _, field := range []struct{ name, value string }{{"udl_path", library.Peer.UDLPath}, {"udl_config", library.Peer.UDLConfig}} {
		if field.value != "" && (!filepath.IsAbs(field.value) || strings.ContainsAny(field.value, "\x00\r\n") || strings.TrimSpace(field.value) != field.value) {
			problems = append(problems, "library_sync.peer."+field.name+" must be an absolute path")
		}
	}
	lock := absolute("navidrome.scan_lock", library.Navidrome.ScanLock)
	for _, raw := range []struct{ name, path string }{
		{"syncthing.api_key_file", library.Syncthing.APIKeyFile},
		{"navidrome.password_file", library.Navidrome.PasswordFile},
	} {
		path, err := ExpandPath(raw.path)
		if err == nil && path != "" {
			path, err = filepath.Abs(path)
		}
		if err != nil {
			problems = append(problems, "library_sync."+raw.name+" is invalid")
		} else if withinPath(root, path) {
			problems = append(problems, "library_sync."+raw.name+" must be outside the local library root")
		} else if info, err := os.Stat(path); err == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0) {
			problems = append(problems, "library_sync."+raw.name+" must be a regular file with no group or world permissions (use chmod 600)")
		}
	}
	state, _ := ExpandPath(cfg.Defaults.StateDir)
	if pathsOverlap(root, state) || (library.Peer.SSHHost == "" && pathsOverlap(peer, state)) {
		problems = append(problems, "library roots and defaults.state_dir must not overlap")
	}
	if library.Peer.SSHHost == "" && pathsOverlap(root, peer) {
		problems = append(problems, "local and peer library roots must not overlap")
	}
	if lock != "" && (withinPath(root, lock) || withinPath(root, lock+".sequence") ||
		(library.Peer.SSHHost == "" && (withinPath(peer, lock) || withinPath(peer, lock+".sequence")))) {
		problems = append(problems, "library_sync.navidrome.scan_lock must be outside the library roots")
	}
	if library.Navidrome.SettleSeconds < 0 || int64(library.Navidrome.SettleSeconds) > int64((1<<63-1)/1_000_000_000) {
		problems = append(problems, "library_sync.navidrome.settle_seconds must be a non-negative duration in seconds")
	}
	for _, endpoint := range []struct{ name, value string }{
		{"syncthing.api_url", library.Syncthing.APIURL},
		{"navidrome.url", library.Navidrome.URL},
	} {
		if endpoint.value == "" {
			continue
		}
		parsed, err := url.Parse(endpoint.value)
		if err != nil || validateURL(endpoint.value) != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			problems = append(problems, "library_sync."+endpoint.name+" must be an HTTP(S) base URL without credentials, query, or fragment")
		}
	}
	return problems
}

func pathsOverlap(a, b string) bool {
	return withinPath(a, b) || withinPath(b, a)
}

func withinPath(root, path string) bool {
	if root == "" || path == "" {
		return false
	}
	contains := func(root, path string) bool {
		rel, err := filepath.Rel(root, path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
		rootInfo, err := os.Stat(root)
		if err != nil {
			return false
		}
		for {
			if info, err := os.Stat(path); err == nil && os.SameFile(rootInfo, info) {
				return true
			}
			parent := filepath.Dir(path)
			if parent == path {
				return false
			}
			path = parent
		}
	}
	if contains(root, path) {
		return true
	}
	resolvedRoot, rootErr := fileops.ResolveSymlinks(root)
	resolvedPath, pathErr := fileops.ResolveSymlinks(path)
	return rootErr == nil && pathErr == nil && contains(resolvedRoot, resolvedPath)
}
