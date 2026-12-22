"""Offline tests with a fake ssh, udl and snapshot command.

Run: python3 deploy/phone-likes/mac_pull_test.py
"""

import contextlib
import copy
import fcntl
import hashlib
import io
import json
import os
import sys
import tempfile
import unittest
from unittest import mock

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import mac_pull  # noqa: E402

URL = "https://soundcloud.com/example/likes"
LIBRARY = "/srv/music/likes"

# Both fakes append their arguments to calls.jsonl and read their behaviour
# from the JSON file named after them.
FAKE_SSH = r"""
import json, os, sys
root = os.path.dirname(os.path.abspath(__file__))
fake = json.load(open(root + "/ssh.json"))
args = sys.argv[1:]
verb = args[args.index("/opt/likes/export") + 1:]
call = {"tool": "ssh", "args": args, "verb": verb}
if verb[0] == "ack":
    call["body"] = json.load(sys.stdin)
open(root + "/calls.jsonl", "a").write(json.dumps(call) + "\n")
if verb[0] in fake.get("fail", {}):
    sys.exit(fake["fail"][verb[0]])
if verb[0] == "manifest":
    sys.stdout.write(fake.get("raw") or json.dumps(fake["manifest"]))
elif verb[0] == "file":
    sys.stdout.buffer.write(bytes.fromhex(fake["audio"][verb[1]]))
    sys.exit(fake.get("file_exit", 0))
"""

# The fake library remembers its imports and batches in db.json, like the real
# reservation ledger does.
FAKE_UDL = r"""
import hashlib, json, os, sys
root = os.path.dirname(os.path.abspath(__file__))
fake = json.load(open(root + "/udl.json"))
args = sys.argv[1:]
manifest = json.load(open(args[args.index("--recent-manifest") + 1]))
dry = "--dry-run" in args
call = {"tool": "udl", "args": args, "dry": dry, "manifest": manifest, "cwd": os.getcwd()}
open(root + "/calls.jsonl", "a").write(json.dumps(call) + "\n")
db = json.load(open(root + "/db.json")) if os.path.exists(root + "/db.json") else {"batches": 0, "ids": []}
new = [i for i in manifest["files"] if i not in db["ids"] and i not in fake.get("refuse", [])]
rows = [{"soundcloud_id": i, "outcome": "import" if i in new else "imported" if i in db["ids"] else "refused"}
        for i in manifest["files"]]
plan = dict(fake["plan"], rows=rows, new_batch=len(manifest["batches"]) > db["batches"])
if not dry:
    if fake.get("backup"):
        os.makedirs(fake["plan"]["backup_dir"] + "/backup-%d" % len(open(root + "/calls.jsonl").readlines()))
    if fake.get("exit"):
        sys.exit(fake["exit"])
    db = {"batches": len(manifest["batches"]), "ids": db["ids"] + new}
    json.dump(db, open(root + "/db.json", "w"))
    if fake.get("die_after_commit"):
        sys.exit(1)
receipts = [dict(soundcloudId=i, sha256=f["sha256"], size=f["size"], contentKey=hashlib.sha256(i.encode()).hexdigest(),
                 path=os.path.join(fake["plan"]["target_dir"], f["path"]))
            for i, f in manifest["files"].items() if i in db["ids"]]
for r in receipts:
    r.update(fake.get("alter", {}))
out = {"dry_run": True, "plan": plan, "receipts": receipts}
status = fake.get("analysis", "complete")
if not dry:
    out = {"applied": True, "plan": plan, "receipts": receipts, "backup_path": "/backup",
           "analysis": {"status": status, "tracks": []}}
    if status == "aborted":
        out["receipts"] = []
if fake.get("no_receipts"):
    del out["receipts"]
print(json.dumps(out))
if not dry and status == "aborted":
    sys.exit(1)
sys.exit(5 if len(new) + len(set(db["ids"]) & set(manifest["files"])) < len(manifest["files"]) or not dry and status != "complete" else 0)
"""

FAKE_SNAPSHOT = r"""
import json, os, sys
root = os.path.dirname(os.path.abspath(__file__))
open(root + "/calls.jsonl", "a").write(json.dumps({"tool": "snapshot", "args": sys.argv[1:]}) + "\n")
sys.exit(1 if os.path.exists(root + "/snapshot-fails") else 0)
"""


