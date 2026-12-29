package librarysync

import (
	"context"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
)

type StatusOptions struct {
	Deep bool
}

type Difference struct {
	Path      string `json:"path"`
	LocalSize int64  `json:"local_size"`
	PeerSize  int64  `json:"peer_size"`
}

type ContentDifference struct {
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	LocalSHA256 string `json:"local_sha256"`
	PeerSHA256  string `json:"peer_sha256"`
}

type UnreadableFile struct {
	Side  string `json:"side"`
	Path  string `json:"path"`
	Error string `json:"error"`
}

type MissingRecordedTrack struct {
	SourceID   string `json:"source_id"`
	Path       string `json:"path"`
	ProviderID string `json:"provider_id,omitempty"`
	Side       string `json:"side"`
}

type RecordIssue struct {
	SourceID   string `json:"source_id"`
	Side       string `json:"side"`
	Path       string `json:"path,omitempty"`
	ProviderID string `json:"provider_id,omitempty"`
	Kind       string `json:"kind"`
	Detail     string `json:"detail,omitempty"`
}

type ArchiveOnlyID struct {
	SourceID   string `json:"source_id"`
	Side       string `json:"side"`
	ProviderID string `json:"provider_id"`
}

type MissingMapping struct {
	SourceID   string `json:"source_id"`
	Path       string `json:"path"`
	ProviderID string `json:"provider_id"`
	MissingOn  string `json:"missing_on"`
}

type PathVariants struct {
	Local []string `json:"local"`
	Peer  []string `json:"peer"`
}

type Status struct {
	Deep               bool                   `json:"deep,omitempty"`
	LocalOnly          []string               `json:"local_only"`
	PeerOnly           []string               `json:"peer_only"`
	SizeDifferences    []Difference           `json:"size_differences"`
	ContentDifferences []ContentDifference    `json:"content_differences,omitempty"`
	UnreadableFiles    []UnreadableFile       `json:"unreadable_files,omitempty"`
	LocalConflicts     []string               `json:"local_conflicts"`
	PeerConflicts      []string               `json:"peer_conflicts"`
	Variants           []PathVariants         `json:"path_variants"`
	AppendFolders      []string               `json:"append_only_folders"`
	AppendLocalOnly    []string               `json:"append_only_local_only"`
	AppendPeerOnly     []string               `json:"append_only_peer_only"`
	MissingRecorded    []MissingRecordedTrack `json:"missing_recorded,omitempty"`
	RecordIssues       []RecordIssue          `json:"record_issues,omitempty"`
	UnmappedFiles      []string               `json:"unmapped_files,omitempty"`
	ArchiveOnly        []ArchiveOnlyID        `json:"archive_only,omitempty"`
	MissingMappings    []MissingMapping       `json:"missing_mappings,omitempty"`
}

func (s Status) Changed() bool {
	if len(s.LocalOnly)+len(s.PeerOnly)+len(s.SizeDifferences)+
		len(s.LocalConflicts)+len(s.PeerConflicts)+len(s.Variants)+
		len(s.AppendLocalOnly)+len(s.AppendPeerOnly)+
		len(s.MissingRecorded)+len(s.RecordIssues) > 0 {
		return true
	}
	if s.Deep {
		return len(s.ContentDifferences)+len(s.UnreadableFiles)+
			len(s.UnmappedFiles)+len(s.ArchiveOnly)+len(s.MissingMappings) > 0
	}
	return false
}

func (l *Library) Status(ctx context.Context) (Status, error) {
	return l.StatusWithOptions(ctx, StatusOptions{})
}

func (l *Library) StatusWithOptions(ctx context.Context, opts StatusOptions) (Status, error) {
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
		Deep:          opts.Deep,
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

	// Inspect append-only source records on both sides.
	if err := l.inspectStatusRecords(ctx, &status, peerRec, local, peer, localFiles, peerFiles); err != nil {
		return Status{}, err
	}

	if opts.Deep {
		if err := l.inspectDeepHashes(ctx, &status, local, peer, localFiles, peerFiles); err != nil {
			return Status{}, err
		}
	}

	return status, nil
}

