#!/usr/bin/env python3
"""One pass over confirmed server downloads. Run with the Likes helper lock."""
import argparse
import fcntl
import json
import os
import re
import subprocess
import sys
import tempfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import mac_pull as base

SOURCE = re.compile(r"[A-Za-z0-9][A-Za-z0-9_-]{0,71}")
SPOTIFY = re.compile(r"[A-Za-z0-9]{22}")


def config(path):
    cfg = base.parse_json(base.read_private(path, "sources config"), "sources config")
    base.need(base.has_keys(cfg, ("host", "remoteCommand", "udl", "udlConfig", "stateDir",
                                  "snapshotCommand", "sources")), "invalid sources configuration")
    base.need(base.matches(base.HOST, cfg["host"]) and base.matches(base.COMMAND, cfg["remoteCommand"])
              and base.clean_absolute(cfg["remoteCommand"]), "invalid SSH destination")
    base.private_dir(cfg["stateDir"], "stateDir")
    for key in ("udl", "udlConfig", "snapshotCommand"):
        base.need(base.clean_absolute(cfg[key]) and os.path.isfile(cfg[key]), "invalid " + key)
    base.read_private(cfg["udlConfig"], "UDL configuration")
    ids = cfg["sources"]
    base.need(isinstance(ids, list) and ids and all(base.matches(SOURCE, s) and s != base.SOURCE_ID for s in ids)
              and len(ids) == len(set(ids)), "expected unique source IDs")
    return cfg


def validate(m, source, binding, previous):
    base.need(base.has_keys(m, ("sourceId", "binding", "files")) and m["sourceId"] == source
              and m["binding"] == binding and base.matches(base.SHA256, binding), "different source")
    files = m["files"]
    base.need(isinstance(files, list) and files[:len(previous)] == previous, "manifest changed earlier files")
    seen, names = set(), set()
    for f in files:
        base.need(base.has_keys(f, ("id", "position", "path", "size", "sha256"))
                  and base.matches(SPOTIFY if source.startswith("spotify-") else base.TRACK_ID, f["id"])
                  and base.matches(base.SHA256, f["sha256"]) and base.positive(f["position"])
                  and base.positive(f["size"]) and f["size"] <= 512 << 20, "invalid file identity")
        name = f["path"]
        base.need(isinstance(name, str) and name == os.path.basename(name) and not name.startswith(".")
                  and not any(c in name for c in "\\\r\n\x00") and name.lower().endswith((".mp3", ".flac", ".m4a"))
                  and f["id"] not in seen and base.name_key(name) not in names, "unsafe or ambiguous file")
        names.add(base.name_key(name))
        seen.add(f["id"])
    return files


