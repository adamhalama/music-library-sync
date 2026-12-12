package config

import (
	"bytes"
	"fmt"
	"os"
	"strings"

	"github.com/jaa/update-downloads/internal/fileops"
	"gopkg.in/yaml.v3"
)

var (
	replaceTempFile    = fileops.ReplaceFileSafely
	createEditorDirAll = os.MkdirAll
)

func LoadSingleFile(path string) (Config, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return Config{}, fmt.Errorf("config file path must be set")
	}
	payload, err := os.ReadFile(trimmed)
	if err != nil {
		return Config{}, fmt.Errorf("read config file %s: %w", trimmed, err)
	}
	return ParseSingleFile(trimmed, payload)
}

func ParseSingleFile(path string, payload []byte) (Config, error) {
	cfg := DefaultConfig()
	fc, err := parseFileConfig(payload, path)
	if err != nil {
		return Config{}, err
	}
	applyFileConfig(&cfg, fc)
	normalize(&cfg)
	return cfg, nil
}

func MarshalCanonical(cfg Config) ([]byte, error) {
	normalized := cfg
	normalized.Sources = append([]Source{}, cfg.Sources...)
	normalize(&normalized)
	return encodeYAML(normalized)
}

func encodeYAML(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(value); err != nil {
		_ = encoder.Close()
		return nil, fmt.Errorf("encode config yaml: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return nil, fmt.Errorf("finalize config yaml: %w", err)
	}
	return buf.Bytes(), nil
}

// FileEdit captures the file opened by the editor. A nil Original means
// first-run setup and must never overwrite a file created in the meantime.
type FileEdit struct {
	Original        []byte
	Reset           bool  // user confirmed replacing an unparseable file
	SourcePositions []int // original one-based positions, zero for new sources
}

func (e FileEdit) YAML(path string, cfg Config) ([]byte, error) {
	if e.Original == nil || e.Reset {
		return MarshalCanonical(cfg)
	}
	before, err := ParseSingleFile(path, e.Original)
	if err != nil {
		return nil, err
	}
	return editYAML(e.Original, before, cfg, e.SourcePositions)
}

func (e *FileEdit) Save(path string, cfg Config) (string, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return "", fmt.Errorf("config file path must be set")
	}
	if info, statErr := os.Stat(trimmed); statErr == nil && info.IsDir() {
		return "", fmt.Errorf("config file path is a directory: %s", trimmed)
	} else if statErr != nil && !os.IsNotExist(statErr) {
		return "", fmt.Errorf("inspect config file path %s: %w", trimmed, statErr)
	}
	payload, err := e.YAML(trimmed, cfg)
	if err != nil {
		return "", err
	}
	if err := EnsureConfigDir(trimmed); err != nil {
		return "", err
	}
	stateDir, err := ExpandPath(cfg.Defaults.StateDir)
	if err != nil {
		return "", fmt.Errorf("resolve state directory: %w", err)
	}
	if strings.TrimSpace(stateDir) == "" {
		return "", fmt.Errorf("resolve state directory: defaults.state_dir must be set")
	}
	if err := createEditorDirAll(stateDir, 0o755); err != nil {
		return "", fmt.Errorf("create state directory %s: %w", stateDir, err)
	}

	if err := publishConfig(trimmed, e.Original, payload, nil); err != nil {
		return "", err
	}
	e.Original, e.Reset = payload, false
	return stateDir, nil
}

func WriteTemplate(path string, original []byte) error {
	return publishConfig(path, original, []byte(DefaultTemplate()), nil)
}

// SaveSingleFile retains the package API for callers that do not need an
// editor snapshot. Existing files are still protected by their initial bytes.
func SaveSingleFile(path string, cfg Config) (string, error) {
	var original []byte
	if payload, err := os.ReadFile(path); err == nil {
		original = payload
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return (&FileEdit{Original: original}).Save(path, cfg)
}

func ResetSingleFile(path string, cfg Config) (string, error) {
	original, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return (&FileEdit{Original: original, Reset: true}).Save(path, cfg)
}
