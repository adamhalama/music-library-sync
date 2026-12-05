"""Read-only inventory of Rekordbox database rows and library files."""
import hashlib
import json
import os
from pathlib import Path

from analysis_helper import read_library_db


TABLES = (
    "djmdContent", "djmdPlaylist", "djmdSongPlaylist", "djmdGenre",
    "djmdCue", "contentCue", "djmdMyTag", "djmdSongMyTag",
)
BOOKKEEPING = {
    "rb_local_usn", "usn", "rb_local_synced", "rb_data_status",
    "rb_local_data_status", "created_at", "updated_at",
    "CueUpdated", "AnalysisUpdated", "TrackInfoUpdated",
}


def logical_digest(value):
    def encode_blob(blob):
        if isinstance(blob, bytes):
            return {"blob_hex": blob.hex()}
        raise TypeError(f"unsupported snapshot value: {type(blob).__name__}")

    body = json.dumps(value, sort_keys=True, ensure_ascii=False, separators=(",", ":"), default=encode_blob)
    return hashlib.sha256(body.encode("utf-8")).hexdigest()


def inventory(conn, expected_schema=None):
    schema = logical_digest(conn.execute(
        "SELECT type, name, tbl_name, sql FROM sqlite_master ORDER BY type, name"
    ).fetchall())
    if expected_schema and schema != expected_schema:
        raise ValueError("Rekordbox schema fingerprint differs; compare snapshots with the same database schema")
    registry = conn.execute("SELECT int_1 FROM agentRegistry WHERE registry_id = 'localUpdateCount'").fetchall()
    if len(registry) != 1 or not isinstance(registry[0][0], int):
        raise ValueError("missing, duplicate or invalid local update counter")
    tables = {}
    for table in TABLES:
        cursor = conn.execute(f'SELECT * FROM "{table}"')
        columns = [c[0] for c in cursor.description]
        if not {"UUID", "rb_local_deleted", "rb_local_usn"}.issubset(columns):
            raise ValueError(f"{table} is missing required snapshot columns")
        rows = {}
        maximum = None
        for values in cursor:
            row = dict(zip(columns, values))
            uuid = row["UUID"]
            if not isinstance(uuid, str) or not uuid.strip() or uuid in rows:
                raise ValueError(f"{table} has a missing or duplicate UUID")
            seq = row["rb_local_usn"]
            if seq is not None:
                maximum = seq if maximum is None else max(maximum, seq)
            logical = {k: v for k, v in row.items() if k not in BOOKKEEPING}
            if table == "djmdContent":
                # Rekordbox sorts Date Added within a day using this field.
                logical["created_at"] = row.get("created_at")
            if table == "contentCue" and isinstance(row.get("Cues"), str):
                try:
                    logical["Cues"] = {"json": json.loads(row["Cues"])}
                except ValueError:
                    pass  # Preserve opaque or malformed data as stored.
            deleted = bool(row["rb_local_deleted"])
            logical["rb_local_deleted"] = deleted
            rows[uuid] = dict(hash=logical_digest(logical), local_usn=seq, deleted=deleted)
        tables[table] = dict(max_local_usn=maximum, rows=rows)
    return dict(schema_sha256=schema, local_update_count=registry[0][0], tables=tables)


def file_digest(path):
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def anlz_inventory(db_dir):
    share = db_dir / "share"
    root = share / "PIONEER" / "USBANLZ"
    if root.resolve() != root:
        raise ValueError(f"analysis directory must be inside the library without symlinks: {root}")

    def raise_walk_error(error):
        raise error

    files = {}
    if not root.exists():
        return files
    for directory, _, names in os.walk(root, onerror=raise_walk_error):
        for name in names:
            if not name.upper().startswith("ANLZ"):
                continue
            path = Path(directory) / name
            if not path.is_symlink() and path.is_file():
                files[path.relative_to(share).as_posix()] = file_digest(path)
    return files


def library_snapshot(db_dir, expected_schema=None):
    db_dir = Path(db_dir).expanduser().resolve()
    with read_library_db(db_dir) as conn:
        result = inventory(conn, expected_schema)
    xml = db_dir / "masterPlaylists6.xml"
    if xml.is_symlink():
        raise ValueError(f"playlist XML must be inside the library without symlinks: {xml}")
    result["master_playlists_sha256"] = file_digest(xml) if xml.exists() else None
    result["anlz"] = anlz_inventory(db_dir)
    return result
