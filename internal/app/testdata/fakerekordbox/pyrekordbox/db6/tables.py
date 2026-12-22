import datetime
from enum import IntEnum
from types import SimpleNamespace


class FileType(IntEnum):
    MP3 = 1


class DjmdProperty:
    DBID = "DBID"


class DjmdContent:
    ID, UUID, FolderPath, created_at, StockDate = "ID", "UUID", "FolderPath", "created_at", "StockDate"

    @staticmethod
    def create(**values):
        return SimpleNamespace(created_at=datetime.datetime.now(), **values)


def named(table):
    return type(table, (), {"__tablename__": table, "ID": "ID"})


DjmdArtist, DjmdAlbum, DjmdGenre, DjmdLabel = map(named, ("artist", "album", "genre", "label"))
