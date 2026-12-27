#!/usr/bin/env python3
"""Copy verified SoundCloud Likes to this Mac and import them with udl.

Usage: mac_pull.py --config private.json

One pass, then exit. launchd starts the next one. See MAC.md.
"""

from __future__ import annotations

import argparse
import contextlib
import errno
import fcntl
import hashlib
import json
import os
import posixpath
import re
import select
import stat
import subprocess
import sys
import tempfile
import time
import unicodedata

SSH = "/usr/bin/ssh"
SOURCE_ID = "soundcloud-likes"
MIN_FREE = 2 << 30  # bytes left free after a copy or a Rekordbox backup
MAX_JSON = 16 << 20
IDLE_SECONDS = 120
TRANSFER_SECONDS = 3600
LOCAL_SECONDS = 1800
CHUNK = 1 << 20
DAY = 86400  # wait after a failure that costs a full Rekordbox backup
ANALYSIS_TRIES = 3
UDL_PARTIAL = 5  # exitcode.PartialSuccess: valid output, some Likes refused

REQUIRED = {"host", "remoteCommand", "url", "library", "target", "stateDir", "udl", "udlConfig"}
OPTIONAL = {"snapshotCommand"}
AUDIO = (".mp3", ".m4a", ".flac", ".wav", ".aiff")

HOST = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]*")
COMMAND = re.compile(r"(?:/[A-Za-z0-9._+-]+)+")
URL = re.compile(r"https://soundcloud\.com/[A-Za-z0-9_-]+/likes/?")
TRACK_ID = re.compile(r"[1-9][0-9]{0,31}")
SHA256 = re.compile(r"[0-9a-f]{64}")
PART = re.compile(r"\.udl-likes-[0-9]+\.part")


class PullError(Exception):
    """A problem to report. Nothing after it is treated as complete."""


class Offline(PullError):
    """ssh itself failed, so another request now would fail too."""


def need(ok, message):
    if not ok:
        raise PullError(message)


def log(message):
    print(message, flush=True)


# --- Validation ---------------------------------------------------------------


def parse_json(data, what):
    def unique(pairs):
        out = dict(pairs)
        if len(out) != len(pairs):
            raise ValueError("repeated key")
        return out

    def constant(name):
        raise ValueError("invalid number " + name)

    try:
        return json.loads(data.decode("utf-8"), object_pairs_hook=unique, parse_constant=constant)
    except (ValueError, RecursionError) as err:
        raise PullError("%s is not valid JSON: %s" % (what, err)) from None


def has_keys(value, required, optional=frozenset()):
    return isinstance(value, dict) and set(required) <= set(value) <= set(required) | set(optional)


def matches(pattern, value):
    return isinstance(value, str) and pattern.fullmatch(value) is not None


def positive(value):
    return type(value) is int and 0 < value < 1 << 63


def clean_absolute(path):
    return (isinstance(path, str) and path.startswith("/") and not path.startswith("//")
            and posixpath.normpath(path) == path and not any(ord(c) < 32 for c in path))


def name_key(name):
    """APFS can treat two spellings of a name as the same file."""
    return unicodedata.normalize("NFC", unicodedata.normalize("NFC", name).casefold())


def valid_name(name, track_id):
    if not isinstance(name, str) or name != name.strip() or name.startswith("."):
        return False
    if any(c in '/\\:*?"<>|' or unicodedata.category(c) in ("Cc", "Cs") for c in name):
        return False
    if any(c.isspace() and c != " " for c in name):
        return False
    if max(len(unicodedata.normalize(form, name).encode()) for form in ("NFC", "NFD")) > 255:
        return False
    stem, ext = os.path.splitext(name)
    suffix = " [%s]" % track_id
    return ext in AUDIO and stem.endswith(suffix) and stem[: -len(suffix)].strip() != ""


