package librarysync

import (
	"context"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
)

type Difference struct {
	Path      string `json:"path"`
	LocalSize int64  `json:"local_size"`
	PeerSize  int64  `json:"peer_size"`
}

type PathVariants struct {
	Local []string `json:"local"`
	Peer  []string `json:"peer"`
}

type Status struct {
	LocalOnly       []string       `json:"local_only"`
	PeerOnly        []string       `json:"peer_only"`
	SizeDifferences []Difference   `json:"size_differences"`
	LocalConflicts  []string       `json:"local_conflicts"`
	PeerConflicts   []string       `json:"peer_conflicts"`
	Variants        []PathVariants `json:"path_variants"`
	AppendFolders   []string       `json:"append_only_folders"`
	AppendLocalOnly []string       `json:"append_only_local_only"`
	AppendPeerOnly  []string       `json:"append_only_peer_only"`
}

func (s Status) Changed() bool {
	return len(s.LocalOnly)+len(s.PeerOnly)+len(s.SizeDifferences)+len(s.LocalConflicts)+len(s.PeerConflicts)+len(s.Variants)+len(s.AppendLocalOnly)+len(s.AppendPeerOnly) > 0
}

func (l *Library) Status(ctx context.Context) (Status, error) {
	l, err := l.withPeerRecords(ctx)
	if err != nil {
		return Status{}, err
	}
	local, err := l.local.List(ctx, ".")
	if err != nil {
		return Status{}, fmt.Errorf("list local library: %w", err)
	}
	peer, err := l.peer.List(ctx, ".")
	if err != nil {
		return Status{}, fmt.Errorf("list peer library: %w", err)
	}
	isRecord := func(f File) bool { return l.state[comparisonKey(f.Path)] }
	local = slices.DeleteFunc(local, isRecord)
	peer = slices.DeleteFunc(peer, isRecord)
	sort.Slice(local, func(i, j int) bool { return local[i].Path < local[j].Path })
	sort.Slice(peer, func(i, j int) bool { return peer[i].Path < peer[j].Path })
	status := Status{AppendFolders: make([]string, 0, len(l.folders))}
	for _, folder := range l.folders {
		status.AppendFolders = append(status.AppendFolders, folder.Path)
	}
	slices.Sort(status.AppendFolders)
	status.AppendFolders = slices.Compact(status.AppendFolders)
	localFiles := make(map[string]File)
	peerFiles := make(map[string]File)
	for _, f := range local {
		if strings.Contains(comparisonKey(path.Base(f.Path)), ".sync-conflict-") {
			status.LocalConflicts = append(status.LocalConflicts, f.Path)
		}
		localFiles[f.Path] = f
	}
	for _, f := range peer {
		if strings.Contains(comparisonKey(path.Base(f.Path)), ".sync-conflict-") {
			status.PeerConflicts = append(status.PeerConflicts, f.Path)
		}
		peerFiles[f.Path] = f
	}

	variants := make(map[string]PathVariants)
	for _, f := range local {
		if l.appendOnly(f.Path) {
			if _, exists := peerFiles[f.Path]; !exists {
				status.AppendLocalOnly = append(status.AppendLocalOnly, f.Path)
			}
			continue
		}
		key := comparisonKey(f.Path)
		group := variants[key]
		group.Local = append(group.Local, f.Path)
		variants[key] = group
		if other, exists := peerFiles[f.Path]; exists && f.Size != other.Size {
			status.SizeDifferences = append(status.SizeDifferences, Difference{f.Path, f.Size, other.Size})
		}
	}
	for _, f := range peer {
		if l.appendOnly(f.Path) {
			if _, exists := localFiles[f.Path]; !exists {
				status.AppendPeerOnly = append(status.AppendPeerOnly, f.Path)
			}
			continue
		}
		key := comparisonKey(f.Path)
		group := variants[key]
		group.Peer = append(group.Peer, f.Path)
		variants[key] = group
	}
	keys := make([]string, 0, len(variants))
	for key := range variants {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		group := variants[key]
		if len(group.Local) == 0 {
			status.PeerOnly = append(status.PeerOnly, group.Peer...)
		}
		if len(group.Peer) == 0 {
			status.LocalOnly = append(status.LocalOnly, group.Local...)
		}
		if len(group.Local) > 1 || len(group.Peer) > 1 ||
			(len(group.Local) == 1 && len(group.Peer) == 1 && group.Local[0] != group.Peer[0]) {
			status.Variants = append(status.Variants, group)
		}
	}
	return status, nil
}
