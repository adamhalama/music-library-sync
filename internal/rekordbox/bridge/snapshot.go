package bridge

import (
	"context"
	"time"
)

const SnapshotVersion = 1

type LibrarySnapshot struct {
	Version               int                      `json:"version"`
	CapturedAt            time.Time                `json:"captured_at"`
	SchemaSHA256          string                   `json:"schema_sha256"`
	LocalUpdateCount      int64                    `json:"local_update_count"`
	Tables                map[string]SnapshotTable `json:"tables"`
	ANLZ                  map[string]string        `json:"anlz"`
	MasterPlaylistsSHA256 string                   `json:"master_playlists_sha256"`
}

type SnapshotTable struct {
	MaxLocalUSN *int64                 `json:"max_local_usn"`
	Rows        map[string]SnapshotRow `json:"rows"`
}

type SnapshotRow struct {
	Hash     string `json:"hash"`
	LocalUSN *int64 `json:"local_usn"`
	Deleted  bool   `json:"deleted"`
}

func (c Client) Snapshot(ctx context.Context, dbDir, expectedSchema string) (LibrarySnapshot, error) {
	var snapshot LibrarySnapshot
	if err := c.run(ctx, map[string]any{"op": "snapshot", "db_dir": dbDir, "expected_schema": expectedSchema}, &snapshot); err != nil {
		return LibrarySnapshot{}, err
	}
	snapshot.Version = SnapshotVersion
	snapshot.CapturedAt = time.Now().UTC()
	return snapshot, nil
}
