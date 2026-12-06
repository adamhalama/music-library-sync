package librarysync

import (
	"fmt"
	"path/filepath"
	"sort"

	"github.com/jaa/update-downloads/internal/config"
	"github.com/jaa/update-downloads/internal/fileops"
)

type Library struct {
	settings config.LibrarySyncConfig
	root     string
	local    filesystem
	peer     filesystem
	folders  []appendFolder
	state    map[string]bool
}

type appendFolder struct {
	ID    string
	Path  string
	State string
}

func New(cfg config.Config) (*Library, error) {
	settings, err := config.ResolveLibrarySync(cfg)
	if err != nil {
		return nil, err
	}
	if settings.Root == "" || settings.Peer.Root == "" {
		return nil, fmt.Errorf("library_sync.root and library_sync.peer.root must be set")
	}
	root, err := fileops.ResolveSymlinks(settings.Root)
	if err != nil {
		return nil, err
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
	library := &Library{settings: settings, root: root, local: localFS{root}, peer: peer, state: make(map[string]bool)}
	for _, source := range cfg.Sources {
		state, err := config.ResolveStateFile(cfg.Defaults.StateDir, source.StateFile)
		if err != nil {
			return nil, err
		}
		archive, err := config.ResolveArchiveFile(cfg.Defaults.StateDir, cfg.Defaults.ArchiveFile, source.ID)
		if err != nil {
			return nil, err
		}
		for _, path := range []string{state, archive} {
			if rel, err := RelativePath(root, path); err == nil {
				library.state[comparisonKey(rel)] = true
			}
		}
		relative, err := appendOnlyPath(root, source)
		if err != nil {
			return nil, err
		}
		if relative != "" {
			library.folders = append(library.folders, appendFolder{source.ID, relative, state})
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
