#!/usr/bin/env bash
set -eu
set -o pipefail

version=${SYNCTHING_VERSION:-v2.0.15}
[[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+([.-][A-Za-z0-9.-]+)?$ ]] || {
    printf 'Invalid SYNCTHING_VERSION: %s\n' "$version" >&2
    exit 2
}
repo=$(cd -- "$(dirname -- "$0")/../.." && pwd -P)
work=$(mktemp -d)
work=$(cd -- "$work" && pwd -P)
pid_a=
pid_b=
pid_nd=
cleanup() {
    local rc=$?
    set +e
    for pid in "$pid_a" "$pid_b" "$pid_nd"; do
        if [ -n "$pid" ]; then
            kill "$pid" 2>/dev/null
            wait "$pid" 2>/dev/null
        fi
    done
    if [ "$rc" -ne 0 ]; then
        for log in "$work"/st-*.log "$work"/navidrome.log; do
            if [ -f "$log" ]; then tail -n 25 "$log" >&2; fi
        done
    fi
    rm -rf -- "$work" || exit 1
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
umask 077

os=$(uname -s)
case "$os:$(uname -m)" in
    Darwin:arm64) platform=macos-arm64; extension=zip ;;
    Darwin:x86_64) platform=macos-amd64; extension=zip ;;
    Linux:x86_64) platform=linux-amd64; extension=tar.gz ;;
    Linux:aarch64|Linux:arm64) platform=linux-arm64; extension=tar.gz ;;
    *) printf 'Unsupported OS/architecture\n' >&2; exit 2 ;;
esac
asset="syncthing-$platform-$version.$extension"
release="https://github.com/syncthing/syncthing/releases/download/$version"
mkdir -p "$work"/{download,home,tmp,st-a,st-b,state-a,state-b,rekordbox,a/append,b/append}
cd "$work"
isolated() {
    env -i PATH="$PATH" HOME="$work/home" TMPDIR="$work/tmp" "$@"
}

# Build udl before configuring Syncthing so configure-folder.sh and check-folder.sh can query it.
(
    cd "$repo"
    # Keep module directories writable so the exit trap can remove the cache.
    isolated env GOCACHE="$work/go-cache" GOMODCACHE="$work/go-mod" GOPATH="$work/go" \
        GOTOOLCHAIN=local go build -modcacherw -o "$work/udl" ./cmd/udl
)

curl --disable -fsSL "$release/$asset" -o "download/$asset"
curl --disable -fsSL "$release/sha256sum.txt.asc" -o download/sha256sum.txt.asc
(
    cd download
    awk -v asset="$asset" '$2 == asset { line=$0; count++ } END { if (count != 1) exit 1; print line }' \
        sha256sum.txt.asc | shasum -a 256 -c
    case "$extension" in
        zip) unzip -q "$asset" ;;
        tar.gz) tar -xzf "$asset" ;;
    esac
)
st="$work/download/syncthing-$platform-$version/syncthing"
export SYNCTHING_BIN="$st"

start_fake_navidrome() {
    printf 'fixture-password\n' >"$work/navidrome-password"
    chmod 600 "$work/navidrome-password"
    printf '0\n' >"$work/navidrome-scans"
    env -i PATH="$PATH" HOME="$work/home" TMPDIR="$work/tmp" python3 - "$work/navidrome-url" "$work/navidrome-scans" >"$work/navidrome.log" 2>&1 <<'PY' &
from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os
import sys
from urllib.parse import urlparse

url_file, count_file = sys.argv[1], sys.argv[2]
state = {"count": 0, "base": datetime(2026, 1, 1, tzinfo=timezone.utc)}

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        path = urlparse(self.path).path
        if path in ("/rest/startScan", "/rest/startScan.view"):
            state["count"] += 1
            with open(count_file, "w", encoding="utf-8") as fh:
                fh.write(f"{state['count']}\n")
        elif path not in ("/rest/getScanStatus", "/rest/getScanStatus.view"):
            self.send_error(404)
            return
        last_scan = (state["base"] + timedelta(seconds=state["count"])).strftime("%Y-%m-%dT%H:%M:%SZ")
        body = json.dumps({
            "subsonic-response": {
                "status": "ok",
                "version": "1.16.1",
                "scanStatus": {"scanning": False, "count": state["count"], "lastScan": last_scan},
            }
        }).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

server = HTTPServer(("127.0.0.1", 0), Handler)
tmp = url_file + ".tmp"
with open(tmp, "w", encoding="utf-8") as fh:
    fh.write(f"http://127.0.0.1:{server.server_port}")
os.replace(tmp, url_file)
server.serve_forever()
PY
    pid_nd=$!
}

