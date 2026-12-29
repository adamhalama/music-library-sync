package librarysync

import (
	"fmt"
	"path/filepath"
	"sort"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/engine"
	"github.com/jaa/update-downloads/internal/fileops"
)

type Library struct {
	cfg      config.Config
	settings config.LibrarySyncConfig
	root     string
	local    filesystem
	peer     filesystem
	peerRoot string // as resolved by the peer when its policy was read
	folders  []appendFolder
	state    map[string]bool
}

type appendFolder struct {
	ID              string
	Path            string
	Exact           bool
	ConfiguredState string
	State           string
	Archive         string
}

func New(cfg config.Config) (*Library, error) {
	settings, err := config.ResolveLibrarySync(cfg)
	if err != nil {
		return nil, err
	}
	if settings.Root == "" || settings.Peer.Root == "" {
		return nil, fmt.Errorf("library_sync.root and library_sync.peer.root must be set")
	}
	var peer filesystem
	if settings.Peer.SSHHost == "" {
		peerRoot, err := fileops.ResolveSymlinks(settings.Peer.Root)
		if err != nil {
			return nil, err
		}
		peer = localFS{peerRoot}
	} else {
		if !validSSHHost(settings.Peer.SSHHost) {
			return nil, fmt.Errorf("invalid library_sync.peer.ssh_host")
		}
		peer = sshFS{settings.Peer.SSHHost, filepath.ToSlash(settings.Peer.Root), execSSH}
	}
	return newLocalLibrary(cfg, settings, peer)
}

func newLocalLibrary(cfg config.Config, settings config.LibrarySyncConfig, peer filesystem) (*Library, error) {
	if settings.Root == "" {
		return nil, fmt.Errorf("library_sync.root must be set")
	}
	root, err := fileops.ResolveSymlinks(settings.Root)
	if err != nil {
		return nil, err
	}
	library := &Library{cfg: cfg, settings: settings, root: root, local: localFS{root}, peer: peer, state: make(map[string]bool)}
	seenFolders := make(map[string]string)
	for _, source := range cfg.Sources {
		state, err := config.ResolveStateFile(cfg.Defaults.StateDir, source.StateFile)
		if err != nil {
			return nil, err
		}
		archive, err := engine.ResolveSoundCloudArchivePath(source, cfg.Defaults)
		if err != nil {
			return nil, err
		}
		resolved, err := library.protectRecord(state)
		if err != nil {
			return nil, err
		}
		resolvedArchive, err := library.protectRecord(archive)
		if err != nil {
			return nil, err
		}
		configuredState, err := filepath.Abs(state)
		if err != nil {
			return nil, err
		}
		for _, name := range []string{state + ".lock", resolved + ".lock", state + ".append.lock", resolved + ".append.lock"} {
			if _, err := library.protectRecord(name); err != nil {
				return nil, err
			}
		}
		relative, exact, err := appendOnlyFolder(settings.Root, root, source)
		if err != nil {
			return nil, err
		}
		if relative != "" {
			key := comparisonKey(relative)
			if existing, dup := seenFolders[key]; dup {
				return nil, fmt.Errorf("append-only sources %q and %q resolve to the same library folder %q", existing, source.ID, relative)
			}
			seenFolders[key] = source.ID
			library.folders = append(library.folders, appendFolder{source.ID, relative, exact, configuredState, resolved, resolvedArchive})
		}
	}
	// Process nested folders before parents, preserving the more specific
	// source's state IDs when a file belongs to both.
	sort.SliceStable(library.folders, func(i, j int) bool {
		return len(library.folders[i].Path) > len(library.folders[j].Path)
	})
	return library, nil
}

// appendOnlyPath returns the resolved library-relative source folder, or an
// empty path for sources outside the library and sources that allow deletion.
func appendOnlyPath(root string, source config.Source) (string, error) {
	relative, _, err := appendOnlyFolder(root, root, source)
	return relative, err
}

func appendOnlyFolder(configuredRoot, resolvedRoot string, source config.Source) (string, bool, error) {
	if !source.Sync.AppendOnly {
		return "", true, nil
	}
	configuredTarget, err := config.ExpandPath(source.TargetDir)
	if err != nil {
		return "", false, fmt.Errorf("source %q target_dir: %w", source.ID, err)
	}
	if configuredTarget == "" {
		return "", false, fmt.Errorf("source %q target_dir: target_dir must be set", source.ID)
	}
	if !filepath.IsAbs(configuredTarget) {
		configuredTarget, err = filepath.Abs(configuredTarget)
		if err != nil {
			return "", false, fmt.Errorf("source %q target_dir: %w", source.ID, err)
		}
	}
	target, err := fileops.ResolveRecordPath(configuredTarget)
	if err != nil {
		return "", false, fmt.Errorf("source %q target_dir: %w", source.ID, err)
	}
	lexicalRel := func(base string) (string, bool) {
		if base == "" {
			return "", false
		}
		rel, err := filepath.Rel(filepath.Clean(base), configuredTarget)
		if err != nil {
			return "", false
		}
		slash := filepath.ToSlash(rel)
		if !validRelative(slash) {
			return "", false
		}
		return slash, true
	}
	lexConfigured, inConfigured := lexicalRel(configuredRoot)
	lexResolved, inResolved := lexicalRel(resolvedRoot)

	relative, err := sourceRelativePath(resolvedRoot, target)
	if err == nil && relative != "" && relative != "." {
		relative, err = appendPathSpelling(resolvedRoot, relative)
	}
	if err == nil && relative == "" {
		if inConfigured || inResolved {
			return "", false, fmt.Errorf("append-only source %q target_dir %q resolves outside library root", source.ID, source.TargetDir)
		}
		var rootRelative string
		rootRelative, err = sourceRelativePath(target, resolvedRoot)
		if err == nil && rootRelative != "" {
			return "", false, fmt.Errorf("library root is inside append-only source %q", source.ID)
		}
	}
	if err != nil {
		return "", false, fmt.Errorf("append-only source %q target_dir: %w", source.ID, err)
	}
	if relative == "" {
		return "", true, nil
	}
	exact := (inConfigured && lexConfigured == relative) || (inResolved && lexResolved == relative)
	return relative, exact, nil
}

func (l *Library) appendFolderPolicies() []AppendFolderPolicy {
	policies := make([]AppendFolderPolicy, 0, len(l.folders))
	for _, folder := range l.folders {
		policies = append(policies, AppendFolderPolicy{
			Source: folder.ID,
			Path:   folder.Path,
			Exact:  folder.Exact,
		})
	}
	sort.Slice(policies, func(i, j int) bool {
		if policies[i].Source != policies[j].Source {
			return policies[i].Source < policies[j].Source
		}
		return policies[i].Path < policies[j].Path
	})
	return policies
}

func (l *Library) appendOnly(path string) bool {
	for _, folder := range l.folders {
		if containsPath(folder.Path, path) {
			return true
		}
	}
	return false
}

// A record outside the root can point at a track-shaped file inside it.
// Reserve both names on both sides, even before a missing target is created.
func (l *Library) protectRecord(name string) (string, error) {
	configured, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	resolved, err := fileops.ResolveRecordPath(configured)
	if err != nil {
		return "", err
	}
	for _, candidate := range []string{configured, resolved} {
		rel, err := sourceRelativePath(l.root, candidate)
		if err != nil {
			return "", err
		}
		if rel == "" {
			continue
		}
		if rel != "." {
			rel, err = appendPathSpelling(l.root, rel)
			if err != nil {
				return "", err
			}
		}
		l.state[comparisonKey(rel)] = true
	}
	return resolved, nil
}
