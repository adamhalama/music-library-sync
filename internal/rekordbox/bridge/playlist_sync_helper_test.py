"""Exercise source import transactions without opening a Rekordbox database."""
import copy
import datetime
import hashlib
import importlib.util
import json
from pathlib import Path
import sys
import tempfile
import types
import unittest
from unittest.mock import patch

# The transaction tests use database doubles and need no installed pyrekordbox.
pyrekordbox = types.ModuleType("pyrekordbox")
pyrekordbox.Rekordbox6Database = object
pyrekordbox_db6 = types.ModuleType("pyrekordbox.db6")
pyrekordbox_db6.tables = types.SimpleNamespace()
with patch.dict(sys.modules, {"pyrekordbox": pyrekordbox, "pyrekordbox.db6": pyrekordbox_db6}):
    spec = importlib.util.spec_from_file_location("playlist_sync_helper", Path(__file__).with_name("playlist_sync_helper.py"))
    helper = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(helper)


def content(identifier, path, created):
    return types.SimpleNamespace(ID=identifier, UUID="uuid-" + identifier, FolderPath=path, created_at=datetime.datetime.fromisoformat(created.replace("Z", "+00:00")), StockDate="2026-01-01", Title="Existing", GenreID="7", arbitrary="untouched")


class Database:
    def __init__(self, rows):
        self.rows = rows
        self.commits = 0
        self.rollbacks = 0
        self.closed = False

    def get_content(self, **kwargs):
        if "ID" in kwargs:
            return next((row for row in self.rows if row.ID == kwargs["ID"]), None)
        return types.SimpleNamespace(all=lambda: list(self.rows), order_by=lambda *_: self.get_content())

    def query(self, column):
        assert column == "FolderPath"
        return types.SimpleNamespace(all=lambda: [(row.FolderPath,) for row in self.rows])

    def flush(self):
        pass

    def commit(self, **kwargs):
        self.commits += 1

    def rollback(self):
        self.rollbacks += 1

    def close(self):
        self.closed = True