start_configs() {
    local nd_url=$1
    for side in a b; do
        isolated "$st" generate --home "$work/st-$side" --no-port-probing >"generate-$side.log" 2>&1 || {
            cat "generate-$side.log" >&2
            return 1
        }
    done
    python3 - "$nd_url" <<'PY'
import json
from pathlib import Path
import socket
import sys
import xml.etree.ElementTree as ET

root = Path.cwd()
nd_url = sys.argv[1]
ports = [socket.socket() for _ in range(4)]
for port in ports:
    port.bind(("127.0.0.1", 0))
numbers = [port.getsockname()[1] for port in ports]
for port in ports:
    port.close()

def set_value(parent, tag, value):
    element = parent.find(tag)
    if element is None:
        element = ET.SubElement(parent, tag)
    element.text = value

for side, other, gui_port, sync_port in (("a", "b", *numbers[:2]), ("b", "a", *numbers[2:])):
    home = root / f"st-{side}"
    path = home / "config.xml"
    tree = ET.parse(path)
    config = tree.getroot()
    for folder in config.findall("folder"):
        config.remove(folder)
    options = config.find("options")
    for option in ("globalAnnounceEnabled", "localAnnounceEnabled", "relaysEnabled",
                   "natEnabled", "crashReportingEnabled"):
        set_value(options, option, "false")
    set_value(options, "urAccepted", "-1")
    for listen in options.findall("listenAddress"):
        options.remove(listen)
    set_value(options, "listenAddress", f"tcp://127.0.0.1:{sync_port}")
    gui = config.find("gui")
    set_value(gui, "address", f"127.0.0.1:{gui_port}")
    tree.write(path, encoding="utf-8", xml_declaration=True)

    key = root / f"api-{side}"
    key.write_text(gui.findtext("apikey"))
    key.chmod(0o600)
    (root / f"gui-{side}").write_text(f"http://127.0.0.1:{gui_port}")
    (root / f"listen-{side}").write_text(f"tcp://127.0.0.1:{sync_port}")
    (root / f"config-{side}.yaml").write_text(json.dumps({
        "version": 1,
        "defaults": {"state_dir": str(root / f"state-{side}"), "archive_file": "archive.txt"},
        "sources": [{
            "id": "append-fixture", "type": "soundcloud", "enabled": True,
            "url": "https://soundcloud.com/example/sets/fixture",
            "target_dir": str(root / side / "append"), "state_file": "append.sync.scdl",
            "sync": {"append_only": True}, "adapter": {"kind": "scdl"},
        }],
        "library_sync": {
            "root": str(root / side),
            "peer": {"root": str(root / other), "ssh_host": "",
                     "udl_config": str(root / f"config-{other}.yaml")},
            "syncthing": {"folder_id": "udl-music", "api_url": f"http://127.0.0.1:{gui_port}",
                          "api_key_file": str(key)},
            "navidrome": {"url": nd_url, "username": "admin",
                          "password_file": str(root / "navidrome-password"),
                          "scan_lock": str(root / f"scan-{side}.lock"),
                          "settle_seconds": 1, "scan_after_sync": False},
        },
    }))
PY
}

api() {
    local side=$1
    shift
    local endpoint=$1
    shift
    isolated curl --disable -fsS --noproxy '*' --max-time 10 \
        -H "X-API-Key: $(cat "api-$side")" "$(cat "gui-$side")/rest/$endpoint" "$@"
}

wait_for() {
    local deadline=$((SECONDS + 45))
    until "$@"; do
        if [ "$SECONDS" -ge "$deadline" ]; then
            printf 'Timed out waiting for %s\n' "$*" >&2
            return 1
        fi
        sleep 1
    done
}

st_cli() {
    local side=$1
    shift
    isolated "$st" cli --home "$work/st-$side" "$@"
}

