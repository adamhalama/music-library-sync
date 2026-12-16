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
	folders  []appendFolder
	state    map[string]bool
}

type appendFolder struct {
	ID      string
	Path    string
	State   string
	Archive string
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
		for _, name := range []string{state + ".lock", resolved + ".lock", state + ".append.lock"} {
			if _, err := library.protectRecord(name); err != nil {
				return nil, err
			}
		}
		relative, err := appendOnlyPath(root, source)
		if err != nil {
			return nil, err
		}
		if relative != "" {
			library.folders = append(library.folders, appendFolder{source.ID, relative, resolved, resolvedArchive})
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
	if !source.Sync.AppendOnly {
		return "", nil
	}
	target, err := config.ResolveTargetDir(source.TargetDir)
	if err != nil {
		return "", fmt.Errorf("source %q target_dir: %w", source.ID, err)
	}
	relative, err := sourceRelativePath(root, target)
	if err == nil && relative != "" && relative != "." {
		relative, err = appendPathSpelling(root, relative)
	}
	if err == nil && relative == "" {
		var rootRelative string
		rootRelative, err = sourceRelativePath(target, root)
		if err == nil && rootRelative != "" {
			return "", fmt.Errorf("library root is inside append-only source %q", source.ID)
		}
	}
	if err != nil {
		return "", fmt.Errorf("append-only source %q target_dir: %w", source.ID, err)
	}
	return relative, nil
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
