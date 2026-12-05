import sqlite3
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from snapshot_helper import TABLES, inventory, library_snapshot
from analysis_helper import read_library_db


def create_fixture(conn):
    conn.execute("CREATE TABLE agentRegistry (registry_id TEXT, int_1 INTEGER)")
    conn.execute("INSERT INTO agentRegistry VALUES ('localUpdateCount', 9)")
    for table in TABLES:
        conn.execute(f"""CREATE TABLE {table} (
            UUID TEXT, name TEXT, Cues TEXT, rb_local_usn INTEGER,
            rb_local_deleted INTEGER, rb_local_synced INTEGER,
            created_at TEXT, updated_at TEXT, CueUpdated TEXT)""")
        conn.execute(f"INSERT INTO {table} VALUES ('row', 'name', NULL, NULL, 0, 0, 'old', 'old', '1')")


class SnapshotTests(unittest.TestCase):
    def setUp(self):
        self.conn = sqlite3.connect(":memory:")
        self.addCleanup(self.conn.close)
        create_fixture(self.conn)
        self.conn.commit()

    def test_inventory_tracks_bookkeeping_and_logical_edits(self):
        before = inventory(self.conn)
        self.conn.execute("""UPDATE djmdContent SET
            rb_local_usn=10, rb_local_synced=1, updated_at='new', CueUpdated='2'""")
        self.conn.execute("UPDATE djmdCue SET created_at='new', updated_at='new'")
        after = inventory(self.conn)
        self.assertEqual(after["local_update_count"], 9)
        content = after["tables"]["djmdContent"]
        self.assertEqual(content["max_local_usn"], 10)
        self.assertEqual(content["rows"]["row"]["local_usn"], 10)
        self.assertEqual(content["rows"]["row"]["hash"], before["tables"]["djmdContent"]["rows"]["row"]["hash"])
        self.assertEqual(after["tables"]["djmdCue"], before["tables"]["djmdCue"])
        self.conn.execute("UPDATE djmdContent SET created_at='new'")
        self.conn.execute("UPDATE djmdCue SET rb_local_deleted=1")
        changed = inventory(self.conn)
        self.assertNotEqual(changed["tables"]["djmdContent"]["rows"]["row"]["hash"], content["rows"]["row"]["hash"])
        cue = changed["tables"]["djmdCue"]["rows"]["row"]
        self.assertTrue(cue["deleted"])
        self.assertIsNone(cue["local_usn"])
        self.assertNotEqual(cue["hash"], before["tables"]["djmdCue"]["rows"]["row"]["hash"])

    def test_cue_json_order_and_schema(self):
        def set_cues(value):
            self.conn.execute("UPDATE contentCue SET Cues=?", (value,))
            snapshot = inventory(self.conn)
            return snapshot["tables"]["contentCue"]["rows"]["row"]["hash"], snapshot["schema_sha256"]

        a, schema = set_cues('[{"ID":"5", "InMsec":0}]')
        b, _ = set_cues('[{"InMsec":0,"ID":"5"}]')
        c, _ = set_cues('[{"InMsec":1,"ID":"5"}]')
        self.assertEqual(a, b)
        self.assertNotEqual(a, c)
        self.conn.execute("ALTER TABLE contentCue ADD COLUMN extra")
        self.assertNotEqual(inventory(self.conn)["schema_sha256"], schema)
        self.conn.execute("DROP TABLE djmdCue")
        with self.assertRaisesRegex(ValueError, "schema fingerprint differs"):
            inventory(self.conn, schema)

    def test_unidentifiable_rows_fail(self):
        for bad_uuid in (None, " ", "row"):
            with self.subTest(uuid=bad_uuid), self.conn:
                self.conn.execute("INSERT INTO djmdGenre (UUID) VALUES (?)", (bad_uuid,))
                with self.assertRaisesRegex(ValueError, "djmdGenre.*missing or duplicate UUID"):
                    inventory(self.conn)
                self.conn.rollback()

    def test_file_changes_and_read_only_wal_copy(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            with sqlite3.connect(root / "master.db") as live:
                self.addCleanup(live.close)
                live.execute("PRAGMA journal_mode=WAL")
                create_fixture(live)
                live.execute("UPDATE agentRegistry SET int_1=12")
                live.commit()
                files = [root / name for name in ("master.db", "master.db-wal", "master.db-shm")]

                def stats():
                    return [(p.stat().st_mtime_ns, p.stat().st_size, p.read_bytes()) for p in files]

                xml = root / "masterPlaylists6.xml"
                xml.write_bytes(b"<PLAYLISTS/>")
                analysis = root / "share/PIONEER/USBANLZ/abc/def"
                analysis.mkdir(parents=True)
                analysis_file = analysis / "ANLZ0000.3EX"
                analysis_file.write_bytes(b"before")
                (analysis / "other.dat").write_bytes(b"ignored")
                expected = stats()
                # Plain SQLite exercises private-copy and WAL behavior without
                # depending on the installed Rekordbox Python environment.
                with patch.dict("sys.modules", {
                    "sqlcipher3": sqlite3,
                    "pyrekordbox.db6.database": type("Database", (), {"BLOB": None}),
                    "pyrekordbox.utils": type("Utils", (), {"deobfuscate": staticmethod(lambda _: "")}),
                }):
                    with read_library_db(root) as read:
                        self.assertEqual(read.execute("PRAGMA query_only").fetchone()[0], 1)
                    before = library_snapshot(root)
                    analysis_file.write_bytes(b"after")
                    xml.unlink()
                    after = library_snapshot(root)
                self.assertEqual(stats(), expected)
                self.assertEqual(before["local_update_count"], 12)
                key = "PIONEER/USBANLZ/abc/def/ANLZ0000.3EX"
                self.assertEqual(list(before["anlz"]), [key])
                self.assertNotEqual(before["anlz"][key], after["anlz"][key])
                self.assertIsNone(after["master_playlists_sha256"])


if __name__ == "__main__":
    unittest.main()