class Sources:
    remote = base.Pull.remote

    def __init__(self, cfg, lock):
        self.cfg, self.lock_fd = cfg, lock
        self.root = cfg["stateDir"]
        self.stop = os.path.join(self.root, "import-stopped")
        self.cwd = os.path.dirname(cfg["udlConfig"])

    def local(self, *args):
        return subprocess.run([self.cfg["udl"], "--config", self.cfg["udlConfig"], *args],
                              cwd=self.cwd, stdin=subprocess.DEVNULL, capture_output=True,
                              timeout=base.LOCAL_SECONDS, pass_fds=(self.lock_fd,))

    def sync(self, source):
        prefix = os.path.join(self.root, "source-" + source)
        state_path, manifest = prefix + ".json", prefix + "-manifest.json"
        history = self.local("library", "phone-history", source)
        base.need(history.returncode == 0, "cannot verify local source history")
        local = base.parse_json(history.stdout, "history")
        base.need(local["sourceId"] == source, "different local source")
        binding = local["binding"]
        try:
            state = base.parse_json(base.read_private(state_path, "receiver state"), "receiver state")
        except FileNotFoundError:
            state = dict(binding=binding, files=[], received=0, imported=0, snapshot=False)
        base.need(state["binding"] == binding and 0 <= state["imported"] <= state["received"] <= len(state["files"]),
                  "local state no longer matches")
        if state["snapshot"]:
            self.snapshot(state_path, state)
        data = bytearray()
        with tempfile.TemporaryFile(dir=self.root) as stream:
            stream.write(history.stdout)
            stream.seek(0)
            self.remote([source, "refresh"], data.extend, base.MAX_JSON, stream)
        remote = base.parse_json(bytes(data), "handoff")
        files = validate(remote, source, binding, state["files"])
        if files != state["files"]:
            state["files"] = files
            base.write_private(state_path, state)
        if state["imported"] == len(files):
            return
        base.write_private(manifest, dict(remote, files=files[state["imported"]:]))
        for entry in files[state["received"]:]:
            # A lost reply can leave an installed file with a pending
            # history append. Recover from the receipt without copying it again.
            resume = self.local("library", "phone-receive", source, manifest, entry["id"], "-")
            if resume.returncode:
                base.need(entry["id"] not in local["ids"], "already in local history")
                self.receive(source, manifest, entry)
            state["received"] += 1
            base.write_private(state_path, state)
        base.need(not os.path.lexists(self.stop), "check the previous import before continuing")
        args = ["rekordbox", "import-source", source, "--phone-manifest", manifest, "--new-only", "--analyse", "--force"]
        preview = self.local("--json", "--dry-run", *args)
        base.need(preview.returncode == 0, "waiting for a safe import preview")
        plan = base.parse_json(preview.stdout, "preview")["plan"]
        expected = {f["id"] for f in files[state["imported"]:]}
        base.need(plan["source_id"] == source and plan["append_only"] is True and not plan["summary"]["date_changes"]
                  and {r["spotify_id"] for r in plan["rows"]} == expected
                  and all(r["status"] == "import" for r in plan["rows"]), "review existing or unexpected rows")
        backup = plan["backup_dir"]
        base.need(os.path.isdir(backup) and base.free_bytes(backup) - base.tree_bytes(plan["rekordbox_db_dir"])
                  >= base.MIN_FREE, "insufficient space for backup")
        before = set(os.listdir(backup))
        # Fail closed if killed after commit. This same marker also stops the
        # Likes helper from writing over a library that may need restoration.
        base.write_private(self.stop, dict(source=source, backupDir=backup,
                                            reason="Check the interrupted import and analysis before resuming."))
        result = self.local("--json", *args)
        if result.returncode:
            if set(os.listdir(backup)) == before:
                os.unlink(self.stop)  # process guard refused before backup
            raise base.PullError("import deferred or failed; check the backup and stop marker")
        reply = base.parse_json(result.stdout, "import result")
        base.need(reply.get("applied") and reply.get("backup_path") and len(reply["rows"]) == len(expected)
                  and len(reply["analysis"]["tracks"]) == len(expected)
                  and all(t["status"] == "analysed" for t in reply["analysis"]["tracks"]),
                  "incomplete import or analysis; check the backup")
        state.update(imported=len(files), snapshot=True)
        base.write_private(state_path, state)
        os.unlink(self.stop)
        self.snapshot(state_path, state)

    def receive(self, source, manifest, f):
        base.need(base.free_bytes(self.root) - f["size"] >= base.MIN_FREE, "insufficient disk space")
        with tempfile.NamedTemporaryFile(dir=self.root) as part:
            n = self.remote([source, "file", f["id"], f["sha256"]], part.write, f["size"])
            base.need(n == f["size"], "short transfer")
            part.flush()
            base.sync_fd(part.fileno())
            base.verify_file(part.name, f)
            result = self.local("library", "phone-receive", source, manifest, f["id"], part.name)
            base.need(result.returncode == 0, "recording could not be installed safely")

    def snapshot(self, path, state):
        result = subprocess.run([self.cfg["snapshotCommand"]], stdin=subprocess.DEVNULL,
                                timeout=base.LOCAL_SECONDS, pass_fds=(self.lock_fd,))
        base.need(not result.returncode, "snapshot failed")
        state["snapshot"] = False
        base.write_private(path, state)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--config", required=True)
    cfg = config(parser.parse_args().config)
    lock = os.open(os.path.join(cfg["stateDir"], "lock"), os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    try:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return 0
        worker = Sources(cfg, lock)
        code = 0
        for source in cfg["sources"]:
            try:
                worker.sync(source)
            except (base.PullError, OSError, subprocess.SubprocessError, KeyError, TypeError, ValueError):
                print(source + ": waiting for a verified transfer or safe import", file=sys.stderr)
                code = 1
        return code
    finally:
        os.close(lock)


if __name__ == "__main__":
    sys.exit(main())
