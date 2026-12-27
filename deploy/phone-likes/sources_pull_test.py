"""Offline pass through the source helper. No SSH, provider or collection."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import sources_pull as pull


class SourcesTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name).resolve()
        self.backup, self.db = root / "backup", root / "library"
        self.backup.mkdir()
        self.db.mkdir()
        self.worker = pull.Sources(dict(stateDir=str(root), udlConfig=str(root / "config.yaml"),
                                        snapshotCommand="test"), 0)
        self.source = "demo-set"
        self.f = dict(id="42", path="test.m4a", sha256=hashlib.sha256(b"abc").hexdigest(), size=3, position=1)
        self.remote = dict(sourceId=self.source, binding="1"*64, files=[self.f])
        self.history = dict(sourceId=self.source, binding="1"*64, ids=["12"])
        self.worker.local, self.worker.remote = self.local, self.transfer
        self.downloads, self.imports = 0, 0
        self.mode = ""
        self.snapshot = patch.object(pull.subprocess, "run", return_value=subprocess.CompletedProcess([], 0)).start()
        patch.object(pull.base, "free_bytes", return_value=10 << 30).start()
        self.addCleanup(patch.stopall)

    def transfer(self, args, sink, limit, stdin=None):
        self.assertEqual(args[0], self.source)
        if args[1] == "refresh":
            self.assertEqual(json.load(stdin), self.history)
            sink(json.dumps(self.remote).encode())
            return
        self.assertEqual(args[1:], ["file", "42", self.f["sha256"]])
        self.downloads += 1
        sink(b"xyz" if self.mode == "corrupt" else b"abc")
        return 3

    def local(self, *args):
        def reply(data, code=0):
            return subprocess.CompletedProcess(args, code, stdout=json.dumps(data).encode())
        if args[0] == "library":
            if args[1] == "phone-history":
                return reply(self.history)
            self.assertEqual(args[1:3], ("phone-receive", self.source))
            if args[-1] == "-":
                return reply({}, 1)
            self.assertEqual(Path(args[-1]).read_bytes(), b"abc")
            return reply({})
        self.assertIn("--analyse", args)
        self.assertIn("--new-only", args)
        if "--dry-run" in args:
            row = dict(spotify_id="42", status="existing" if self.mode == "existing" else "import")
            return reply(dict(plan=dict(source_id=self.source, append_only=True, summary=dict(date_changes=0),
                                        rows=[row], backup_dir=str(self.backup), rekordbox_db_dir=str(self.db))))
        self.imports += 1
        self.assertTrue(os.path.isfile(self.worker.stop))
        if self.mode == "busy":
            return reply({}, 1)
        (self.backup / "copy").mkdir()
        if self.mode == "aborted":
            return reply({}, 1)
        status = "failed" if self.mode == "failed" else "analysed"
        return reply(dict(applied=True, backup_path="copy", rows=[{}], analysis=dict(tracks=[dict(status=status)])))

    def sync(self):
        self.worker.sync(self.source)

    def test_repeat_and_snapshot_retry(self):
        self.snapshot.return_value.returncode = 1
        self.assertRaises(pull.base.PullError, self.sync)
        self.snapshot.return_value.returncode = 0
        self.sync()
        self.sync()
        self.assertEqual((self.downloads, self.imports, self.snapshot.call_count), (1, 1, 2))
        self.remote["files"] = []
        self.assertRaises(pull.base.PullError, self.sync)

    def test_mismatch_and_old_ids(self):
        self.remote["binding"] = "2"*64
        self.assertRaises(pull.base.PullError, self.sync)
        self.remote["binding"] = self.history["binding"]
        self.history["ids"].append("42")
        self.assertRaises(pull.base.PullError, self.sync)
        self.assertEqual(self.downloads, 0)

    def test_bad_bytes(self):
        self.mode = "corrupt"
        self.assertRaises(pull.base.PullError, self.sync)
        self.assertEqual(self.imports, 0)

    def test_busy_retries_only_import(self):
        for self.mode in ("existing", "busy"):
            self.assertRaises(pull.base.PullError, self.sync)
            self.assertFalse(os.path.exists(self.worker.stop))
        self.mode = ""
        self.sync()
        self.assertEqual((self.downloads, self.imports), (1, 2))

    def test_interrupted_after_backup(self):
        self.mode = "aborted"
        self.check_stopped()

    def test_analysis_failed(self):
        self.mode = "failed"
        self.check_stopped()

    def check_stopped(self):
        for _ in range(2):
            self.assertRaises(pull.base.PullError, self.sync)
        self.assertTrue(os.path.exists(self.worker.stop))
        self.assertEqual(self.imports, 1)
        self.snapshot.assert_not_called()


if __name__ == "__main__":
    unittest.main()