def validate_manifest(raw, cfg):
    def check(ok, message):
        need(ok, "remote manifest: " + message)

    check(has_keys(raw, ("version", "sourceId", "url", "library", "batches", "files")), "unexpected fields")
    check(type(raw["version"]) is int and raw["version"] == 1, "unsupported version")
    check(raw["sourceId"] == SOURCE_ID, "unexpected sourceId")
    check(raw["url"] == cfg["url"], "url differs from the configuration")
    check(raw["library"] == cfg["library"], "library differs from the configuration")
    check(isinstance(raw["batches"], list) and isinstance(raw["files"], dict), "invalid batches or files")
    approved = set()
    for number, batch in enumerate(raw["batches"], 1):
        where = "batch %d " % number
        check(has_keys(batch, ("revision", "selected"), ("window",)), where + "has unexpected fields")
        check(matches(SHA256, batch["revision"]), where + "has an invalid revision")
        check(isinstance(batch["selected"], list) and batch["selected"], where + "selects nothing")
        window = batch.get("window", [])
        check(isinstance(window, list) and all(matches(TRACK_ID, i) for i in window)
              and len(set(window)) == len(window), where + "has an invalid window")
        place = {track_id: at for at, track_id in enumerate(window)}
        seen, position, last = set(), 0, -1
        for like in batch["selected"]:
            check(has_keys(like, ("soundcloudId", "position")), where + "has an invalid Like")
            track_id = like["soundcloudId"]
            check(matches(TRACK_ID, track_id) and track_id not in seen, where + "has an invalid or repeated ID")
            check(positive(like["position"]) and like["position"] > position, where + "is not in position order")
            check(not window or place.get(track_id, -1) > last, where + "disagrees with its window")
            seen.add(track_id)
            position, last = like["position"], place.get(track_id, -1)
        approved |= seen
    names = set()
    for track_id, entry in raw["files"].items():
        where = "file %r " % track_id
        check(track_id in approved, where + "belongs to no batch")
        check(has_keys(entry, ("path", "size", "sha256")), where + "has unexpected fields")
        check(valid_name(entry["path"], track_id), where + "has an unsafe name or the wrong ID")
        check(positive(entry["size"]) and matches(SHA256, entry["sha256"]), where + "has an invalid size or digest")
        check(name_key(entry["path"]) not in names, where + "shares its name with another Like")
        names.add(name_key(entry["path"]))
    return raw


def require_monotonic(old, new):
    """The server may append batches and add files. It may change nothing else."""
    if old is None:
        return
    need(len(new["batches"]) >= len(old["batches"]), "remote manifest: a known batch disappeared")
    for number, (before, after) in enumerate(zip(old["batches"], new["batches"]), 1):
        if "window" not in before:  # udl allows this optional field to arrive later
            after = {k: v for k, v in after.items() if k != "window"}
        need(before == after, "remote manifest: known batch %d changed" % number)
    for track_id, entry in old["files"].items():
        need(track_id in new["files"], "remote manifest: known file %s disappeared" % track_id)
        need(new["files"][track_id] == entry, "remote manifest: known file %s changed" % track_id)


# --- Local files --------------------------------------------------------------


def disk_path(path):
    """The directory's real path, in the spelling stored on disk where possible."""
    if hasattr(fcntl, "F_GETPATH"):
        fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
        try:
            return os.fsdecode(fcntl.fcntl(fd, fcntl.F_GETPATH, bytes(1024)).split(b"\0", 1)[0])
        finally:
            os.close(fd)
    return os.path.realpath(path)


def private_dir(path, what):
    need(clean_absolute(path), what + " must be a clean absolute path")
    try:
        info = os.lstat(path)
        need(stat.S_ISDIR(info.st_mode), what + " must be a directory, not a link")
        need(info.st_uid == os.getuid() and not info.st_mode & 0o077, what + " must be yours alone (chmod 700)")
        need(disk_path(path) == path, "%s must be spelled as on disk, without links: %s" % (what, disk_path(path)))
    except OSError as err:
        raise PullError("%s: %s" % (what, err)) from None