func (l *Library) inspectStatusRecords(ctx context.Context, status *Status, peerRec recordPeer, local, peer []File, localFiles, peerFiles map[string]File) error {
	handledFolders := make(map[string]bool)
	for _, folder := range l.folders {
		if handledFolders[comparisonKey(folder.Path)] || ignoredPath(folder.Path) {
			continue
		}
		localResp, localErr := AppendOnlyIDs(l.cfg, folder.ID)
		peerResp, peerErr := peerRec.ids(ctx, folder.ID)
		if isTransportError(peerErr) {
			return peerErr
		}
		if localErr != nil {
			status.RecordIssues = append(status.RecordIssues, RecordIssue{
				SourceID: folder.ID, Side: "local", Kind: "error", Detail: localErr.Error(),
			})
		}
		if peerErr != nil {
			status.RecordIssues = append(status.RecordIssues, RecordIssue{
				SourceID: folder.ID, Side: "peer", Kind: "error", Detail: peerErr.Error(),
			})
		}

		for _, id := range localResp.Unresolved {
			status.RecordIssues = append(status.RecordIssues, RecordIssue{
				SourceID: folder.ID, Side: "local", ProviderID: id, Kind: "unresolved",
			})
		}
		for _, id := range peerResp.Unresolved {
			status.RecordIssues = append(status.RecordIssues, RecordIssue{
				SourceID: folder.ID, Side: "peer", ProviderID: id, Kind: "unresolved",
			})
		}
		for _, id := range localResp.ArchiveOnly {
			status.ArchiveOnly = append(status.ArchiveOnly, ArchiveOnlyID{
				SourceID: folder.ID, Side: "local", ProviderID: id,
			})
		}
		for _, id := range peerResp.ArchiveOnly {
			status.ArchiveOnly = append(status.ArchiveOnly, ArchiveOnlyID{
				SourceID: folder.ID, Side: "peer", ProviderID: id,
			})
		}

		localByPath := make(map[string]ProviderMapping)
		localByID := make(map[string]string)
		for p, m := range localResp.Paths {
			if m.Reason == "protected" {
				continue
			}
			localByPath[p] = m
			if m.Reason != "" {
				status.RecordIssues = append(status.RecordIssues, RecordIssue{
					SourceID: folder.ID, Side: "local", Path: p, Kind: m.Reason,
				})
			} else if m.ProviderID != "" {
				localByID[m.ProviderID] = p
			}
		}

		peerByPath := make(map[string]ProviderMapping)
		peerByID := make(map[string]string)
		for p, m := range peerResp.Paths {
			if m.Reason == "protected" {
				continue
			}
			peerByPath[p] = m
			if m.Reason != "" {
				status.RecordIssues = append(status.RecordIssues, RecordIssue{
					SourceID: folder.ID, Side: "peer", Path: p, Kind: m.Reason,
				})
			} else if m.ProviderID != "" {
				peerByID[m.ProviderID] = p
			}
		}

		// Recorded tracks whose file is missing on disk.
		recordedPaths := make(map[string]bool)
		for p, m := range localByPath {
			if m.ProviderID != "" {
				recordedPaths[p] = true
			}
		}
		for p, m := range peerByPath {
			if m.ProviderID != "" {
				recordedPaths[p] = true
			}
		}
		sortedRecorded := make([]string, 0, len(recordedPaths))
		for p := range recordedPaths {
			sortedRecorded = append(sortedRecorded, p)
		}
		sort.Strings(sortedRecorded)
		for _, p := range sortedRecorded {
			lm, hasLocalMap := localByPath[p]
			pm, hasPeerMap := peerByPath[p]
			localMissing := hasLocalMap && lm.ProviderID != "" && !hasFile(localFiles, p)
			peerMissing := hasPeerMap && pm.ProviderID != "" && !hasFile(peerFiles, p)
			switch {
			case localMissing && peerMissing:
				id := lm.ProviderID
				if pm.ProviderID != id {
					id = lm.ProviderID + "/" + pm.ProviderID
				}
				status.MissingRecorded = append(status.MissingRecorded, MissingRecordedTrack{
					SourceID: folder.ID, Path: p, ProviderID: id, Side: "both",
				})
			case localMissing:
				status.MissingRecorded = append(status.MissingRecorded, MissingRecordedTrack{
					SourceID: folder.ID, Path: p, ProviderID: lm.ProviderID, Side: "local",
				})
			case peerMissing:
				status.MissingRecorded = append(status.MissingRecorded, MissingRecordedTrack{
					SourceID: folder.ID, Path: p, ProviderID: pm.ProviderID, Side: "peer",
				})
			}
		}

		// Cross-side record conflicts when both lookups succeeded.
		if localErr == nil && peerErr == nil {
			localByKey := make(map[string]struct {
				path string
				m    ProviderMapping
			})
			for p, m := range localByPath {
				if m.ProviderID != "" {
					localByKey[comparisonKey(p)] = struct {
						path string
						m    ProviderMapping
					}{p, m}
				}
			}
			conflictPaths := make(map[string]bool)
			for p, pm := range peerByPath {
				if pm.ProviderID == "" {
					continue
				}
				if lm, ok := localByKey[comparisonKey(p)]; ok {
					if lm.m.ProviderID != pm.ProviderID {
						conflictPaths[p] = true
						status.RecordIssues = append(status.RecordIssues, RecordIssue{
							SourceID: folder.ID, Side: "both", Path: p, Kind: "conflict",
							Detail: fmt.Sprintf("local ID %s != peer ID %s", lm.m.ProviderID, pm.ProviderID),
						})
					}
				}
			}
			for id, lp := range localByID {
				if pp, ok := peerByID[id]; ok && lp != pp {
					status.RecordIssues = append(status.RecordIssues, RecordIssue{
						SourceID: folder.ID, Side: "both", ProviderID: id, Kind: "conflict",
						Detail: fmt.Sprintf("local %q != peer %q", lp, pp),
					})
				}
			}

			// Visible files in this source folder (excluding previously handled nested folders).
			folderPaths := make(map[string]bool)
			addVisible := func(files []File) {
				for _, f := range files {
					if !containsPath(folder.Path, f.Path) {
						continue
					}
					alreadyHandled := false
					for prev := range handledFolders {
						if containsPath(prev, f.Path) {
							alreadyHandled = true
							break
						}
					}
					if !alreadyHandled {
						folderPaths[f.Path] = true
					}
				}
			}
			addVisible(local)
			addVisible(peer)
			sortedFolderPaths := make([]string, 0, len(folderPaths))
			for p := range folderPaths {
				sortedFolderPaths = append(sortedFolderPaths, p)
			}
			sort.Strings(sortedFolderPaths)

			for _, p := range sortedFolderPaths {
				if conflictPaths[p] {
					continue
				}
				lm, pm := localByPath[p], peerByPath[p]
				if lm.Reason != "" || pm.Reason != "" {
					continue
				}
				onLocal, onPeer := hasFile(localFiles, p), hasFile(peerFiles, p)
				switch {
				case lm.ProviderID == "" && pm.ProviderID == "":
					status.UnmappedFiles = append(status.UnmappedFiles, p)
				case lm.ProviderID != "" && pm.ProviderID == "":
					if onPeer {
						status.MissingMappings = append(status.MissingMappings, MissingMapping{
							SourceID: folder.ID, Path: p, ProviderID: lm.ProviderID, MissingOn: "peer",
						})
					}
				case pm.ProviderID != "" && lm.ProviderID == "":
					if onLocal {
						status.MissingMappings = append(status.MissingMappings, MissingMapping{
							SourceID: folder.ID, Path: p, ProviderID: pm.ProviderID, MissingOn: "local",
						})
					}
				case lm.ProviderID == pm.ProviderID:
					switch {
					case !lm.Archived && !pm.Archived:
						status.MissingMappings = append(status.MissingMappings, MissingMapping{
							SourceID: folder.ID, Path: p, ProviderID: lm.ProviderID, MissingOn: "both",
						})
					case !lm.Archived:
						status.MissingMappings = append(status.MissingMappings, MissingMapping{
							SourceID: folder.ID, Path: p, ProviderID: lm.ProviderID, MissingOn: "local",
						})
					case !pm.Archived:
						status.MissingMappings = append(status.MissingMappings, MissingMapping{
							SourceID: folder.ID, Path: p, ProviderID: lm.ProviderID, MissingOn: "peer",
						})
					}
				}
			}
		}

		handledFolders[comparisonKey(folder.Path)] = true
	}

	sort.Strings(status.UnmappedFiles)
	sort.Slice(status.RecordIssues, func(i, j int) bool {
		a, b := status.RecordIssues[i], status.RecordIssues[j]
		if a.SourceID != b.SourceID {
			return a.SourceID < b.SourceID
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.ProviderID != b.ProviderID {
			return a.ProviderID < b.ProviderID
		}
		if a.Side != b.Side {
			return a.Side < b.Side
		}
		return a.Kind < b.Kind
	})
	return nil
}

func (l *Library) inspectDeepHashes(ctx context.Context, status *Status, local, peer []File, localFiles, peerFiles map[string]File) error {
	localPaths := make([]string, len(local))
	for i, f := range local {
		localPaths[i] = f.Path
	}
	peerPaths := make([]string, len(peer))
	for i, f := range peer {
		peerPaths[i] = f.Path
	}

	localHashes, localErrs, err := l.local.HashMany(ctx, localPaths)
	if err != nil {
		return fmt.Errorf("hash local library: %w", err)
	}
	peerHashes, peerErrs, err := l.peer.HashMany(ctx, peerPaths)
	if err != nil {
		return fmt.Errorf("hash peer library: %w", err)
	}

	for _, p := range localPaths {
		if ferr, ok := localErrs[p]; ok {
			status.UnreadableFiles = append(status.UnreadableFiles, UnreadableFile{
				Side: "local", Path: p, Error: ferr.Error(),
			})
		}
	}
	for _, p := range peerPaths {
		if ferr, ok := peerErrs[p]; ok {
			status.UnreadableFiles = append(status.UnreadableFiles, UnreadableFile{
				Side: "peer", Path: p, Error: ferr.Error(),
			})
		}
	}

	for _, f := range local {
		other, ok := peerFiles[f.Path]
		if !ok || f.Size != other.Size {
			continue
		}
		lh, lok := localHashes[f.Path]
		ph, pok := peerHashes[f.Path]
		if lok && pok && lh != ph {
			status.ContentDifferences = append(status.ContentDifferences, ContentDifference{
				Path:        f.Path,
				Size:        f.Size,
				LocalSHA256: lh,
				PeerSHA256:  ph,
			})
		}
	}
	return nil
}

func hasFile(m map[string]File, p string) bool {
	_, ok := m[p]
	return ok
}