configure_side() {
    local side=$1 peer_id=$2 other=$3
    isolated env SYNCTHING_BIN="$st" "$repo/deploy/syncthing/configure-folder.sh" \
        --root "$work/$side" --home "$work/st-$side" --peer-device "$peer_id" \
        --peer-address "$(cat "listen-$other")" --udl-config "$work/config-$side.yaml" \
        --udl "$work/udl" \
        --state-dir "$work/state-$side" --rekordbox-dir "$work/rekordbox" >"configure-$side.log" ||
        { cat "configure-$side.log" >&2; return 1; }
    isolated env SYNCTHING_BIN="$st" "$repo/deploy/syncthing/check-folder.sh" \
        --home "$work/st-$side" --peer-device "$peer_id" \
        --udl-config "$work/config-$side.yaml" --udl "$work/udl" >&2
    [ "$(st_cli "$side" config folders udl-music paused get)" = true ]
}

ready() { api "$1" system/ping >/dev/null 2>&1; }
nd_ready() { [ -s "$work/navidrome-url" ] && isolated curl --disable -fsS --noproxy '*' --max-time 5 "$(cat "$work/navidrome-url")/rest/getScanStatus" >/dev/null 2>&1; }

start_fake_navidrome
wait_for nd_ready
start_configs "$(cat "$work/navidrome-url")"

env -i PATH="$PATH" HOME="$work/home" TMPDIR="$work/tmp" "$st" serve --home "$work/st-a" \
    --no-browser --no-port-probing --no-restart --no-upgrade >st-a.log 2>&1 &
pid_a=$!
env -i PATH="$PATH" HOME="$work/home" TMPDIR="$work/tmp" "$st" serve --home "$work/st-b" \
    --no-browser --no-port-probing --no-restart --no-upgrade >st-b.log 2>&1 &
pid_b=$!
wait_for ready a
wait_for ready b
id_a=$(api a system/status | jq -er .myID)
id_b=$(api b system/status | jq -er .myID)
configure_side a "$id_b" b
configure_side b "$id_a" a
st_cli a config folders udl-music paused set false
st_cli b config folders udl-music paused set false

udl() { isolated "$work/udl" --config "$work/config-a.yaml" "$@"; }
udl_b() { isolated "$work/udl" --config "$work/config-b.yaml" "$@"; }

printf '| step | action | expected | result |\n|---|---|---|---|\n'
for capability in status delete 'append-only sync' scan; do
    case "$capability" in
        'append-only sync') args=(append-only sync) ;;
        *) args=("$capability") ;;
    esac
    if ! udl library "${args[@]}" --help >cli-help.log 2>&1; then
        printf '| setup | udl library %s | command available | FAIL |\n' "$capability"
        cat cli-help.log >&2
        exit 1
    fi
done

same_file() { cmp -s "$1" "$2"; }
scan() { api "$1" 'db/scan?folder=udl-music' -X POST >/dev/null; }
sha() { shasum -a 256 "$1" | awk '{ print $1 }'; }
inode() { python3 -c 'import os, sys; print(os.stat(sys.argv[1]).st_ino)' "$1"; }
nd_scans() { cat "$work/navidrome-scans"; }
expect_exit() {
    local expected=$1 rc=0
    shift
    "$@" || rc=$?
    if [ "$rc" -ne "$expected" ]; then
        printf 'Expected exit %s, got %s from %s\n' "$expected" "$rc" "$*" >&2
        return 1
    fi
}
expect_error() {
    local rc=0
    "$@" || rc=$?
    if [ "$rc" -eq 0 ] || [ "$rc" -eq 5 ]; then
        printf 'Expected policy error (not 0 or 5), got %s from %s\n' "$rc" "$*" >&2
        return 1
    fi
}

