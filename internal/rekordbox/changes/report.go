package changes

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/jaa/update-downloads/internal/rekordbox/bridge"
)

type Report struct {
	SinceLocalUpdateCount int64                  `json:"since_local_update_count"`
	ToLocalUpdateCount    int64                  `json:"to_local_update_count"`
	Tables                map[string][]RowChange `json:"tables"`
	Files                 []FileChange           `json:"files"`
}

type RowChange struct {
	UUID          string `json:"uuid"`
	Kind          string `json:"kind"`
	CounterCaught bool   `json:"counter_caught"`
	BeforeUSN     *int64 `json:"before_local_usn"`
	AfterUSN      *int64 `json:"after_local_usn"`
	Tombstoned    bool   `json:"tombstoned"`
}

type FileChange struct {
	Path           string `json:"path"`
	Kind           string `json:"kind"`
	CounterTracked bool   `json:"counter_tracked"`
}

func Compare(before, after bridge.LibrarySnapshot) (Report, error) {
	for _, snapshot := range []bridge.LibrarySnapshot{before, after} {
		if snapshot.Version != bridge.SnapshotVersion {
			return Report{}, fmt.Errorf("unsupported Rekordbox snapshot version %d; take new snapshots", snapshot.Version)
		}
		if snapshot.SchemaSHA256 == "" || snapshot.Tables == nil || snapshot.ANLZ == nil {
			return Report{}, fmt.Errorf("incomplete Rekordbox snapshot; take new snapshots")
		}
	}
	if before.SchemaSHA256 != after.SchemaSHA256 {
		return Report{}, fmt.Errorf("Rekordbox schema fingerprint differs; compare snapshots with the same database schema")
	}
	report := Report{
		SinceLocalUpdateCount: before.LocalUpdateCount,
		ToLocalUpdateCount:    after.LocalUpdateCount,
		Tables:                make(map[string][]RowChange),
		Files:                 []FileChange{},
	}
	if len(before.Tables) != len(after.Tables) {
		return Report{}, fmt.Errorf("Rekordbox snapshots list different tables; take new snapshots")
	}
	for table, old := range before.Tables {
		current, ok := after.Tables[table]
		if !ok || old.Rows == nil || current.Rows == nil {
			return Report{}, fmt.Errorf("Rekordbox snapshot is missing rows for %s; take new snapshots", table)
		}
		rows := []RowChange{}
		for _, uuid := range sortedKeys(old.Rows, current.Rows) {
			prev, had := old.Rows[uuid]
			next, has := current.Rows[uuid]
			var kind string
			switch {
			case !has || (next.Deleted && (!had || !prev.Deleted)):
				kind = "deleted"
			case !had:
				kind = "added"
			case prev.Hash != next.Hash || prev.Deleted != next.Deleted:
				kind = "changed"
			default:
				continue
			}
			caught := has && next.LocalUSN != nil &&
				*next.LocalUSN > before.LocalUpdateCount &&
				*next.LocalUSN <= after.LocalUpdateCount &&
				(prev.LocalUSN == nil || *next.LocalUSN > *prev.LocalUSN)
			rows = append(rows, RowChange{
				UUID: uuid, Kind: kind, CounterCaught: caught,
				BeforeUSN: prev.LocalUSN, AfterUSN: next.LocalUSN, Tombstoned: next.Deleted,
			})
		}
		report.Tables[table] = rows
	}
	beforeFiles := files(before)
	afterFiles := files(after)
	for _, path := range sortedKeys(beforeFiles, afterFiles) {
		prev, had := beforeFiles[path]
		next, has := afterFiles[path]
		switch {
		case !has:
			report.Files = append(report.Files, FileChange{Path: path, Kind: "deleted"})
		case !had:
			report.Files = append(report.Files, FileChange{Path: path, Kind: "added"})
		case prev != next:
			report.Files = append(report.Files, FileChange{Path: path, Kind: "changed"})
		}
	}
	return report, nil
}

func files(snapshot bridge.LibrarySnapshot) map[string]string {
	result := make(map[string]string, len(snapshot.ANLZ)+1)
	for path, hash := range snapshot.ANLZ {
		result["share/"+path] = hash
	}
	if snapshot.MasterPlaylistsSHA256 != "" {
		result["masterPlaylists6.xml"] = snapshot.MasterPlaylistsSHA256
	}
	return result
}

func sortedKeys[V any](before, after map[string]V) []string {
	keys := make([]string, 0, len(before))
	for key := range before {
		keys = append(keys, key)
	}
	for key := range after {
		if _, ok := before[key]; !ok {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

func Load(path string) (bridge.LibrarySnapshot, error) {
	var snapshot bridge.LibrarySnapshot
	data, err := os.ReadFile(path)
	if err != nil {
		return snapshot, err
	}
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return snapshot, fmt.Errorf("decode snapshot %s: %w", path, err)
	}
	return snapshot, nil
}

func Save(path string, snapshot bridge.LibrarySnapshot) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(parent, ".snapshot-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	encodeErr := json.NewEncoder(temp).Encode(snapshot)
	closeErr := temp.Close()
	if encodeErr != nil {
		return encodeErr
	}
	if closeErr != nil {
		return closeErr
	}
	// Link publishes the complete snapshot without replacing any existing path.
	return os.Link(temp.Name(), path)
}