def read_private(path, what):
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
        with os.fdopen(fd, "rb") as f:
            info = os.fstat(f.fileno())
            need(stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid() and not info.st_mode & 0o077,
                 what + " must be a regular file that only you can access (chmod 600)")
            data = f.read(MAX_JSON + 1)
    except FileNotFoundError:
        raise
    except OSError as err:
        raise PullError("%s: %s" % (what, err)) from None
    need(len(data) <= MAX_JSON, what + " is too large")
    return data


def load_config(path):
    try:
        cfg = parse_json(read_private(path, "config"), "config")
    except FileNotFoundError:
        raise PullError("config not found: " + path) from None
    need(has_keys(cfg, REQUIRED, OPTIONAL), "config needs exactly these keys: %s; optional: %s"
         % (", ".join(sorted(REQUIRED)), ", ".join(sorted(OPTIONAL))))
    need(all(isinstance(v, str) and v for v in cfg.values()), "config values must be non-empty strings")
    need(matches(HOST, cfg["host"]), "host must be a plain SSH alias")
    need(matches(COMMAND, cfg["remoteCommand"]) and clean_absolute(cfg["remoteCommand"]),
         "remoteCommand must be an absolute path without shell characters")
    need(matches(URL, cfg["url"]), "url must be a SoundCloud Likes address")
    need(clean_absolute(cfg["library"]), "library must be a clean absolute path")
    private_dir(cfg["target"], "target")
    private_dir(cfg["stateDir"], "stateDir")
    a, b = name_key(cfg["target"]) + "/", name_key(cfg["stateDir"]) + "/"
    need(not a.startswith(b) and not b.startswith(a), "target and stateDir must not contain each other")
    for key in ("udl", "snapshotCommand"):
        if key in cfg:
            need(clean_absolute(cfg[key]) and os.path.isfile(cfg[key]) and os.access(cfg[key], os.X_OK),
                 key + " must be the absolute path of an executable")
    need(clean_absolute(cfg["udlConfig"]) and os.path.isfile(cfg["udlConfig"]),
         "udlConfig must be the absolute path of a file")
    return cfg


def sync_fd(fd):
    """fsync alone leaves data in the drive's cache on macOS."""
    if hasattr(fcntl, "F_FULLFSYNC"):
        with contextlib.suppress(OSError):  # not every filesystem supports it
            fcntl.fcntl(fd, fcntl.F_FULLFSYNC)
            return
    os.fsync(fd)


def sync_dir(path):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        sync_fd(fd)
    finally:
        os.close(fd)


def write_private(path, value):
    data = json.dumps(value, ensure_ascii=False, indent=1).encode() + b"\n"
    tmp = path + ".tmp"  # the lock makes a fixed name safe
    with contextlib.suppress(FileNotFoundError):
        os.unlink(tmp)
    with os.fdopen(os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600), "wb") as f:
        f.write(data)
        f.flush()
        sync_fd(f.fileno())
    os.replace(tmp, path)
    sync_dir(os.path.dirname(path))


def verify_file(path, entry):
    """Read the file again from its path and compare it with the manifest."""
    name = entry["path"]
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as f:
        before = os.fstat(f.fileno())
        need(stat.S_ISREG(before.st_mode), "%s is not a regular file" % name)
        need(before.st_size == entry["size"], "%s differs from its verified size" % name)
        digest = hashlib.sha256()
        for chunk in iter(lambda: f.read(CHUNK), b""):
            digest.update(chunk)
        after = os.fstat(f.fileno())
    need((before.st_size, before.st_mtime_ns) == (after.st_size, after.st_mtime_ns), "%s changed while reading" % name)
    need(digest.hexdigest() == entry["sha256"], "%s differs from its verified digest" % name)


def due(after):
    """Whether a saved retry time has come. A clock set back does not block it."""
    return not time.time() < after <= time.time() + DAY


