package engine

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

func rewriteSpotifyMigrationConfig(payload []byte, states map[string]string) ([]byte, error) {
	var doc, extra yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(payload))
	if err := decoder.Decode(&doc); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("migration requires a single YAML document")
	}
	if len(doc.Content) != 1 {
		return nil, fmt.Errorf("expected a YAML config document")
	}
	sources := migrationYAMLValue(doc.Content[0], "sources")
	if sources == nil || sources.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("expected an explicit YAML sources list")
	}
	var header struct {
		Version int `yaml:"version"`
	}
	if err := doc.Decode(&header); err != nil {
		return nil, err
	}
	updated := 0
	for _, source := range sources.Content {
		id := migrationYAMLValue(source, "id")
		if id == nil {
			continue
		}
		stateName, ok := states[strings.TrimSpace(id.Value)]
		if !ok {
			continue
		}
		adapter := migrationYAMLValue(source, "adapter")
		kind := migrationYAMLValue(adapter, "kind")
		minVersion := migrationYAMLValue(adapter, "min_version")
		sourceType := migrationYAMLValue(source, "type")
		if kind == nil || strings.TrimSpace(kind.Value) != "spotdl" || sourceType == nil || strings.TrimSpace(sourceType.Value) != "spotify" {
			return nil, fmt.Errorf("source %q requires explicit spotify type and spotdl adapter fields", id.Value)
		}
		state := migrationYAMLValue(source, "state_file")
		args := migrationYAMLValue(adapter, "extra_args")
		for _, node := range []*yaml.Node{source, adapter, kind, state, args, minVersion, sources, doc.Content[0]} {
			if node != nil && (node.Anchor != "" || node.Kind == yaml.AliasNode) {
				return nil, fmt.Errorf("source %q uses a YAML anchor or alias on a migration field", id.Value)
			}
		}
		kind.Value = "deemix"
		if minVersion != nil {
			removeMigrationAdapterField(adapter, kind, minVersion)
		}
		if state == nil {
			state = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str"}
			source.Content = append(source.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "state_file"}, state)
		}
		state.Value = stateName
		if args != nil && args.Kind == yaml.SequenceNode {
			var kept []*yaml.Node
			for i := 0; i < len(args.Content); i++ {
				arg := args.Content[i]
				switch strings.TrimSpace(arg.Value) {
				case "--headless", "--print-errors":
					if arg.Anchor != "" {
						return nil, fmt.Errorf("source %q uses a YAML anchor on a spotDL argument", id.Value)
					}
					args.HeadComment = joinMigrationComments(args.HeadComment, arg.HeadComment, arg.LineComment, arg.FootComment)
				case "--bitrate", "-b":
					// spotDL's bitrate flag is invalid for deemix. Remove its
					// separate value as well, while retaining comments.
					args.HeadComment = joinMigrationComments(args.HeadComment, arg.HeadComment, arg.LineComment, arg.FootComment)
					if !strings.Contains(arg.Value, "=") && i+1 < len(args.Content) {
						i++
						args.HeadComment = joinMigrationComments(args.HeadComment, args.Content[i].HeadComment, args.Content[i].LineComment, args.Content[i].FootComment)
					}
				default:
					if strings.HasPrefix(strings.TrimSpace(arg.Value), "--bitrate=") || strings.HasPrefix(strings.TrimSpace(arg.Value), "-b=") {
						args.HeadComment = joinMigrationComments(args.HeadComment, arg.HeadComment, arg.LineComment, arg.FootComment)
						continue
					}
					if arg.Kind == yaml.AliasNode {
						return nil, fmt.Errorf("source %q uses a YAML alias on an adapter argument", id.Value)
					}
					kept = append(kept, arg)
				}
			}
			if len(kept) == 0 {
				removeMigrationAdapterField(adapter, kind, args)
			} else {
				args.Content = kept
			}
		}
		// v2 inherits defaults.deemix. Older files need an explicit request.
		if header.Version < 2 {
			if err := ensureLegacyDeemixBitrate(adapter); err != nil {
				return nil, err
			}
		}
		updated++
	}
	if updated != len(states) {
		return nil, fmt.Errorf("could not find all selected sources in the editable YAML")
	}

	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	if err := encoder.Encode(&doc); err != nil {
		return nil, err
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func removeMigrationAdapterField(adapter, kind, value *yaml.Node) {
	for i := 0; i < len(adapter.Content); i += 2 {
		if adapter.Content[i+1] == value {
			key := adapter.Content[i]
			kind.FootComment = joinMigrationComments(kind.FootComment, key.HeadComment, key.LineComment, key.FootComment, value.HeadComment, value.LineComment, value.FootComment)
			adapter.Content = append(adapter.Content[:i], adapter.Content[i+2:]...)
			return
		}
	}
}

func migrationYAMLValue(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func ensureLegacyDeemixBitrate(adapter *yaml.Node) error {
	args := migrationYAMLValue(adapter, "extra_args")
	if args == nil {
		args = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		adapter.Content = append(adapter.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "extra_args"}, args)
	}
	if args.Kind == yaml.ScalarNode && args.Tag == "!!null" {
		args.Kind = yaml.SequenceNode
		args.Tag = "!!seq"
		args.Value = ""
		args.Content = nil
	}
	if args.Kind != yaml.SequenceNode {
		return fmt.Errorf("expected a list of adapter arguments")
	}
	for _, arg := range args.Content {
		flag, _, _ := strings.Cut(arg.Value, "=")
		if flag == "--bitrate" || strings.HasPrefix(flag, "-b") {
			return nil
		}
	}
	for _, value := range []string{"--bitrate", "320"} {
		args.Content = append(args.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
	}
	return nil
}

func joinMigrationComments(comments ...string) string {
	return strings.TrimSpace(strings.Join(comments, "\n"))
}

func readMigrationFile(path string, optional bool) (migrationFile, error) {
	result := migrationFile{path: path}
	info, err := os.Lstat(path)
	if optional && errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() {
		return result, fmt.Errorf("expected a regular file: %s", path)
	}
	result.mode = info.Mode()
	result.payload, err = os.ReadFile(path)
	return result, err
}

func applySpotifyMigration(original migrationFile, updated []byte, plans []spotifyMigrationPlan, now time.Time, out io.Writer) error {
	lockPath := original.path + ".udl-migrate.lock"
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}
	defer os.Remove(lockPath)
	if err := lock.Close(); err != nil {
		return err
	}

	inputs := []migrationFile{original}
	seen := map[string]bool{original.path: true}
	for _, p := range plans {
		if !seen[p.legacy.path] {
			inputs = append(inputs, p.legacy)
			seen[p.legacy.path] = true
		}
	}
	if err := checkMigrationInputs(inputs); err != nil {
		return err
	}
	stamp := ".bak." + now.Format("20060102T150405.000000000Z")
	for _, input := range inputs {
		if input.mode == 0 {
			continue
		}
		backup := input
		backup.path += stamp
		if err := publishMigrationState(backup); err != nil {
			return fmt.Errorf("backup failed: %w", err)
		}
		fmt.Fprintf(out, "Backup %s\n", quoteMigrationDisplay(backup.path))
	}

	var published []string
	for _, p := range plans {
		if err := os.MkdirAll(filepath.Dir(p.state.path), 0o755); err != nil {
			return rollbackMigrationStates(published, fmt.Errorf("create deemix state directory: %w", err))
		}
		if err := publishMigrationState(p.state); err != nil {
			return rollbackMigrationStates(published, fmt.Errorf("seed deemix state: %w", err))
		}
		published = append(published, p.state.path)
	}
	if err := checkMigrationInputs(inputs); err != nil {
		return rollbackMigrationStates(published, err)
	}
	if err := writeSpotifyStateAtomically(original.path, updated, original.mode.Perm()); err != nil {
		return rollbackMigrationStates(published, fmt.Errorf("replace config: %w", err))
	}
	return nil
}

func checkMigrationInputs(inputs []migrationFile) error {
	for _, input := range inputs {
		current, err := readMigrationFile(input.path, input.mode == 0)
		if err != nil {
			return err
		}
		if current.mode != input.mode || !bytes.Equal(current.payload, input.payload) {
			return fmt.Errorf("migration input changed while planning: %s", input.path)
		}
	}
	return nil
}

func publishMigrationState(file migrationFile) error {
	// Link a closed temporary file into place. Unlike Rename, Link cannot
	// replace an existing state file or backup if another writer races us.
	temp, err := os.CreateTemp(filepath.Dir(file.path), ".udl-migrate-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, writeErr := temp.Write(file.payload)
	if writeErr == nil {
		writeErr = temp.Chmod(file.mode.Perm())
	}
	if err := errors.Join(writeErr, temp.Close()); err != nil {
		return err
	}
	return os.Link(temp.Name(), file.path)
}

func rollbackMigrationStates(paths []string, cause error) error {
	for _, path := range paths {
		if err := os.Remove(path); err != nil {
			cause = errors.Join(cause, fmt.Errorf("remove unpublished migration state: %w", err))
		}
	}
	return cause
}
