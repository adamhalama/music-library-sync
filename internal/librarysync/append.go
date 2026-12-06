package librarysync

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"time"

	"github.com/jaa/update-downloads/internal/engine"
)

type TransferItem struct {
	SourceID   string `json:"source_id"`
	ProviderID string `json:"provider_id,omitempty"`
	Direction  string `json:"direction"`
	Path       string `json:"path"`
	OtherPath  string `json:"other_path,omitempty"`
	Outcome    string `json:"outcome"`
}

type TransferReport struct {
	Copied         int            `json:"copied"`
	WouldCopy      int            `json:"would_copy"`
	AlreadyPresent int            `json:"already_present"`
	Renamed        int            `json:"renamed"`
	Collisions     int            `json:"collisions"`
	Items          []TransferItem `json:"items"`
	seen           map[transferPair]bool
}

const (
	outcomeCopy      = "copied"
	outcomeWouldCopy = "would_copy"
	outcomePresent   = "already_present"
	outcomeRename    = "renamed_elsewhere"
	outcomeCollision = "collision"
)

type transferPair struct {
	local, peer, outcome string
}

func (r *TransferReport) record(item TransferItem) {
	if item.OtherPath != "" {
		pair := transferPair{item.Path, item.OtherPath, item.Outcome}
		if item.Direction == "peer_to_local" {
			pair.local, pair.peer = pair.peer, pair.local
		}
		if r.seen[pair] {
			return
		}
		if r.seen == nil {
			r.seen = make(map[transferPair]bool)
		}
		r.seen[pair] = true
	}
	switch item.Outcome {
	case outcomeCopy:
		r.Copied++
	case outcomeWouldCopy:
		r.WouldCopy++
	case outcomePresent:
		r.AlreadyPresent++
		return
	case outcomeRename:
		r.Renamed++
	case outcomeCollision:
		r.Collisions++
	}
	r.Items = append(r.Items, item)
}

func (l *Library) HasAppendSource(sourceID string) bool {
	for _, folder := range l.folders {
		if folder.ID == sourceID {
			return true
		}
	}
	return false
}

func (l *Library) SyncAppendOnly(ctx context.Context, sourceID string, dryRun bool) (TransferReport, error) {
	var report TransferReport
	if err := l.local.Check(ctx); err != nil {
		return report, err
	}
	if err := l.peer.Check(ctx); err != nil {
		return report, fmt.Errorf("access peer library: %w", err)
	}
	root, err := os.Open(l.root)
	if err != nil {
		return report, err
	}
	defer root.Close()
	locked, err := tryLock(root)
	if err != nil {
		return report, err
	}
	if !locked {
		return report, fmt.Errorf("another append-only sync holds the library lock")
	}

	handledFolders := make(map[string]bool)
	for _, folder := range l.folders {
		if sourceID != "" && folder.ID != sourceID || handledFolders[comparisonKey(folder.Path)] || ignoredPath(folder.Path) {
			continue
		}
		ids, err := l.providerIDs(folder)
		if err != nil {
			return report, fmt.Errorf("read source %q state: %w", folder.ID, err)
		}
		local, err := l.inventory(ctx, l.local, folder.Path, handledFolders)
		if err != nil {
			return report, fmt.Errorf("list local append-only source %q: %w", folder.ID, err)
		}
		peer, err := l.inventory(ctx, l.peer, folder.Path, handledFolders)
		if err != nil {
			return report, fmt.Errorf("list peer append-only source %q: %w", folder.ID, err)
		}
		if err := transferDirection(ctx, &report, local, peer, folder, ids, "local_to_peer", dryRun); err != nil {
			return report, err
		}
		if err := transferDirection(ctx, &report, peer, local, folder, ids, "peer_to_local", dryRun); err != nil {
			return report, err
		}
		handledFolders[comparisonKey(folder.Path)] = true
	}
	return report, nil
}

func (l *Library) providerIDs(folder appendFolder) (map[string]string, error) {
	recorded, err := engine.LoadSoundCloudStatePaths(folder.State)
	if err != nil {
		return nil, err
	}
	root := l.root
	ids := make(map[string]string, len(recorded))
	for id, file := range recorded {
		if !filepath.IsAbs(file) {
			file = filepath.Join(root, filepath.FromSlash(folder.Path), file)
		}
		if relative, err := RelativePath(l.settings.Root, file); err == nil && containsPath(folder.Path, relative) {
			key := comparisonKey(relative)
			if ids[key] == "" || id < ids[key] {
				ids[key] = id
			}
		}
	}
	return ids, nil
}

type inventoryFile struct {
	File
	hash string
}

type inventory struct {
	fs     filesystem
	files  []*inventoryFile
	byName map[string][]*inventoryFile
	bySize map[int64][]*inventoryFile
}