def free_bytes(path):
    info = os.statvfs(path)
    return info.f_bavail * info.f_frsize


def tree_bytes(root):
    def fail(err):
        raise err

    total = 0
    for folder, _, files in os.walk(root, onerror=fail):
        for name in files:
            with contextlib.suppress(FileNotFoundError):
                total += os.lstat(os.path.join(folder, name)).st_size
    return total


# --- The pass -----------------------------------------------------------------


class Pull:
    def __init__(self, cfg, lock_fd):
        self.cfg = cfg
        self.lock_fd = lock_fd
        self.errors = []
        self.state_path = os.path.join(cfg["stateDir"], "state.json")
        self.manifest_path = os.path.join(cfg["stateDir"], "recent-manifest.json")
        self.stop_path = os.path.join(cfg["stateDir"], "import-stopped")
        self.state = self.load_state()

    def load_state(self):
        binding = {key: self.cfg[key] for key in ("url", "library", "target")}
        try:
            state = parse_json(read_private(self.state_path, "state"), "state")
        except FileNotFoundError:
            return {"version": 1, "binding": binding, "manifest": None, "received": {}, "acked": {},
                    "importedBatches": 0, "importAfter": 0, "analysisTries": 0, "analysisAfter": 0,
                    "snapshotPending": False}
        need(has_keys(state, ("version", "binding", "manifest", "received", "acked", "importedBatches",
                              "importAfter", "analysisTries", "analysisAfter", "snapshotPending")) and state["version"] == 1, "state.json has an unknown format")
        need(state["binding"] == binding, "state.json belongs to another url, library or target")
        return state

    def save(self):
        write_private(self.state_path, self.state)

    def problem(self, err):
        self.errors.append(str(err))
        print("mac_pull: %s" % err, file=sys.stderr, flush=True)

    def run(self):
        try:
            self.sync()
        except (PullError, OSError, subprocess.SubprocessError) as err:
            self.problem(err)
        # Runs last, so one snapshot covers the pass, and also after a failure,
        # so an import that already happened still gets its snapshot.
        try:
            self.snapshot()
        except (PullError, OSError, subprocess.SubprocessError) as err:
            self.problem(err)
        return 1 if self.errors else 0

    def sync(self):
        manifest = self.fetch_manifest()
        if not manifest["batches"]:
            return
        verified = self.receive(manifest["files"])
        self.ack()  # the server learns of the copies before Rekordbox changes
        received = self.state["received"]
        waiting = [i for i in verified if "contentKey" not in received[i]]
        if waiting or self.state["importedBatches"] < len(manifest["batches"]) or self.analysis_due():
            need(not os.path.lexists(self.stop_path), "imports are stopped; see " + self.stop_path)
            if not due(self.state["importAfter"]):
                log("The last import failed after its backup. Next try: "
                    + time.strftime("%Y-%m-%d %H:%M", time.localtime(self.state["importAfter"])))
                return
            self.import_likes(manifest, verified)
            self.ack()

    def analysis_due(self):
        return 0 < self.state["analysisTries"] < ANALYSIS_TRIES and due(self.state["analysisAfter"])

    # Server

    def remote(self, args, sink, limit, stdin=subprocess.DEVNULL):
        command = [SSH, "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ForwardAgent=no",
                   "-o", "ClearAllForwardings=yes", "-o", "ConnectTimeout=15", "-o", "ServerAliveInterval=15",
                   "-o", "ServerAliveCountMax=4", "--", self.cfg["host"], "sudo", "-n", self.cfg["remoteCommand"]]
        what = "remote " + args[0]
        deadline = time.monotonic() + TRANSFER_SECONDS
        total = 0
        proc = subprocess.Popen(command + args, stdin=stdin, stdout=subprocess.PIPE, bufsize=0)
        try:
            fd = proc.stdout.fileno()
            while True:
                wait = min(IDLE_SECONDS, deadline - time.monotonic())
                need(wait > 0 and select.select([fd], [], [], wait)[0], what + " timed out")
                chunk = os.read(fd, CHUNK)
                if not chunk:
                    break
                total += len(chunk)
                need(total <= limit, what + " sent more data than expected")
                sink(chunk)
            code = proc.wait(timeout=IDLE_SECONDS)
        finally:
            if proc.poll() is None:
                proc.kill()
                proc.wait()
            proc.stdout.close()
        if code == 255:
            raise Offline(what + ": ssh failed")
        need(code == 0, "%s failed with exit code %d" % (what, code))
        return total

    def fetch_manifest(self):
        data = bytearray()
        self.remote(["manifest"], data.extend, MAX_JSON)
        manifest = validate_manifest(parse_json(bytes(data), "remote manifest"), self.cfg)
        require_monotonic(self.state["manifest"], manifest)
        if manifest != self.state["manifest"]:
            self.state["manifest"] = manifest
            self.save()
        return manifest

    def ack(self):
        items = []
        for track_id, entry in self.state["received"].items():
            if self.state["acked"].get(track_id) != entry.get("contentKey", "blocked" if entry.get("blocked") else ""):
                item = dict(entry, soundcloudId=track_id, path=os.path.join(self.cfg["target"], entry["path"]))
                items.append(item)
        if not items:
            return
        with tempfile.TemporaryFile() as body:
            body.write(json.dumps({"version": 1, "items": items}, ensure_ascii=False).encode())
            body.seek(0)
            self.remote(["ack"], lambda chunk: None, MAX_JSON, stdin=body)
        for item in items:
            self.state["acked"][item["soundcloudId"]] = item.get("contentKey", "blocked" if item.get("blocked") else "")
        self.save()
        log("Acknowledged %d Likes." % len(items))

    # Files

    def receive(self, files):
        """Return the IDs whose files are in place and match, copying new ones."""
        target, received = self.cfg["target"], self.state["received"]
        todo = [i for i in files if "contentKey" not in received.get(i, {})]
        if not todo:
            return []
        present = {}
        for name in os.listdir(target):
            if PART.fullmatch(name):
                os.unlink(os.path.join(target, name))  # left by an interrupted pass
            else:
                present[name_key(name)] = name
        verified, online = [], True
        for track_id in todo:
            entry = files[track_id]
            path = os.path.join(target, entry["path"])
            try:
                found = present.get(name_key(entry["path"]))
                if found is None:
                    if not online:
                        continue
                    self.copy(track_id, entry, path)
                else:
                    need(found == entry["path"], "%s: the target already has %s" % (entry["path"], found))
                verify_file(path, entry)
                if track_id not in received:
                    if found is not None:
                        sync_dir(target)  # linked by a pass that stopped before saving
                    received[track_id] = dict(entry)
                    self.save()
                    log("Received %s" % entry["path"])
                verified.append(track_id)
            except (PullError, OSError) as err:
                online = online and not isinstance(err, Offline)
                self.problem("Like %s: %s" % (track_id, err))
        return verified

    def copy(self, track_id, entry, path):
        target = self.cfg["target"]
        need(free_bytes(target) - entry["size"] >= MIN_FREE, "not enough free disk space to copy")
        part = os.path.join(target, ".udl-likes-%s.part" % track_id)
        fd = os.open(part, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        try:
            with os.fdopen(fd, "wb") as f:
                digest = hashlib.sha256()

                def sink(chunk):
                    f.write(chunk)
                    digest.update(chunk)

                size = self.remote(["file", track_id, entry["sha256"]], sink, entry["size"])
                need(size == entry["size"], "the transfer stopped early")
                need(digest.hexdigest() == entry["sha256"], "the transfer has the wrong digest")
                f.flush()
                sync_fd(f.fileno())
            verify_file(part, entry)
            try:
                os.link(part, path)  # unlike rename, never replaces a file
            except OSError as err:
                if err.errno == errno.EEXIST:
                    raise PullError("the target already has this name") from None
                raise
        finally:
            os.unlink(part)
        sync_dir(target)

    # Rekordbox

    def udl(self, dry_run):
        """Return udl's exit code and its JSON object, or None without one."""
        command = [self.cfg["udl"], "--config", self.cfg["udlConfig"], "--json"]
        if dry_run:
            command.append("--dry-run")
        command += ["rekordbox", "import-likes", "--recent-manifest", self.manifest_path, "--analyse", "--force"]
        # A write has no time limit, because stopping it halfway is worse than
        # waiting. udl inherits the lock, so no other pass starts beside it. It
        # also looks for a Rekordbox configuration in its working directory.
        done = subprocess.run(command, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, pass_fds=(self.lock_fd,),
                              cwd=os.path.dirname(self.cfg["udlConfig"]), timeout=LOCAL_SECONDS if dry_run else None)
        try:
            result = parse_json(done.stdout, "udl output")
        except PullError:
            result = None
        return done.returncode, result if isinstance(result, dict) else None

    def preview(self):
        """Check what udl would write to, and return its plan and receipts."""
        code, result = self.udl(dry_run=True)
        need(code in (0, UDL_PARTIAL), "udl preview failed with exit code %d" % code)
        plan = (result or {}).get("plan")
        need(isinstance(plan, dict) and isinstance(plan.get("rows"), list)
             and all(isinstance(row, dict) for row in plan["rows"]), "udl preview has no plan")
        need(plan.get("source_id") == SOURCE_ID, "udlConfig selects another source")
        need(plan.get("target_dir") == self.cfg["target"],
             "udlConfig has target_dir %r, expected %r" % (plan.get("target_dir"), self.cfg["target"]))
        need(clean_absolute(plan.get("rekordbox_db_dir")) and os.path.isdir(plan["rekordbox_db_dir"]),
             "udl preview has no Rekordbox folder")
        need(clean_absolute(plan.get("backup_dir")), "udl preview has no absolute backup folder")
        return plan, result.get("receipts")

    def import_likes(self, manifest, verified):
        received = self.state["received"]
        # A failed or altered copy is left out, so udl keeps its date and waits.
        files = {i: entry for i, entry in manifest["files"].items()
                 if i in verified or "contentKey" in received.get(i, {})}
        write_private(self.manifest_path, dict(manifest, files=files))
        plan, receipts = self.preview()
        imported = self.read_receipts(receipts, files)
        rows = [row.get("outcome") for row in plan["rows"]]
        # Receipts we did not know of come from a pass that stopped early. Its
        # analysis may be unfinished too.
        if plan.get("new_batch") or "import" in rows or "recover" in rows or imported or self.analysis_due():
            imported = self.write_library(plan, files)
        for track_id, key in imported.items():
            received[track_id].pop("blocked", None)
            received[track_id]["contentKey"] = key
        for row in plan["rows"]:
            track_id = row.get("soundcloud_id")
            if (row.get("outcome") in ("refused", "not_reserved") and track_id in received
                    and "contentKey" not in received[track_id]):
                received[track_id]["blocked"] = True
        self.state["importedBatches"] = len(manifest["batches"])
        self.save()
        log("Imported %d Likes." % len(imported))
        refused = rows.count("refused") + rows.count("not_reserved")
        if refused:
            self.problem("udl refused %d Likes; preview its import-likes for the reasons" % refused)

    def write_library(self, plan, files):
        backups = plan["backup_dir"]
        parent = backups
        while not os.path.isdir(parent):
            parent = os.path.dirname(parent)
        need(free_bytes(parent) - tree_bytes(plan["rekordbox_db_dir"]) >= MIN_FREE,
             "not enough free disk space for a Rekordbox backup")

        def listing():
            return set(os.listdir(backups)) if os.path.isdir(backups) else set()

        retry = self.analysis_due()
        before = listing()
        code, result = self.udl(dry_run=False)
        analysis = (result or {}).get("analysis")
        status = analysis.get("status") if isinstance(analysis, dict) else None
        if status == "aborted":
            write_private(self.stop_path, {"reason": analysis.get("error"), "backup": result.get("backup_path"),
                                           "next": "Restore the Rekordbox backup, then delete this file."})
            raise PullError("the Rekordbox library needs its backup restored; see " + self.stop_path)
        if code not in (0, UDL_PARTIAL):
            if listing() - before:
                # Trying again on every pass would fill the disk with backups.
                self.state["importAfter"] = int(time.time()) + DAY
                self.save()
            raise PullError("udl import failed with exit code %d" % code)
        need(status in ("complete", "incomplete", "failed"), "udl import returned no analysis status")
        imported = self.read_receipts(result.get("receipts"), files)
        if status == "complete":
            self.state.update(analysisTries=0, analysisAfter=0)
        else:
            tries = 1 if imported else self.state["analysisTries"] + 1
            self.state.update(analysisTries=tries, analysisAfter=int(time.time()) + DAY)
            self.problem("Rekordbox analysis is %s; %s" % (status, "it is tried again in a day" if tries < ANALYSIS_TRIES
                                                         else "giving up, run udl rekordbox analyse"))
        if (imported or retry) and "snapshotCommand" in self.cfg:
            self.state["snapshotPending"] = True
        return imported

    def read_receipts(self, receipts, files):
        """Return the newly imported IDs with their Rekordbox keys."""
        need(isinstance(receipts, list), "udl returned no receipts")
        seen, new = set(), {}
        for receipt in receipts:
            need(has_keys(receipt, ("soundcloudId", "sha256", "size", "path", "contentKey")), "udl returned an invalid receipt")
            track_id, key = receipt["soundcloudId"], receipt["contentKey"]
            need(isinstance(track_id, str) and track_id in files and track_id not in seen,
                 "udl returned a receipt for an unknown or repeated Like")
            seen.add(track_id)
            entry = files[track_id]
            need(receipt["path"] == os.path.join(self.cfg["target"], entry["path"])
                 and type(receipt["size"]) is int and receipt["size"] == entry["size"]
                 and receipt["sha256"] == entry["sha256"], "receipt for Like %s describes another file" % track_id)
            need(matches(SHA256, key), "receipt for Like %s has no valid contentKey" % track_id)
            known = self.state["received"][track_id].get("contentKey")
            need(known in (None, key), "receipt for Like %s has another contentKey than before" % track_id)
            if known is None:
                new[track_id] = key
        return new

    def snapshot(self):
        if not self.state["snapshotPending"] or "snapshotCommand" not in self.cfg:
            return
        done = subprocess.run([self.cfg["snapshotCommand"]], stdin=subprocess.DEVNULL, timeout=LOCAL_SECONDS)
        need(done.returncode == 0, "snapshot failed with exit code %d; the next pass retries it" % done.returncode)
        self.state["snapshotPending"] = False
        self.save()
        log("Snapshot finished.")


def main(argv=None):
    parser = argparse.ArgumentParser(description="Copy verified SoundCloud Likes to this Mac and import them.")
    parser.add_argument("--config", required=True, help="private JSON configuration")
    args = parser.parse_args(argv)
    try:
        cfg = load_config(args.config)
        lock = os.open(os.path.join(cfg["stateDir"], "lock"), os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    except (PullError, OSError) as err:
        print("mac_pull: %s" % err, file=sys.stderr)
        return 2
    try:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            log("Another pass is running.")
            return 0
        return Pull(cfg, lock).run()
    except (PullError, OSError) as err:
        print("mac_pull: %s" % err, file=sys.stderr)
        return 1
    finally:
        os.close(lock)


if __name__ == "__main__":
    sys.exit(main())