def entry(track_id, audio, title="Title"):
    return {"path": "%s [%s].mp3" % (title, track_id), "size": len(audio), "sha256": hashlib.sha256(audio).hexdigest()}


def key(track_id):
    return hashlib.sha256(track_id.encode()).hexdigest()


def batch(number, *ids):
    return {"revision": "%064x" % number, "selected": [{"soundcloudId": i, "position": p} for p, i in enumerate(ids, 1)]}


class MacPullTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = mac_pull.disk_path(folder.name)
        self.target, self.state = self.path("Likes"), self.path("state")
        for name in ("Likes", "state", "rekordbox"):
            os.mkdir(self.path(name), 0o700)
        self.write("rekordbox/master.db", b"x" * 1000)
        self.write("udl.yaml", b"")
        for name, body in (("ssh", FAKE_SSH), ("udl", FAKE_UDL), ("snapshot", FAKE_SNAPSHOT)):
            self.write(name, ("#!%s -I\n%s" % (sys.executable, body)).encode(), 0o700)
        self.config = {"host": "music-server", "remoteCommand": "/opt/likes/export", "url": URL, "library": LIBRARY,
                       "target": self.target, "stateDir": self.state, "udl": self.path("udl"),
                       "udlConfig": self.path("udl.yaml"), "snapshotCommand": self.path("snapshot")}
        self.audio = {"11": b"eleven" * 50, "12": b"twelve" * 50}
        self.manifest = {"version": 1, "sourceId": "soundcloud-likes", "url": URL, "library": LIBRARY,
                         "batches": [batch(1, "13", "12", "11")],
                         "files": {i: entry(i, a) for i, a in self.audio.items()}}
        self.ssh = {}
        self.fake_udl = {"plan": {"source_id": "soundcloud-likes", "target_dir": self.target,
                                  "rekordbox_db_dir": self.path("rekordbox"), "backup_dir": self.path("backups/new")}}
        for name, value in (("SSH", self.path("ssh")), ("MIN_FREE", 1), ("IDLE_SECONDS", 20)):
            patch = mock.patch.object(mac_pull, name, value)
            patch.start()
            self.addCleanup(patch.stop)

    def path(self, name):
        return os.path.join(self.root, name)

    def write(self, name, data, mode=0o600):
        path = self.path(name)
        with open(path, "wb") as f:
            f.write(data)
        os.chmod(path, mode)
        return path

    def read(self, name):
        with open(self.path(name), "rb") as f:
            return f.read()

    def run_pass(self):
        """Run one pass and return its exit code, calls and stderr."""
        audio = {i: a.hex() for i, a in self.audio.items()}
        self.write("ssh.json", json.dumps(dict({"manifest": self.manifest, "audio": audio}, **self.ssh)).encode())
        self.write("udl.json", json.dumps(self.fake_udl).encode())
        self.write("config.json", json.dumps(self.config).encode())
        self.write("calls.jsonl", b"")
        err = io.StringIO()
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(err):
            code = mac_pull.main(["--config", self.path("config.json")])
        calls = [json.loads(line) for line in self.read("calls.jsonl").splitlines()]
        return code, calls, err.getvalue()

    def steps(self, calls):
        return [c["verb"][0] if c["tool"] == "ssh" else ("preview" if c["dry"] else "import") if c["tool"] == "udl"
                else "snapshot" for c in calls]

    def saved(self):
        return json.loads(self.read("state/state.json"))

    def complete(self):
        code, calls, err = self.run_pass()
        self.assertEqual(code, 0, err)
        return calls

    def fails(self, text, steps=None):
        code, calls, err = self.run_pass()
        self.assertNotEqual(code, 0)
        self.assertIn(text, err)
        if steps is not None:
            self.assertEqual(self.steps(calls), steps)
        return calls

    def test_full_pass_then_nothing_to_do(self):
        calls = self.complete()
        self.assertEqual(self.steps(calls), ["manifest", "file", "file", "ack", "preview", "import", "ack", "snapshot"])
        for i, audio in self.audio.items():
            name = "Likes/" + self.manifest["files"][i]["path"]
            self.assertEqual(self.read(name), audio)
            self.assertEqual(os.stat(self.path(name)).st_mode & 0o777, 0o600)
            self.assertEqual(os.stat(self.path(name)).st_nlink, 1)
        self.assertEqual(len(os.listdir(self.target)), 2)

        args = calls[0]["args"]
        self.assertEqual(args[args.index("--"):], ["--", "music-server", "sudo", "-n", "/opt/likes/export", "manifest"])
        self.assertIn("BatchMode=yes", args)
        self.assertIn("StrictHostKeyChecking=yes", args)
        self.assertEqual(calls[1]["verb"], ["file", "11", self.manifest["files"]["11"]["sha256"]])

        first, second = calls[3]["body"], calls[6]["body"]
        self.assertEqual(first["version"], 1)
        self.assertEqual({tuple(sorted(i)) for i in first["items"]}, {("path", "sha256", "size", "soundcloudId")})
        self.assertEqual(first["items"][0]["path"], self.path("Likes/Title [11].mp3"))
        self.assertEqual({i["soundcloudId"]: i["contentKey"] for i in second["items"]}, {"11": key("11"), "12": key("12")})

        manifest = self.path("state/recent-manifest.json")
        tail = ["rekordbox", "import-likes", "--recent-manifest", manifest, "--analyse", "--force"]
        self.assertEqual(calls[4]["args"], ["--config", self.path("udl.yaml"), "--json", "--dry-run"] + tail)
        self.assertEqual(calls[5]["args"], ["--config", self.path("udl.yaml"), "--json"] + tail)
        self.assertEqual(calls[4]["cwd"], self.root)  # not launchd's directory
        self.assertEqual(calls[5]["manifest"], self.manifest)  # the failed Like 13 keeps its slot
        self.assertEqual(os.stat(manifest).st_mode & 0o777, 0o600)

        before = os.stat(self.path("state/state.json")).st_mtime_ns
        self.assertEqual(self.steps(self.complete()), ["manifest"])
        self.assertEqual(os.stat(self.path("state/state.json")).st_mtime_ns, before)

    def test_empty_manifest(self):
        self.manifest.update(batches=[], files={})
        self.assertEqual(self.steps(self.complete()), ["manifest"])

    def test_batch_without_files_still_reserves_dates(self):
        self.manifest["files"] = {}
        self.assertEqual(self.steps(self.complete()), ["manifest", "preview", "import"])
        self.assertEqual(self.steps(self.complete()), ["manifest"])

    def test_missing_file_arrives_later(self):
        self.complete()
        self.audio["13"] = b"thirteen"
        self.manifest["files"]["13"] = entry("13", self.audio["13"])
        calls = self.complete()
        self.assertEqual(self.steps(calls), ["manifest", "file", "ack", "preview", "import", "ack", "snapshot"])
        self.assertEqual([i["soundcloudId"] for i in calls[2]["body"]["items"]], ["13"])
        self.assertEqual([i["soundcloudId"] for i in calls[5]["body"]["items"]], ["13"])
        self.assertEqual(set(calls[4]["manifest"]["files"]), {"11", "12", "13"})

    def test_broken_transfers_are_never_complete(self):
        good = self.audio["12"]
        for bad, text in ((good[:-1], "stopped early"), (good + b"x", "more data"), (b"", "stopped early"),
                          (b"X" + good[1:], "wrong digest")):
            with self.subTest(text):
                self.audio["12"] = bad
                calls = self.fails(text)
                self.assertEqual(os.listdir(self.target), ["Title [11].mp3"])
                self.assertNotIn("12", self.saved()["received"])
                for call in calls:
                    if call["tool"] == "udl":
                        self.assertEqual(set(call["manifest"]["files"]), {"11"})
        self.audio["12"] = good
        self.assertEqual(self.steps(self.complete()), ["manifest", "file", "ack", "preview", "import", "ack", "snapshot"])

    def test_complete_bytes_with_failed_command_are_refused(self):
        self.ssh["file_exit"] = 1
        self.fails("remote file failed", ["manifest", "file", "file", "preview", "import"])
        self.assertEqual(os.listdir(self.target), [])

    def test_lost_connection_stops_copying(self):
        self.ssh["fail"] = {"file": 255}
        calls = self.fails("ssh failed")
        self.assertEqual(self.steps(calls).count("file"), 1)
        self.ssh["fail"] = {"manifest": 255}
        self.fails("ssh failed", ["manifest"])

    def test_stalled_transfer_times_out(self):
        self.write("ssh", ("#!%s -I\nimport time\ntime.sleep(60)\n" % sys.executable).encode(), 0o700)
        with mock.patch.object(mac_pull, "IDLE_SECONDS", 0.2):
            self.fails("timed out", [])

    def test_existing_files_are_never_replaced(self):
        self.write("Likes/Title [12].mp3", b"mine")
        self.write("Likes/title [11].mp3", self.audio["11"])  # same name, other case
        calls = self.fails("differs from its verified size")
        self.assertNotIn("file", self.steps(calls))
        self.assertEqual(self.read("Likes/Title [12].mp3"), b"mine")
        self.assertEqual(sorted(os.listdir(self.target)), ["Title [12].mp3", "title [11].mp3"])
        self.assertEqual(self.saved()["received"], {})

    def test_file_appearing_during_the_copy_is_kept(self):
        real = os.link

        def race(source, destination):
            with open(destination, "wb") as f:
                f.write(b"mine")
            real(source, destination)

        with mock.patch.object(mac_pull.os, "link", race):
            self.fails("already has this name")
        self.assertEqual(self.read("Likes/Title [11].mp3"), b"mine")
        self.assertEqual(self.saved()["received"], {})
        self.assertEqual(len(os.listdir(self.target)), 2)

    def test_links_are_not_followed(self):
        outside = self.write("outside.mp3", self.audio["11"])
        os.symlink(outside, self.path("Likes/Title [11].mp3"))
        self.fails("Like 11")
        self.assertNotIn("11", self.saved()["received"])

    def test_interrupted_copy_is_adopted_or_cleaned(self):
        # Stopped after the link, before the state was saved.
        self.write("Likes/.udl-likes-11.part", self.audio["11"])
        os.link(self.path("Likes/.udl-likes-11.part"), self.path("Likes/Title [11].mp3"))
        self.write("Likes/.udl-likes-12.part", b"half")
        calls = self.complete()
        self.assertEqual([c["verb"][1] for c in calls if c.get("verb", [""])[0] == "file"], ["12"])
        self.assertEqual(sorted(os.listdir(self.target)), ["Title [11].mp3", "Title [12].mp3"])

    def test_copy_changed_before_import_is_left_out(self):
        self.fake_udl["exit"] = 1
        self.fails("udl import failed")
        self.write("Likes/Title [11].mp3", b"X" + self.audio["11"][1:])
        os.unlink(self.path("Likes/Title [12].mp3"))
        del self.fake_udl["exit"]
        calls = self.fails("differs from its verified digest")
        self.assertEqual(self.steps(calls), ["manifest", "file", "preview", "import", "ack", "snapshot"])
        self.assertEqual(set(calls[3]["manifest"]["files"]), {"12"})

    def test_imported_files_belong_to_the_user(self):
        self.complete()
        os.unlink(self.path("Likes/Title [11].mp3"))
        self.write("Likes/Title [12].mp3", b"retagged")
        self.assertEqual(self.steps(self.complete()), ["manifest"])
        self.assertEqual(os.listdir(self.target), ["Title [12].mp3"])

    def test_interrupted_received_ack_stops_the_import(self):
        self.ssh["fail"] = {"ack": 1}
        self.fails("remote ack failed", ["manifest", "file", "file", "ack"])
        self.ssh = {}
        self.assertEqual(self.steps(self.complete()), ["manifest", "ack", "preview", "import", "ack", "snapshot"])

    def test_interrupted_import_ack_is_repeated_without_downgrade(self):
        self.complete()
        state = self.saved()
        state["acked"] = {"11": "", "12": ""}
        self.write("state/state.json", json.dumps(state).encode())
        self.ssh["fail"] = {"ack": 255}
        self.fails("ssh failed", ["manifest", "ack"])
        self.ssh = {}
        calls = self.complete()
        self.assertEqual(self.steps(calls), ["manifest", "ack"])
        self.assertTrue(all(i["contentKey"] for i in calls[1]["body"]["items"]))
        self.assertEqual(self.steps(self.complete()), ["manifest"])

    def test_failed_snapshot_is_retried_even_offline(self):
        self.write("snapshot-fails", b"")
        self.fails("snapshot failed", ["manifest", "file", "file", "ack", "preview", "import", "ack", "snapshot"])
        self.fails("snapshot failed", ["manifest", "snapshot"])
        os.unlink(self.path("snapshot-fails"))
        self.ssh["fail"] = {"manifest": 255}
        self.fails("ssh failed", ["manifest", "snapshot"])
        self.ssh = {}
        self.assertEqual(self.steps(self.complete()), ["manifest"])

    def test_snapshot_is_optional(self):
        del self.config["snapshotCommand"]
        self.assertNotIn("snapshot", self.steps(self.complete()))

    def test_failed_import_is_retried(self):
        self.fake_udl["exit"] = 1  # for example, Rekordbox is open
        self.fails("udl import failed", ["manifest", "file", "file", "ack", "preview", "import"])
        self.assertEqual(self.saved()["importedBatches"], 0)
        del self.fake_udl["exit"]
        self.assertEqual(self.steps(self.complete()), ["manifest", "preview", "import", "ack", "snapshot"])

    def test_partial_import_keeps_valid_receipts(self):
        self.fake_udl["refuse"] = ["12"]
        calls = self.fails("udl refused 1 Likes")
        items = {i["soundcloudId"]: i for i in calls[-2]["body"]["items"]}
        self.assertEqual(items["11"]["contentKey"], key("11"))
        self.assertTrue(items["12"]["blocked"])
        self.assertNotIn("contentKey", self.saved()["received"]["12"])
        # Later passes report it without another write or backup.
        self.fails("udl refused 1 Likes", ["manifest", "preview"])

    def test_import_saved_only_by_udl_is_recovered(self):
        self.fake_udl["die_after_commit"] = True
        self.fails("udl import failed")
        del self.fake_udl["die_after_commit"]
        self.assertEqual(self.steps(self.complete()), ["manifest", "preview", "import", "ack", "snapshot"])
        self.assertEqual(self.saved()["received"]["11"]["contentKey"], key("11"))

    def test_unfinished_analysis_keeps_the_import_and_is_retried_daily(self):
        self.fake_udl["analysis"] = "incomplete"
        calls = self.fails("analysis is incomplete; it is tried again")
        self.assertEqual(self.steps(calls)[-3:], ["import", "ack", "snapshot"])
        self.assertEqual(self.saved()["received"]["11"]["contentKey"], key("11"))
        self.assertEqual(self.steps(self.complete()), ["manifest"])
        now = mac_pull.time.time()
        with mock.patch.object(mac_pull.time, "time", lambda: now + 90000):
            self.fails("tried again", ["manifest", "preview", "import", "snapshot"])
            self.assertEqual(self.steps(self.complete()), ["manifest"])
        with mock.patch.object(mac_pull.time, "time", lambda: now + 180000):
            self.fails("giving up", ["manifest", "preview", "import", "snapshot"])
        with mock.patch.object(mac_pull.time, "time", lambda: now + 900000):
            self.assertEqual(self.steps(self.complete()), ["manifest"])
        self.fake_udl["analysis"] = "complete"
        self.audio["13"] = b"thirteen"
        self.manifest["files"]["13"] = entry("13", self.audio["13"])
        self.complete()
        self.assertEqual(self.saved()["analysisTries"], 0)

    def test_aborted_analysis_stops_imports_until_cleared(self):
        self.fake_udl["analysis"] = "aborted"
        self.fails("needs its backup restored")
        self.assertEqual(json.loads(self.read("state/import-stopped"))["backup"], "/backup")
        self.assertFalse(any("contentKey" in r for r in self.saved()["received"].values()))
        del self.fake_udl["analysis"]
        self.fails("imports are stopped", ["manifest"])
        os.unlink(self.path("state/import-stopped"))
        self.assertIn("import", self.steps(self.complete()))

    def test_failure_after_a_backup_waits_a_day(self):
        self.fake_udl.update(exit=1, backup=True)
        self.fails("udl import failed")
        self.assertEqual(self.steps(self.complete()), ["manifest"])
        self.assertEqual(len(os.listdir(self.path("backups/new"))), 1)
        del self.fake_udl["exit"]
        now = mac_pull.time.time()
        with mock.patch.object(mac_pull.time, "time", lambda: now + 90000):
            self.assertIn("import", self.steps(self.complete()))

    def test_bad_receipts_are_refused(self):
        for alter, text in (({"path": "/tmp/x.mp3"}, "another file"), ({"size": 1}, "another file"),
                            ({"sha256": "0" * 64}, "another file"), ({"contentKey": "row-1"}, "no valid contentKey"),
                            ({"soundcloudId": "13"}, "unknown or repeated"), ({"extra": 1}, "invalid receipt")):
            with self.subTest(alter):
                self.fake_udl["alter"] = alter
                self.fails(text)
                self.assertFalse(any("contentKey" in r for r in self.saved()["received"].values()))
        self.fake_udl.update(alter={}, no_receipts=True)
        self.fails("no receipts", ["manifest", "preview"])

    def test_changed_content_key_is_refused(self):
        self.complete()
        self.audio["13"] = b"thirteen"
        self.manifest["files"]["13"] = entry("13", self.audio["13"])
        self.fake_udl["alter"] = {"contentKey": "0" * 64}
        self.fails("another contentKey")
        self.assertEqual(self.saved()["received"]["11"]["contentKey"], key("11"))

    def test_preview_guards_the_import(self):
        for change, text in (({"target_dir": "/elsewhere"}, "target_dir"), ({"source_id": "other"}, "another source"),
                             ({"rekordbox_db_dir": ""}, "Rekordbox folder"), ({"backup_dir": "relative"}, "backup folder")):
            with self.subTest(change):
                saved = dict(self.fake_udl["plan"])
                self.fake_udl["plan"].update(change)
                self.assertNotIn("import", self.steps(self.fails(text)))
                self.fake_udl["plan"] = saved

    def test_disk_floor(self):
        with mock.patch.object(mac_pull, "free_bytes", lambda path: 300):  # one byte short of floor + file
            calls = self.fails("not enough free disk space to copy")
            self.assertNotIn("file", self.steps(calls))
        with mock.patch.object(mac_pull, "free_bytes", lambda path: 1000):  # copies fit, the backup does not
            calls = self.fails("Rekordbox backup")
            self.assertEqual(self.steps(calls), ["manifest", "file", "file", "ack", "preview"])

    def test_manifest_can_only_grow(self):
        self.complete()
        good = copy.deepcopy(self.manifest)

        def refused(text):
            self.fails(text, ["manifest"])
            self.manifest = copy.deepcopy(good)

        self.manifest["batches"][0]["revision"] = "f" * 64
        refused("batch 1 changed")
        self.manifest["batches"].insert(0, batch(2, "21"))
        refused("batch 1 changed")
        del self.manifest["files"]["11"]
        refused("file 11 disappeared")
        self.manifest["files"]["11"]["sha256"] = "0" * 64
        refused("file 11 changed")
        self.manifest.update(batches=[], files={})
        refused("batch disappeared")
        self.manifest["batches"][0]["window"] = ["13", "99", "12", "11"]
        self.complete()
        good = copy.deepcopy(self.manifest)
        del self.manifest["batches"][0]["window"]
        refused("batch 1 changed")
        self.manifest["batches"].append(batch(2, "21"))
        self.assertEqual(self.steps(self.complete()), ["manifest", "preview", "import"])

    def test_invalid_manifests(self):
        def edit(change):
            value = copy.deepcopy(self.manifest)
            change(value)
            return json.dumps(value)

        def rename(name):
            return edit(lambda m: m["files"]["11"].update(path=name))

        cases = [
            "", "[]", "{", '{"version":1,"version":1}', '{"version":NaN}',
            edit(lambda m: m.update(version=True)), edit(lambda m: m.update(extra=1)),
            edit(lambda m: m.update(sourceId="other")), edit(lambda m: m.update(library="/other")),
            edit(lambda m: m.update(url="https://soundcloud.com/other/likes")),
            edit(lambda m: m["batches"][0].update(revision="A" * 64)),
            edit(lambda m: m["batches"][0].update(selected=[])),
            edit(lambda m: m["batches"][0].update(window=["11", "12", "13"])),
            edit(lambda m: m["batches"][0].update(window=["13"])),
            edit(lambda m: m["batches"][0]["selected"].reverse()),
            edit(lambda m: m["batches"][0]["selected"][1].update(soundcloudId="13")),
            edit(lambda m: m["batches"][0]["selected"][0].update(soundcloudId="-oProxy")),
            edit(lambda m: m["batches"][0]["selected"][0].update(position=True)),
            edit(lambda m: m["files"].update({"99": entry("99", b"x")})),
            edit(lambda m: m["files"]["11"].update(size=0)), edit(lambda m: m["files"]["11"].update(size=1.0)),
            edit(lambda m: m["files"]["11"].update(sha256="0" * 63)),
            rename("../Title [11].mp3"), rename("a/Title [11].mp3"), rename(".Title [11].mp3"), rename("Title [12].mp3"),
            rename("Title [11].exe"), rename(" [11].mp3"), rename("Ti\ntle [11].mp3"), rename("a:b [11].mp3"),
            rename("é" * 130 + " [11].mp3"), rename(None),
        ]
        for raw in cases:
            with self.subTest(raw[:300]):
                self.ssh["raw"] = raw or " "
                self.fails("remote manifest", ["manifest"])
                self.assertEqual(os.listdir(self.target), [])
                self.assertFalse(os.path.exists(self.path("state/state.json")))

    def test_unicode_names(self):
        self.manifest["files"]["11"] = entry("11", self.audio["11"], "Žluťoučký – ÉP")
        calls = self.complete()
        self.assertEqual(calls[3]["body"]["items"][0]["path"], self.path("Likes/Žluťoučký – ÉP [11].mp3"))

    def test_invalid_config(self):
        good = dict(self.config)
        os.mkdir(self.path("open"), 0o755)
        os.symlink(self.target, self.path("alias"))
        os.mkdir(self.path("Likes/state"), 0o700)
        for change in ({"host": "-oProxyCommand=x"}, {"host": "a b"}, {"remoteCommand": "export"},
                       {"remoteCommand": "/opt/x;id"}, {"remoteCommand": "/opt/../x"}, {"url": "http://example.com"},
                       {"library": "relative"}, {"target": self.path("missing")}, {"target": self.path("open")},
                       {"target": self.path("alias")}, {"target": self.target + "/"}, {"stateDir": self.path("open")},
                       {"stateDir": self.path("Likes/state")}, {"stateDir": self.target}, {"udl": "udl"},
                       {"udl": self.path("udl.yaml")}, {"udlConfig": self.path("missing")},
                       {"snapshotCommand": "true"}, {"extra": "x"}, {"udl": 1}):
            with self.subTest(change):
                self.config = dict(good, **change)
                code, calls, _ = self.run_pass()
                self.assertEqual((code, calls), (2, []))
        self.config = good
        self.run_pass()
        os.chmod(self.path("config.json"), 0o644)
        with contextlib.redirect_stderr(io.StringIO()):
            self.assertEqual(mac_pull.main(["--config", self.path("config.json")]), 2)

    def test_state_is_not_reset_or_reused(self):
        self.complete()
        self.config["library"] = self.manifest["library"] = "/srv/other"
        self.fails("another url, library or target", [])
        self.config["library"] = self.manifest["library"] = LIBRARY
        self.write("state/state.json", b"{")
        self.fails("state is not valid JSON", [])
        self.assertEqual(self.read("state/state.json"), b"{")

    def test_only_one_pass_runs(self):
        with open(self.path("state/lock"), "w") as held:
            fcntl.flock(held, fcntl.LOCK_EX)
            self.assertEqual(self.complete(), [])
        self.assertIn("import", self.steps(self.complete()))


if __name__ == "__main__":
    unittest.main()