class SourceImportTests(unittest.TestCase):
    def setUp(self):
        self.db = Database([
            content("old", "/music/Old.m4a", "2026-11-21T10:00:00.900Z"),
            # Even an absent remote row with a zero fraction anchors new imports.
            content("absent", "/music/Absent.m4a", "2027-01-01T00:00:00.000Z"),
            content("other", "/music-other/Other.m4a", "2030-01-01T00:00:00.900Z"),
        ])
        self.request = {"db_dir": "/unused", "folder_prefix": "/music", "append_only": True, "rows": [
            {"key": "new-a", "action": "import", "path": "/music/A.m4a", "created_at": "2027-01-01T00:00:01.900Z", "stock_date": "2027-01-01", "tags": {"genre": "House"}},
            {"key": "new-b", "action": "import", "path": "/music/B.m4a", "created_at": "2027-01-01T00:00:02.900Z", "stock_date": "2027-01-01", "tags": {"genre": "Techno"}},
        ]}

    def apply(self, request):
        def import_content(db, row, cache):
            result = content(row["key"], row["path"], "2000-01-01T00:00:00.900Z")
            result.Genre = row["tags"]["genre"]
            db.rows.append(result)
            return result
        table = types.SimpleNamespace(FolderPath="FolderPath")
        with patch.object(helper, "Rekordbox6Database", return_value=self.db), patch.object(helper, "import_content", side_effect=import_content), patch.object(helper.tables, "DjmdContent", table, create=True):
            return helper.source_import_apply(request)

    def test_append_only_import_preserves_existing_rows_byte_for_byte(self):
        before = json.dumps([vars(row) for row in self.db.rows], default=str, sort_keys=True)
        response = self.apply(self.request)
        after = json.dumps([vars(row) for row in self.db.rows[:3]], default=str, sort_keys=True)
        self.assertEqual(before, after)
        self.assertEqual([row["key"] for row in response["rows"]], ["new-a", "new-b"])
        self.assertEqual([row["created_at"] for row in response["rows"]], [row["created_at"] for row in self.request["rows"]])
        self.assertEqual([row.Genre for row in self.db.rows[3:]], ["House", "Techno"])
        self.assertEqual(self.db.commits, 1)
        self.assertTrue(self.db.closed)

    def test_append_only_rejects_update_before_any_import(self):
        request = copy.deepcopy(self.request)
        request["rows"][1]["action"] = "update"
        with self.assertRaisesRegex(RuntimeError, "cannot update existing"):
            self.apply(request)
        self.assertEqual(len(self.db.rows), 3)
        self.assertEqual(self.db.commits, 0)
        self.assertEqual(self.db.rollbacks, 1)

    def test_append_only_rechecks_latest_source_timestamp(self):
        request = copy.deepcopy(self.request)
        request["rows"][0]["created_at"] = "2026-12-01T00:00:00.900Z"
        with self.assertRaisesRegex(RuntimeError, "must follow every existing"):
            self.apply(request)
        self.assertEqual(len(self.db.rows), 3)
        self.assertEqual(self.db.commits, 0)

    def test_append_only_rejects_outside_path_and_reversed_imports(self):
        for mutate in (lambda req: req["rows"][0].update(path="/music-other/New.m4a"), lambda req: req["rows"].reverse()):
            request = copy.deepcopy(self.request)
            mutate(request)
            with self.assertRaises(RuntimeError):
                self.apply(request)
            self.assertEqual(len(self.db.rows), 3)
            self.assertEqual(self.db.commits, 0)

    def test_symlinked_source_inspects_both_paths_and_anchors_new_imports(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            target = root / "music"
            target.mkdir()
            alias = root / "alias"
            alias.symlink_to(target, target_is_directory=True)
            self.db.rows[0].FolderPath = str(target / "Old.m4a")
            self.db.rows[1].FolderPath = str(alias / "Absent.m4a")
            self.db.rows[2].FolderPath = str(root / "music-other" / "Other.m4a")
            request = copy.deepcopy(self.request)
            request["folder_prefix"] = str(target)
            for row in request["rows"]:
                row["path"] = str(target / Path(row["path"]).name)
            table = types.SimpleNamespace(ID="ID")
            with patch.object(helper, "Rekordbox6Database", return_value=self.db), patch.object(helper.tables, "DjmdContent", table, create=True):
                inspected = helper.source_import_inspect(request)["contents"]
            self.assertEqual([row["folder_path"] for row in inspected], [row.FolderPath for row in self.db.rows[:2]])

            stale = copy.deepcopy(request)
            stale["rows"][0]["created_at"] = "2026-12-01T00:00:00.900Z"
            with self.assertRaisesRegex(RuntimeError, "must follow every existing"):
                self.apply(stale)
            outside = root / "outside.m4a"
            outside.touch()
            escape = target / "escape.m4a"
            escape.symlink_to(outside)
            escaping = copy.deepcopy(request)
            escaping["rows"][0]["path"] = str(escape)
            with self.assertRaisesRegex(RuntimeError, "outside the source folder"):
                self.apply(escaping)
            duplicate = copy.deepcopy(request)
            duplicate["rows"][0]["path"] = str(target / "Absent.m4a")
            with self.assertRaisesRegex(RuntimeError, "already in the Rekordbox collection"):
                self.apply(duplicate)
            result = self.apply(request)
            self.assertEqual([row["path"] for row in result["rows"]], [row["path"] for row in request["rows"]])
            self.assertEqual(self.db.rows[1].FolderPath, str(alias / "Absent.m4a"))
            self.assertEqual(self.db.commits, 1)


class ReservedDatabase(Database):
    """Answers column queries and can change between the two placement checks."""

    library_id = "library-1"
    on_flush = None

    def query(self, *columns):
        if columns == ("DBID",):
            return types.SimpleNamespace(all=lambda: [(self.library_id,)])
        return types.SimpleNamespace(all=lambda: [tuple(getattr(row, name) for name in columns) for row in self.rows])

    def flush(self):
        if self.on_flush:
            self.on_flush()


ROW_UUID = "11111111-2222-4333-8444-555555555555"
COLUMNS = types.SimpleNamespace(ID="ID", UUID="UUID", FolderPath="FolderPath", created_at="created_at", StockDate="StockDate")


class ReservedImportTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name).resolve()
        self.music = self.root / "music"
        self.music.mkdir()
        self.db = ReservedDatabase([
            content("anchor", str(self.music / "Old.mp3"), "2026-01-01T00:00:00.900Z"),
            content("a", str(self.music / "A.mp3"), "2026-01-01T00:00:01.900Z"),
            content("c", str(self.music / "C.mp3"), "2026-01-01T00:00:03.900Z"),
            content("newer", str(self.music / "D.mp3"), "2026-01-02T00:00:00.900Z"),
            content("other", "/elsewhere/Other.mp3", "2026-01-01T00:00:02.100Z"),
        ])
        self.file = self.music / "B.mp3"
        self.file.write_bytes(b"audio B")
        self.request = {
            "db_dir": "/unused", "library_id": "library-1", "folder_prefix": str(self.music),
            "expected": [
                {"id": row.ID, "uuid": row.UUID, "folder_path": row.FolderPath, "created_at": helper.format_utc(row.created_at), "stock_date": row.StockDate}
                for row in self.db.rows[:3]
            ],
            "windows": [{"after": "2026-01-01T00:00:00.900Z", "through": "2026-01-01T00:00:03.900Z"}],
            "rows": [{
                "key": "12", "uuid": ROW_UUID, "path": str(self.file), "sha256": hashlib.sha256(b"audio B").hexdigest(), "size": 7,
                "created_at": "2026-01-01T00:00:02.900Z", "stock_date": "2026-01-01", "tags": {"title": "B"},
            }],
        }

    def apply(self):
        def import_content(db, row, cache, row_uuid):
            result = content("new", row["path"], "2000-01-01T00:00:00.900Z")
            result.UUID = row_uuid
            db.rows.append(result)
            return result
        with patch.object(helper, "Rekordbox6Database", return_value=self.db), patch.object(helper, "import_content", side_effect=import_content), \
                patch.object(helper.tables, "DjmdContent", COLUMNS, create=True), \
                patch.object(helper.tables, "DjmdProperty", types.SimpleNamespace(DBID="DBID"), create=True):
            return helper.reserved_import_apply(self.request)

    def refused(self, message):
        with self.assertRaisesRegex((RuntimeError, OSError, ValueError), message):
            self.apply()
        self.assertEqual((self.db.commits, self.db.rollbacks, self.db.closed), (0, 1, True))

    def test_adds_between_unchanged_rows(self):
        before = [dict(vars(row)) for row in self.db.rows]
        response = self.apply()
        self.assertEqual([dict(vars(row)) for row in self.db.rows[:5]], before)
        self.assertEqual(response["rows"], [{"key": "12", "uuid": ROW_UUID, "content_id": "new", "path": str(self.file), "created_at": "2026-01-01T00:00:02.900Z", "stock_date": "2026-01-01"}])
        self.assertEqual(self.db.commits, 1)

    def test_append_only_import_still_refuses_the_same_date(self):
        self.request.update(append_only=True)
        self.request["rows"][0]["action"] = "import"
        with patch.object(helper, "Rekordbox6Database", return_value=self.db), self.assertRaisesRegex(RuntimeError, "must follow every existing"):
            helper.source_import_apply(self.request)

    def test_refuses_before_writing(self):
        row = self.request["rows"][0]
        outside = self.root / "outside.mp3"
        outside.write_bytes(b"audio B")
        link = self.music / "link.mp3"
        link.symlink_to(outside)
        inside = self.music / "inside.mp3"
        inside.symlink_to(self.file)
        cases = {
            "another Rekordbox library": lambda: self.request.update(library_id="library-2"),
            "changed since planning": lambda: setattr(self.db.rows[1], "StockDate", "2026-01-09"),
            "a beside a reserved": lambda: self.db.rows.pop(1),
            "occupies a reserved": lambda: self.request["expected"].pop(1),
            "a beside a reserved import changed": lambda: setattr(self.db.rows[1], "UUID", "uuid-replaced"),
            "needs the row UUID": lambda: row.update(uuid=""),
            "row UUID .* is already": lambda: setattr(self.db.rows[4], "UUID", ROW_UUID),
            "d.mp3 is already in the Rekordbox": lambda: row.update(path=str(self.music / "d.mp3")),
            "outside its approved batch": lambda: row.update(created_at="2026-01-01T00:00:04.900Z"),
            "already has the reserved": lambda: row.update(created_at="2026-01-01T00:00:02.100Z"),
            "already in the Rekordbox": lambda: row.update(path=str(self.music / "D.mp3")),
            "source folder or a symlink": lambda: row.update(path=str(outside)),
            "folder or a symlink: .*link": lambda: row.update(path=str(link)),
            "folder or a symlink: .*inside": lambda: row.update(path=str(inside)),
            "verified size": lambda: row.update(size=8),
            "size or digest": lambda: row.update(sha256="0" * 64),
            "No such file": lambda: row.update(path=str(self.music / "missing.mp3")),
            "below the filesystem root": lambda: self.request.update(folder_prefix="/"),
        }
        request, rows = copy.deepcopy(self.request), [copy.copy(entry) for entry in self.db.rows]
        for message, change in cases.items():
            with self.subTest(message):
                self.request = copy.deepcopy(request)
                self.db = ReservedDatabase([copy.copy(entry) for entry in rows])
                row = self.request["rows"][0]
                change()
                self.refused(message)
                self.assertNotIn("new", [entry.ID for entry in self.db.rows])

    def test_rechecks_after_writing_and_before_committing(self):
        for message, change in {
            "changed since planning": lambda: setattr(self.db.rows[0], "FolderPath", "/moved"),
            "occupies a reserved": lambda: self.db.rows.append(content("late", str(self.music / "Late.mp3"), "2026-01-01T00:00:02.000Z")),
            "size or digest": lambda: self.file.write_bytes(b"audio X"),
            "B.mp3": lambda: setattr(self.db.rows[-1], "UUID", "uuid-other"),
            "not stored as planned": lambda: setattr(self.db.rows[-1], "StockDate", "2026-01-05"),
        }.items():
            with self.subTest(message):
                self.setUp()
                self.db.on_flush = change
                self.refused(message)

    def test_only_a_reserved_import_sets_the_row_uuid(self):
        db = types.SimpleNamespace(
            generate_unused_id=lambda *_, **__: 1, add=lambda _: None, flush=lambda: None,
            get_menu_items=lambda **_: types.SimpleNamespace(one=lambda: types.SimpleNamespace(rb_local_usn=1)),
            get_device=lambda: types.SimpleNamespace(first=lambda: types.SimpleNamespace(ID="1", MasterDBID="1")),
        )
        table = types.SimpleNamespace(create=lambda **values: types.SimpleNamespace(**values))
        row = {"path": str(self.file), "uuid": ROW_UUID}
        with patch.object(helper.tables, "DjmdContent", table, create=True), \
                patch.object(helper.tables, "FileType", types.SimpleNamespace(MP3=types.SimpleNamespace(value=1)), create=True), \
                patch.object(helper, "lookup_or_add", return_value=None), \
                patch.multiple(helper.tables, create=True, DjmdArtist=None, DjmdAlbum=None, DjmdGenre=None, DjmdLabel=None):
            for name in ("add_artist", "add_album", "add_genre", "add_label"):
                setattr(db, name, None)
            self.assertEqual(helper.import_content(db, row, {}, ROW_UUID).UUID, ROW_UUID)
            ordinary = [helper.import_content(db, row, {}).UUID for _ in range(2)]
        self.assertEqual(len({ROW_UUID, *ordinary}), 3)

    def test_inspection_opens_only_a_private_copy(self):
        library, actual = self.root / "rb", self.root / "actual"
        library.mkdir()
        actual.mkdir()
        (library / "master.db").symlink_to(actual / "master.db")
        files = {actual / "master.db": b"database", actual / "master.db-wal": b"committed pages"}
        for path, data in files.items():
            path.write_bytes(data)
        self.db.rows.append(content("alias", str(self.music).upper() + "/E.MP3", "2026-01-03T00:00:00.900Z"))
        opened = []

        def open_copy(path, db_dir):
            opened.append(path)
            self.assertEqual(path.parent, db_dir)
            self.assertNotIn(db_dir.resolve(), (library, actual))
            self.assertEqual([path.read_bytes(), path.with_name("master.db-wal").read_bytes()], list(files.values()))
            # A real open can create or change both.
            path.with_name("master.db-shm").write_bytes(b"")
            path.with_name("master.db-wal").write_bytes(b"changed")
            return self.db

        with patch.object(helper, "Rekordbox6Database", side_effect=open_copy), \
                patch.object(helper.tables, "DjmdContent", COLUMNS, create=True), \
                patch.object(helper.tables, "DjmdProperty", types.SimpleNamespace(DBID="DBID"), create=True):
            state = helper.reserved_import_inspect({"db_dir": str(library), "folder_prefix": str(self.music)})
        self.assertEqual([row["id"] for row in state["contents"]], ["anchor", "a", "c", "newer", "alias"])
        self.assertEqual((len(state["taken"]), len(state["uuids"])), (6, 6))
        self.assertEqual({path: path.read_bytes() for path in actual.iterdir()}, files)
        self.assertEqual([path.name for path in library.iterdir()], ["master.db"])
        self.assertTrue(self.db.closed)
        self.assertFalse(opened[0].parent.exists())


if __name__ == "__main__":
    unittest.main()
