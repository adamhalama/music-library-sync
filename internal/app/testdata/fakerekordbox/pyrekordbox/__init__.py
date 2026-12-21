"""A JSON file standing in for a Rekordbox library in tests.

It mimics only what the import helper uses, including pyrekordbox's conversion
of stored UTC times to naive local ones.
"""
import datetime
import json
import os
import time
from pathlib import Path
from types import SimpleNamespace

UTC = datetime.timezone.utc


def load_time(value):
    return datetime.datetime.fromisoformat(value.replace("Z", "+00:00")).astimezone().replace(tzinfo=None)


def dump_time(value):
    value = value.astimezone(UTC)
    return value.strftime("%Y-%m-%dT%H:%M:%S.") + "%03dZ" % (value.microsecond // 1000)


class Result:
    def __init__(self, rows):
        self.rows = rows

    def all(self):
        return list(self.rows)

    def first(self):
        return self.rows[0] if self.rows else None

    def one(self):
        (row,) = self.rows
        return row

    def order_by(self, *_):
        return self

    def filter_by(self, **_):
        return self


class Rekordbox6Database:
    def __init__(self, path, db_dir):
        self.path = Path(path)
        if os.environ.get("FAKE_REKORDBOX_OPENED"):
            with open(os.environ["FAKE_REKORDBOX_OPENED"], "a") as log:
                log.write(f"{self.path}\n")
        self.data = json.loads(self.path.read_text())
        self.rows = [SimpleNamespace(**dict(row, created_at=load_time(row["created_at"]))) for row in self.data["contents"]]
        self.names = 0

    def get_content(self, ID=None):
        if ID is None:
            return Result(self.rows)
        return Result([row for row in self.rows if row.ID == ID]).first()

    def query(self, *columns):
        if columns == ("DBID",):
            return Result([(self.data["DBID"],)])
        if not isinstance(columns[0], str):
            return Result([])
        rows = []
        for row in self.rows:
            values = dict(vars(row), created_at=load_time(dump_time(row.created_at)))
            rows.append(tuple(values[name] for name in columns))
        return Result(rows)

    def add_name(self, name):
        self.names += 1
        return SimpleNamespace(ID=self.names, Name=name)

    add_artist = add_album = add_genre = add_label = add_name

    def generate_unused_id(self, _, id_field_name="ID"):
        return max([1000] + [int(row.ID) for row in self.rows]) + 1

    def get_menu_items(self, **_):
        return Result([SimpleNamespace(rb_local_usn=1)])

    def get_device(self):
        return Result([SimpleNamespace(ID="1", MasterDBID="1")])

    def add(self, row):
        self.rows.append(row)

    def flush(self):
        pass

    def commit(self, autoinc=True):
        crash = os.environ.get("FAKE_REKORDBOX_CRASH")
        if crash == "before_commit":
            os._exit(9)
        hold = os.environ.get("FAKE_REKORDBOX_HOLD")
        if hold:
            # Stay in the middle of a write until the test lets it finish.
            Path(hold + ".writing").touch()
            deadline = time.monotonic() + 60
            while not os.path.exists(hold):
                if time.monotonic() > deadline:
                    os._exit(9)
                time.sleep(0.01)
        self.data["contents"] = [dict(vars(row), created_at=dump_time(row.created_at)) for row in self.rows]
        self.path.write_text(json.dumps(self.data, default=str))
        if crash == "after_commit":
            os._exit(9)

    def rollback(self):
        pass

    def close(self):
        pass