func (l *Library) inventory(ctx context.Context, fs filesystem, folder string, handledFolders map[string]bool) (*inventory, error) {
	files, err := fs.List(ctx, folder)
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	inv := &inventory{fs: fs, byName: make(map[string][]*inventoryFile), bySize: make(map[int64][]*inventoryFile)}
	for _, file := range files {
		if l.state[comparisonKey(file.Path)] {
			continue
		}
		handled := false
		for previous := range handledFolders {
			if containsPath(previous, file.Path) {
				handled = true
				break
			}
		}
		entry := &inventoryFile{File: file}
		inv.add(entry)
		if !handled {
			inv.files = append(inv.files, entry)
		}
	}
	return inv, nil
}

func (i *inventory) add(file *inventoryFile) {
	key := comparisonKey(file.Path)
	i.byName[key] = append(i.byName[key], file)
	i.bySize[file.Size] = append(i.bySize[file.Size], file)
}

func (i *inventory) hash(ctx context.Context, file *inventoryFile) (string, error) {
	if file.hash == "" {
		sum, err := i.fs.Hash(ctx, file.Path)
		if err != nil {
			return "", fmt.Errorf("hash %q: %w", file.Path, err)
		}
		file.hash = sum
	}
	return file.hash, nil
}

func transferDirection(ctx context.Context, report *TransferReport, from, to *inventory, folder appendFolder, ids map[string]string, direction string, dryRun bool) error {
	for _, file := range from.files {
		item := TransferItem{SourceID: folder.ID, Path: file.Path, Direction: direction, ProviderID: ids[comparisonKey(file.Path)]}
		sum, err := from.hash(ctx, file)
		if err != nil {
			return err
		}
		if err := matchTransfer(ctx, to, file, sum, &item); err != nil {
			return err
		}
		if item.ProviderID == "" && item.Outcome == outcomeRename {
			item.ProviderID = ids[comparisonKey(item.OtherPath)]
		}
		if item.Outcome == "" {
			item.Outcome = outcomeWouldCopy
			if !dryRun {
				if err := stageTransfer(ctx, from.fs, to.fs, folder.Path, file.Path, sum); err != nil {
					return fmt.Errorf("transfer %s %q: %w", direction, file.Path, err)
				}
				item.Outcome = outcomeCopy
			}
			to.add(file)
		}
		report.record(item)
	}
	return nil
}

func matchTransfer(ctx context.Context, to *inventory, file *inventoryFile, sum string, item *TransferItem) error {
	candidates := to.byName[comparisonKey(file.Path)]
	for _, other := range candidates {
		otherSum, err := to.hash(ctx, other)
		if err != nil {
			return err
		}
		if otherSum != sum {
			item.Outcome, item.OtherPath = outcomeCollision, other.Path
			return nil
		}
		if other.Path == file.Path || item.Outcome == "" {
			item.Outcome, item.OtherPath = outcomeRename, other.Path
			if other.Path == file.Path {
				item.Outcome = outcomePresent
			}
		}
	}
	if item.Outcome != "" {
		return nil
	}

	// Non-regular entries are absent from listings, but still occupy the name.
	current, err := to.fs.Stat(ctx, file.Path)
	if errors.Is(err, errNotRegular) || errors.Is(err, errSymlink) || current != nil {
		item.Outcome, item.OtherPath = outcomeCollision, file.Path
		return nil
	}
	if err != nil {
		return err
	}
	for _, other := range to.bySize[file.Size] {
		otherSum, err := to.hash(ctx, other)
		if err != nil {
			return err
		}
		if otherSum == sum {
			item.Outcome, item.OtherPath = outcomeRename, other.Path
			break
		}
	}
	return nil
}

func stageTransfer(ctx context.Context, from, to filesystem, folder, relative, sum string) (err error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	stage := path.Join(folder, fmt.Sprintf(".udl-stage-transfer-%x", random))
	if err := to.Mkdir(ctx, folder, true); err != nil {
		return err
	}
	if err := to.Mkdir(ctx, stage, false); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if cleanupErr := to.RemoveStage(cleanup, stage); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove transfer staging directory: %w", cleanupErr))
		}
	}()

	payload := path.Join(stage, "payload")
	reader, writer := io.Pipe()
	readDone := make(chan error, 1)
	go func() {
		err := from.Read(ctx, relative, writer)
		_ = writer.CloseWithError(err)
		readDone <- err
	}()
	writeErr := to.Write(ctx, payload, reader)
	_ = reader.Close()
	if err := errors.Join(writeErr, <-readDone); err != nil {
		return err
	}
	received, err := to.Hash(ctx, payload)
	if err != nil {
		return err
	}
	if received != sum {
		return fmt.Errorf("staged file failed SHA-256 verification")
	}
	if err := to.Mkdir(ctx, path.Dir(relative), true); err != nil {
		return err
	}
	return to.Link(ctx, payload, relative)
}