step_1() {
    printf 'from A\n' >a/from-a.mp3 &&
        scan a && wait_for same_file a/from-a.mp3 b/from-a.mp3
}
step_2() {
    printf 'from B\n' >b/from-b.mp3 &&
        scan b && wait_for same_file a/from-b.mp3 b/from-b.mp3
}
step_3() {
    rm a/from-a.mp3 && scan a && sleep 4 &&
        [ ! -e a/from-a.mp3 ] && [ -f b/from-a.mp3 ] &&
        expect_exit 5 udl library status >status.log 2>&1 && grep -F 'from-a.mp3' status.log
}
confirm_delete() {
    isolated python3 - "$work/udl" --config "$work/config-a.yaml" \
        library delete "$@" <<'PY'
import errno
import os
import pty
import select
import signal
import sys
import time

pid, terminal = pty.fork()
if pid == 0:
    os.execv(sys.argv[1], sys.argv[1:])

deadline = time.monotonic() + 30
prompt = b"[y/N]: "
tail = b""
answered = False
reaped = False
try:
    while True:
        remaining = max(0, deadline - time.monotonic())
        if not select.select([terminal], [], [], remaining)[0]:
            raise SystemExit("Timed out waiting for interactive delete")
        try:
            data = os.read(terminal, 4096)
        except OSError as error:
            if error.errno != errno.EIO:
                raise
            break
        if not data:
            break
        sys.stdout.buffer.write(data)
        sys.stdout.buffer.flush()
        if not answered and prompt in tail + data:
            os.write(terminal, b"y\n")
            answered = True
        tail = (tail + data)[-len(prompt):]
    _, status = os.waitpid(pid, 0)
    reaped = True
    if not answered or not os.WIFEXITED(status):
        raise SystemExit("Interactive delete ended before completing confirmation")
    sys.exit(os.WEXITSTATUS(status))
finally:
    os.close(terminal)
    if not reaped and os.waitpid(pid, os.WNOHANG) == (0, 0):
        os.kill(pid, signal.SIGKILL)
        os.waitpid(pid, 0)
PY
}
step_4() {
    confirm_delete "$work/a/from-a.mp3" >delete.log 2>&1 &&
        grep -qi quarantine delete.log &&
        [ ! -e a/from-a.mp3 ] && [ ! -e b/from-a.mp3 ] &&
        scan b && udl library status
}
step_5() {
    expect_exit 5 udl --no-input library delete "$work/a/from-b.mp3" &&
        same_file a/from-b.mp3 b/from-b.mp3
}
step_6() {
    local qa qb qa_dir qb_dir
    cp a/from-b.mp3 "$work/from-b.orig" &&
        confirm_delete "$work/a/from-b.mp3" >delete.log 2>&1 &&
        grep -qi quarantine delete.log &&
        [ ! -e a/from-b.mp3 ] && [ ! -e b/from-b.mp3 ] &&
        qa=$(find a/.udl-quarantine -type f -name 'from-b.mp3' | head -n 1) &&
        qb=$(find b/.udl-quarantine -type f -name 'from-b.mp3' | head -n 1) &&
        [ -n "$qa" ] && [ -n "$qb" ] &&
        same_file "$qa" "$work/from-b.orig" && same_file "$qb" "$work/from-b.orig" &&
        qa_dir=${qa#a/.udl-quarantine/}; qa_dir=${qa_dir%%/*} &&
        qb_dir=${qb#b/.udl-quarantine/}; qb_dir=${qb_dir%%/*} &&
        [ "$qa_dir" != "$qb_dir" ] &&
        scan a && scan b && sleep 4 &&
        [ ! -e "b/.udl-quarantine/$qa_dir" ] && [ ! -e "a/.udl-quarantine/$qb_dir" ] &&
        udl library status
}
step_7() {
    printf 'rename fixture\n' >a/rename-old.mp3 &&
        scan a && wait_for same_file a/rename-old.mp3 b/rename-old.mp3 &&
        mv a/rename-old.mp3 a/rename-new.mp3 &&
        scan a && wait_for same_file a/rename-new.mp3 b/rename-new.mp3 && sleep 2 &&
        [ ! -e a/rename-old.mp3 ] && [ -f b/rename-old.mp3 ] &&
        expect_exit 5 udl library status >status.log 2>&1 && grep -F 'rename-old.mp3' status.log &&
        confirm_delete "$work/a/rename-old.mp3" &&
        [ ! -e a/rename-old.mp3 ] && [ ! -e b/rename-old.mp3 ] &&
        same_file a/rename-new.mp3 b/rename-new.mp3 &&
        scan b && udl library status
}
step_8() {
    jq '.sources[0].id = "other-fixture"' "$work/config-b.yaml" >"$work/config-b-mismatch.yaml" &&
        jq --arg cfg "$work/config-b-mismatch.yaml" '.library_sync.peer.udl_config = $cfg' \
            "$work/config-a.yaml" >"$work/config-a-mismatch.yaml" &&
        expect_error isolated "$work/udl" --config "$work/config-a-mismatch.yaml" library status >mismatch.log 2>&1 &&
        grep -F 'other-fixture' mismatch.log &&
        expect_error isolated "$work/udl" --config "$work/config-a-mismatch.yaml" --no-input library delete "$work/a/rename-new.mp3" >mismatch.log 2>&1 &&
        same_file a/rename-new.mp3 b/rename-new.mp3 &&
        expect_error isolated "$work/udl" --config "$work/config-a-mismatch.yaml" library append-only sync >mismatch.log 2>&1 &&
        grep -F 'other-fixture' mismatch.log &&
        rm -f "$work/config-a-mismatch.yaml" "$work/config-b-mismatch.yaml"
}
has_conflict() {
    compgen -G 'a/*.sync-conflict-*.mp3' >/dev/null || compgen -G 'b/*.sync-conflict-*.mp3' >/dev/null
}
peer_disconnected() {
    api b system/connections | jq -e --arg id "$id_a" '.connections[$id].connected != true' >/dev/null
}
step_9() {
    local conflict_names conflict_name
    printf 'original\n' >a/conflict.mp3 && scan a &&
        wait_for same_file a/conflict.mp3 b/conflict.mp3 &&
        # Pause B's connection to A so both local scanners can record their edit.
        st_cli b config devices "$id_a" paused set true &&
        wait_for peer_disconnected &&
        printf 'edit on A\n' >a/conflict.mp3 && printf 'different edit on B\n' >b/conflict.mp3 &&
        scan a && scan b &&
        st_cli b config devices "$id_a" paused set false &&
        wait_for has_conflict &&
        expect_exit 5 udl library status >status.log 2>&1 && grep -F '.sync-conflict-' status.log &&
        conflict_names=$(find a b -maxdepth 1 -name 'conflict.sync-conflict-*.mp3' -exec basename {} \; | sort -u) &&
        [ -n "$conflict_names" ] &&
        while IFS= read -r conflict_name; do
            [ -n "$conflict_name" ] || continue
            confirm_delete "$work/a/$conflict_name" || return 1
        done <<<"$conflict_names" &&
        scan a && scan b && wait_for udl library status
}
step_10() {
    mkdir a/.udl-stage-x &&
        printf 'partial' >a/.udl-stage-x/publish.mp3 &&
        scan a && sleep 4 && [ ! -e b/.udl-stage-x ] && [ ! -e b/publish.mp3 ] &&
        printf ' complete\n' >>a/.udl-stage-x/publish.mp3 &&
        ln a/.udl-stage-x/publish.mp3 a/publish.mp3 &&
        rm -rf a/.udl-stage-x &&
        scan a && wait_for same_file a/publish.mp3 b/publish.mp3 &&
        [ "$(sha a/publish.mp3)" = "$(sha b/publish.mp3)" ]
}
step_11() {
    local before_scans
    st_cli a config folders udl-music paused set true &&
        st_cli b config folders udl-music paused set true &&
        [ "$(st_cli a config folders udl-music paused get)" = true ] &&
        [ "$(st_cli b config folders udl-music paused get)" = true ] &&
        printf 'paused on A\n' >a/while-paused-a.mp3 &&
        printf 'paused on B\n' >b/while-paused-b.mp3 &&
        sleep 3 &&
        [ ! -e b/while-paused-a.mp3 ] && [ ! -e a/while-paused-b.mp3 ] &&
        same_file a/rename-new.mp3 b/rename-new.mp3 &&
        same_file a/publish.mp3 b/publish.mp3 &&
        before_scans=$(nd_scans) &&
        udl_b library scan --wait-settled --if-changed --timeout 30s &&
        [ "$(nd_scans)" -eq $((before_scans + 1)) ] &&
        udl_b library scan --wait-settled --if-changed --timeout 30s &&
        [ "$(nd_scans)" -eq $((before_scans + 1)) ] &&
        [ -f a/while-paused-a.mp3 ] && [ -f b/while-paused-b.mp3 ]
}
step_12() {
    local before_scans
    before_scans=$(nd_scans) &&
        st_cli a config folders udl-music paused set false &&
        st_cli b config folders udl-music paused set false &&
        [ "$(st_cli a config folders udl-music paused get)" = false ] &&
        [ "$(st_cli b config folders udl-music paused get)" = false ] &&
        scan a && scan b &&
        wait_for same_file a/while-paused-a.mp3 b/while-paused-a.mp3 &&
        wait_for same_file a/while-paused-b.mp3 b/while-paused-b.mp3 &&
        udl library status &&
        udl_b library scan --wait-settled --if-changed --timeout 30s &&
        [ "$(nd_scans)" -eq $((before_scans + 1)) ]
}
append_run() {
    udl library append-only sync
}
step_13() {
    local before after rc=0
    printf 'append from A\n' >a/append/new.mp3 &&
        printf 'append from B\n' >b/append/peer.mp3 &&
        printf 'soundcloud 101 %s/a/append/new.mp3\n' "$work" >state-a/append.sync.scdl &&
        printf 'soundcloud 102 %s/b/append/peer.mp3\n' "$work" >state-b/append.sync.scdl &&
        printf 'soundcloud 101\n' >state-a/append-fixture.archive.txt &&
        printf 'soundcloud 102\n' >state-b/append-fixture.archive.txt &&
        scan a && scan b && sleep 4 &&
        [ ! -e b/append/new.mp3 ] && [ ! -e a/append/peer.mp3 ] &&
        append_run &&
        same_file a/append/new.mp3 b/append/new.mp3 &&
        same_file a/append/peer.mp3 b/append/peer.mp3 &&
        grep -Fx "soundcloud 102 $work/a/append/peer.mp3" state-a/append.sync.scdl &&
        grep -Fx "soundcloud 101 $work/b/append/new.mp3" state-b/append.sync.scdl &&
        grep -Fx 'soundcloud 102' state-a/append-fixture.archive.txt &&
        grep -Fx 'soundcloud 101' state-b/append-fixture.archive.txt || return 1

    printf 'A collision candidate\n' >a/append/same.mp3 &&
        printf 'B original bytes\n' >b/append/same.mp3 || return 1
    before="$(sha b/append/same.mp3) $(inode b/append/same.mp3)"
    append_run >collision.log 2>&1 || rc=$?
    cat collision.log
    [ "$rc" -eq 5 ] || return 1
    after="$(sha b/append/same.mp3) $(inode b/append/same.mp3)"
    # Throwaway fixture only: a hand delete inside the append-only folder
    # must never reach the other side through Syncthing.
    [ "$before" = "$after" ] && grep -qi '^collision ' collision.log &&
        rm a/append/new.mp3 && scan a && sleep 4 && [ -f b/append/new.mp3 ]
}

run_step() {
    local step=$1 action=$2 expected=$3
    rm -f status.log
    if "step_$step" >step.log 2>&1; then
        printf '| %s | %s | %s | PASS |\n' "$step" "$action" "$expected"
    else
        printf '| %s | %s | %s | FAIL |\n' "$step" "$action" "$expected"
        cat step.log >&2
        if [ -f status.log ]; then cat status.log >&2; fi
        exit 1
    fi
}
run_step 1 'New file A → B' 'Matching bytes arrive on B'
run_step 2 'New file B → A' 'Matching bytes arrive on A'
run_step 3 'Hand delete on A' 'B retains file and status exits 5'
run_step 4 'Confirm delete through a pseudo-TTY' 'File quarantined, absent on both, status exits 0'
run_step 5 'Delete with --no-input' 'Files retained and exit 5'
run_step 6 'Quarantine on both sides without replication' 'Both sides keep local quarantine copies; neither replicates'
run_step 7 'One-sided rename' 'Old name stays on peer, status names it, delete resolves it'
run_step 8 'Mismatched append-only folders' 'Status, delete and append-only sync refuse differing folder sets'
run_step 9 'Edit both copies with the peer paused' 'Conflict copy appears, status exits 5, delete resolves it'
run_step 10 'Publish a staged file with a hard link' 'Only the complete file arrives, with matching SHA-256'
run_step 11 'Rollback with both folders paused' 'No replication while paused, scan still works against fake Navidrome, nothing lost'
run_step 12 'Resume after rollback' 'Pending files converge, status exits 0, scan detects new file'
run_step 13 'Append-only sync' 'Syncthing ignores files, both ways copy missing tracks, receiver IDs recorded, collision preserves inode and bytes, hand delete stays local'
