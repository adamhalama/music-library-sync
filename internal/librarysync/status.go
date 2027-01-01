package librarysync

import (
	"cmp"
	"context"
	"fmt"
	"maps"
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

// StatusFinding describes one file or download record. Side is local or peer.
type StatusFinding struct {
	Kind       string `json:"kind"`
	Side       string `json:"side,omitempty"`
	SourceID   string `json:"source_id,omitempty"`
	Path       string `json:"path,omitempty"`
	ProviderID string `json:"provider_id,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

type PathVariants struct {
	Local []string `json:"local"`
	Peer  []string `json:"peer"`
}

// Status separates problems from notes. Notes have no safe automatic fix, so
// only a deep check treats them as differences.
type Status struct {
	Deep               bool            `json:"deep,omitempty"`
	LocalOnly          []string        `json:"local_only"`
	PeerOnly           []string        `json:"peer_only"`
	SizeDifferences    []Difference    `json:"size_differences"`
	ContentDifferences []string        `json:"content_differences,omitempty"`
	LocalConflicts     []string        `json:"local_conflicts"`
	PeerConflicts      []string        `json:"peer_conflicts"`
	Variants           []PathVariants  `json:"path_variants"`
	AppendFolders      []string        `json:"append_only_folders"`
	AppendLocalOnly    []string        `json:"append_only_local_only"`
	AppendPeerOnly     []string        `json:"append_only_peer_only"`
	Problems           []StatusFinding `json:"problems,omitempty"`
	Notes              []StatusFinding `json:"notes,omitempty"`
}

func (s Status) Changed() bool {
	return len(s.LocalOnly)+len(s.PeerOnly)+len(s.SizeDifferences)+len(s.ContentDifferences)+
		len(s.LocalConflicts)+len(s.PeerConflicts)+len(s.Variants)+
		len(s.AppendLocalOnly)+len(s.AppendPeerOnly)+len(s.Problems) > 0 ||
		s.Deep && len(s.Notes) > 0
}

// Status compares both libraries. A deep check also hashes every visible file.
func (l *Library) Status(ctx context.Context, deep bool) (Status, error) {
	l, peerRec, err := l.withPeerPolicy(ctx)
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
	status := Status{
		Deep:          deep,
		AppendFolders: make([]string, 0, len(l.folders)),
	}
	for _, folder := range l.folders {
		status.AppendFolders = append(status.AppendFolders, folder.Path)
	}
	slices.Sort(status.AppendFolders)
	status.AppendFolders = slices.Compact(status.AppendFolders)
	localFiles := make(map[string]File, len(local))
	peerFiles := make(map[string]File, len(peer))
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
			if other, exists := peerFiles[f.Path]; !exists {
				status.AppendLocalOnly = append(status.AppendLocalOnly, f.Path)
			} else if f.Size != other.Size {
				status.SizeDifferences = append(status.SizeDifferences, Difference{f.Path, f.Size, other.Size})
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

	if err := l.checkRecords(ctx, &status, peerRec, localFiles, peerFiles); err != nil {
		return Status{}, err
	}
	if deep {
		if err := l.compareContent(ctx, &status, local, peer, peerFiles); err != nil {
			return Status{}, err
		}
	}
	return status, nil
}

const (
	kindUnreadable  = "unreadable"
	kindUnresolved  = "unresolved record"
	kindMissingFile = "missing file"
	kindConflict    = "conflicting records"
	kindNoRecord    = "no record"
	kindArchiveOnly = "archive only"
	kindIDMissing   = "id not recorded"
)

func (l *Library) checkRecords(ctx context.Context, status *Status, peerRec recordPeer, localFiles, peerFiles map[string]File) error {
	for i, folder := range l.folders {
		if ignoredPath(folder.Path) {
			continue
		}
		localIDs, localErr := AppendOnlyIDs(l.cfg, folder.ID)
		peerIDs, peerErr := peerRec.ids(ctx, folder.ID)
		if isTransportError(peerErr) {
			return peerErr
		}
		problem := func(finding StatusFinding) {
			finding.SourceID = folder.ID
			status.Problems = append(status.Problems, finding)
		}
		note := func(finding StatusFinding) {
			finding.SourceID = folder.ID
			status.Notes = append(status.Notes, finding)
		}
		sides := []struct {
			name  string
			ids   IDsResponse
			err   error
			files map[string]File
		}{{"local", localIDs, localErr, localFiles}, {"peer", peerIDs, peerErr, peerFiles}}
		for _, side := range sides {
			if side.err != nil {
				problem(StatusFinding{Kind: kindUnreadable, Side: side.name, Detail: side.err.Error()})
				continue
			}
			for _, id := range side.ids.Unresolved {
				problem(StatusFinding{Kind: kindUnresolved, Side: side.name, ProviderID: id})
			}
			for _, id := range side.ids.ArchiveOnly {
				note(StatusFinding{Kind: kindArchiveOnly, Side: side.name, ProviderID: id})
			}
			for name, mapping := range side.ids.Paths {
				_, exists := side.files[name]
				switch {
				case mapping.Reason == "protected":
				case mapping.Reason != "":
					problem(StatusFinding{Kind: kindUnresolved, Side: side.name, Path: name, Detail: mapping.Reason})
				case !exists:
					problem(StatusFinding{Kind: kindMissingFile, Side: side.name, Path: name, ProviderID: mapping.ProviderID})
				}
			}
		}
		// A failed lookup is not an empty record.
		if localErr != nil || peerErr != nil {
			continue
		}

		peerByName, peerByID := make(map[string]string), make(map[string]string)
		for name, mapping := range peerIDs.Paths {
			if mapping.ProviderID != "" {
				peerByName[comparisonKey(name)], peerByID[mapping.ProviderID] = mapping.ProviderID, name
			}
		}
		conflicted := make(map[string]bool)
		for name, mapping := range localIDs.Paths {
			if mapping.ProviderID == "" {
				continue
			}
			if other := peerByName[comparisonKey(name)]; other != "" && other != mapping.ProviderID {
				conflicted[comparisonKey(name)] = true
				problem(StatusFinding{Kind: kindConflict, Path: name, ProviderID: mapping.ProviderID, Detail: "the peer records ID " + other + " for this path"})
			}
			if other := peerByID[mapping.ProviderID]; other != "" && other != name {
				conflicted[comparisonKey(name)], conflicted[comparisonKey(other)] = true, true
				problem(StatusFinding{Kind: kindConflict, Path: name, ProviderID: mapping.ProviderID, Detail: fmt.Sprintf("the peer records this ID for %q", other)})
			}
		}

		visible := maps.Clone(localFiles)
		maps.Copy(visible, peerFiles)
		for name := range visible {
			// Folders are sorted so that a nested source comes before its parent.
			nested := slices.ContainsFunc(l.folders[:i], func(f appendFolder) bool { return containsPath(f.Path, name) })
			a, b := localIDs.Paths[name], peerIDs.Paths[name]
			if nested || !containsPath(folder.Path, name) || a.Reason != "" || b.Reason != "" || conflicted[comparisonKey(name)] {
				continue
			}
			id := cmp.Or(a.ProviderID, b.ProviderID)
			if id == "" {
				note(StatusFinding{Kind: kindNoRecord, Path: name})
				continue
			}
			for _, side := range sides {
				if _, exists := side.files[name]; exists && !side.ids.Paths[name].Archived {
					note(StatusFinding{Kind: kindIDMissing, Side: side.name, Path: name, ProviderID: id})
				}
			}
		}
	}
	for _, findings := range [][]StatusFinding{status.Problems, status.Notes} {
		slices.SortFunc(findings, func(a, b StatusFinding) int {
			return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.SourceID, b.SourceID), cmp.Compare(a.Path, b.Path),
				cmp.Compare(a.ProviderID, b.ProviderID), cmp.Compare(a.Side, b.Side))
		})
	}
	return nil
}

func (l *Library) compareContent(ctx context.Context, status *Status, local, peer []File, peerFiles map[string]File) error {
	hash := func(side string, fs filesystem, files []File) (map[string]string, error) {
		paths := make([]string, len(files))
		for i, file := range files {
			paths[i] = file.Path
		}
		hashes, failed, err := fs.HashMany(ctx, paths)
		if err != nil {
			return nil, fmt.Errorf("hash %s library: %w", side, err)
		}
		for _, name := range paths {
			if err := failed[name]; err != nil {
				status.Problems = append(status.Problems, StatusFinding{Kind: kindUnreadable, Side: side, Path: name, Detail: err.Error()})
			}
		}
		return hashes, nil
	}
	localHashes, err := hash("local", l.local, local)
	if err != nil {
		return err
	}
	peerHashes, err := hash("peer", l.peer, peer)
	if err != nil {
		return err
	}
	for _, file := range local {
		a, b := localHashes[file.Path], peerHashes[file.Path]
		if a != "" && b != "" && a != b && file.Size == peerFiles[file.Path].Size {
			status.ContentDifferences = append(status.ContentDifferences, file.Path)
		}
	}
	return nil
}
