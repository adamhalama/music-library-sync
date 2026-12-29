#!/usr/bin/env bash
set -eu
set -o pipefail

repo=$(cd -- "$(dirname -- "$0")/../.." && pwd -P)
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
work=$(cd -- "$work" && pwd -P)

mkdir -p "$work/library/real/Nested" "$work/library/extra" "$work/library/space dir/sub [1]*" \
    "$work/outside" "$work/home" "$work/bin"
ln -s real "$work/library/alias"
ln -s "$work/outside" "$work/library/escape"
printf 'version: 1\n' >"$work/config.yaml"

SELF_ID=BBBBBBB-BBBBBBB-BBBBBBB-BBBBBBB-BBBBBBB-BBBBBBB-BBBBBBB-BBBBBBB
PEER_ID=AAAAAAA-AAAAAAA-AAAAAAA-AAAAAAA-AAAAAAA-AAAAAAA-AAAAAAA-AAAAAAA
OTHER_ID=CCCCCCC-CCCCCCC-CCCCCCC-CCCCCCC-CCCCCCC-CCCCCCC-CCCCCCC-CCCCCCC

cat >"$work/syncthing" <<'SH'
#!/usr/bin/env bash
set -eu
case "$*" in
    'cli show system')
        jq -n --arg id "$FIXTURE_SELF_ID" '{myID: $id}' ;;
    'cli config folders udl-music dump-json')
        jq -n --arg path "$FIXTURE_ROOT" --argjson devices "$FIXTURE_DEVICES_JSON" '{
            id: "udl-music", path: $path, type: "sendreceive", ignoreDelete: true,
            ignorePerms: true, fsWatcherEnabled: true, fsWatcherDelayS: 2,
            devices: $devices,
            versioning: {type: "staggered", params: {maxAge: "2592000"},
                         fsPath: ".stversions", fsType: "basic"}
        }' ;;
    *)
        printf 'unexpected syncthing invocation: %s\n' "$*" >&2
        exit 2 ;;
esac
SH
chmod +x "$work/syncthing"

cat >"$work/bin/udl" <<'SH'
#!/usr/bin/env bash
set -eu
expected=(--config "$FIXTURE_CONFIG" library append-only ids --protected-only --expect-root "$FIXTURE_ROOT" --json)
if [ "$#" -ne "${#expected[@]}" ]; then
    printf 'unexpected udl arg count (%d): %s\n' "$#" "$*" >&2
    exit 99
fi
i=0
while [ "$i" -lt "${#expected[@]}" ]; do
    eval "actual=\${$((i + 1))}"
    if [ "$actual" != "${expected[$i]}" ]; then
        printf 'unexpected udl arg %d: got %s want %s\n' "$i" "$actual" "${expected[$i]}" >&2
        exit 99
    fi
    i=$((i + 1))
done
if [ "${FIXTURE_UDL_EXIT:-0}" -ne 0 ]; then
    printf 'simulated udl failure\n' >&2
    exit "$FIXTURE_UDL_EXIT"
fi
printf '%s' "$FIXTURE_UDL_JSON"
SH
chmod +x "$work/bin/udl"

export FIXTURE_ROOT="$work/library"
export FIXTURE_CONFIG="$work/config.yaml"
export FIXTURE_SELF_ID="$SELF_ID"
export FIXTURE_DEVICES_JSON
FIXTURE_DEVICES_JSON=$(jq -nc --arg s "$SELF_ID" --arg p "$PEER_ID" '[{deviceID: $s}, {deviceID: $p}]')
export FIXTURE_UDL_EXIT=0

make_policy() {
    local folders_json=$1
    local paths_json=${2:-"{}"}
    local version=${3:-1}
    jq -nc --argjson v "$version" --argjson p "$paths_json" --argjson f "$folders_json" \
        '{version: $v, paths: $p, append_folders: $f, archive_only: [], unresolved: []}'
}

run_configure() {
    env -u XDG_STATE_HOME HOME="$work/home" SYNCTHING_BIN="$work/syncthing" \
        "$repo/deploy/syncthing/configure-folder.sh" --dry-run --root "$FIXTURE_ROOT" \
        --peer-device "$PEER_ID" --udl-config "$FIXTURE_CONFIG" --udl "$work/bin/udl" "$@"
}

run_check() {
    local peer_arg=${1:-$PEER_ID}
    shift || true
    env -u STGUIADDRESS -u STGUIAPIKEY HOME="$work/home" SYNCTHING_BIN="$work/syncthing" \
        "$repo/deploy/syncthing/check-folder.sh" --peer-device "$peer_arg" \
        --udl-config "$FIXTURE_CONFIG" --udl "$work/bin/udl" "$@"
}

write_ignore() {
    cat "$repo/deploy/syncthing/stignore.template" >"$FIXTURE_ROOT/.stignore"
    local line
    for line in "$@"; do
        printf '%s\n' "$line" >>"$FIXTURE_ROOT/.stignore"
    done
}

expect_both_fail() {
    local description=$1 pattern=$2
    local cmd
    for cmd in run_configure run_check; do
        if "$cmd" >"$work/output" 2>&1; then
            cat "$work/output" >&2
            printf 'Expected %s to fail for: %s\n' "$cmd" "$description" >&2
            exit 1
        fi
        if [ -n "$pattern" ] && ! grep -Eq "$pattern" "$work/output"; then
            cat "$work/output" >&2
            printf 'Expected %s output to match %s for: %s\n' "$cmd" "$pattern" "$description" >&2
            exit 1
        fi
    done
}

# 1. Removed --append-only flag and required options.
if run_configure --append-only real/Nested >"$work/output" 2>&1; then
    printf 'Expected configure-folder.sh to reject --append-only\n' >&2
    exit 1
fi
if run_check "$PEER_ID" --append-only real/Nested >"$work/output" 2>&1; then
    printf 'Expected check-folder.sh to reject --append-only\n' >&2
    exit 1
fi
if env -u XDG_STATE_HOME HOME="$work/home" SYNCTHING_BIN="$work/syncthing" \
    "$repo/deploy/syncthing/configure-folder.sh" --dry-run --root "$FIXTURE_ROOT" --peer-device "$PEER_ID" >"$work/output" 2>&1; then
    printf 'Expected configure-folder.sh to require --udl-config\n' >&2
    exit 1
fi
if env -u STGUIADDRESS -u STGUIAPIKEY HOME="$work/home" SYNCTHING_BIN="$work/syncthing" \
    "$repo/deploy/syncthing/check-folder.sh" --udl-config "$FIXTURE_CONFIG" --udl "$work/bin/udl" >"$work/output" 2>&1; then
    printf 'Expected check-folder.sh to require --peer-device\n' >&2
    exit 1
fi

# 2. Happy path with nested folder + spaces & glob metacharacters, and default udl on PATH.
export FIXTURE_UDL_JSON
FIXTURE_UDL_JSON=$(make_policy '[{"source":"s1","path":"real/Nested","exact":true},{"source":"s2","path":"space dir/sub [1]*","exact":true}]')
run_configure >/dev/null
write_ignore '/real/Nested' '/space dir/sub \[1\]\*'
run_check >/dev/null

# Default udl on PATH (without --udl).
env -u XDG_STATE_HOME HOME="$work/home" PATH="$work/bin:$PATH" SYNCTHING_BIN="$work/syncthing" \
    "$repo/deploy/syncthing/configure-folder.sh" --dry-run --root "$FIXTURE_ROOT" \
    --peer-device "$PEER_ID" --udl-config "$FIXTURE_CONFIG" >/dev/null
env -u STGUIADDRESS -u STGUIAPIKEY HOME="$work/home" PATH="$work/bin:$PATH" SYNCTHING_BIN="$work/syncthing" \
    "$repo/deploy/syncthing/check-folder.sh" --peer-device "$PEER_ID" \
    --udl-config "$FIXTURE_CONFIG" >/dev/null

# Empty append_folders is allowed when .stignore matches template only.
FIXTURE_UDL_JSON=$(make_policy '[]')
write_ignore
run_configure >/dev/null
run_check >/dev/null

# 3. Symlink aliases and symlink escape rejected by both scripts.
for folder in alias alias/Nested escape; do
    FIXTURE_UDL_JSON=$(make_policy "$(jq -nc --arg p "$folder" '[{source:"s1",path:$p,exact:true}]')")
    write_ignore "/$folder"
    expect_both_fail "symlink path $folder" 'must be a resolved path under the library root'
done

# 4. Wrong spelling rejected by both scripts on both macOS and Linux.
for folder in Real/Nested real/nested; do
    FIXTURE_UDL_JSON=$(make_policy "$(jq -nc --arg p "$folder" '[{source:"s1",path:$p,exact:true}]')")
    write_ignore "/$folder"
    expect_both_fail "wrong spelling $folder" '(must use the exact spelling on disk|does not exist yet)'
done

# 5. Missing folder rejected by both scripts.
FIXTURE_UDL_JSON=$(make_policy '[{"source":"s1","path":"missing-folder","exact":true}]')
write_ignore '/missing-folder'
expect_both_fail 'missing folder' 'does not exist yet'

# 6. exact=false rejected by both scripts even for an existing canonical folder.
FIXTURE_UDL_JSON=$(make_policy '[{"source":"s1","path":"real/Nested","exact":false}]')
write_ignore '/real/Nested'
expect_both_fail 'exact=false' 'exact=false'

# 7. Nonempty paths (record file inside the share) rejected by both scripts.
FIXTURE_UDL_JSON=$(make_policy '[{"source":"s1","path":"real/Nested","exact":true}]' \
    '{"state.sync.scdl":{"provider_id":"","reason":"protected","archived":false}}')
write_ignore '/real/Nested'
expect_both_fail 'record path in share' 'protected record path inside the library share'

# 8. Command failure, wrong version, unknown field, trailing data rejected by both scripts.
FIXTURE_UDL_EXIT=1
FIXTURE_UDL_JSON=$(make_policy '[]')
expect_both_fail 'udl command failure' 'failed to read append-only policy'
FIXTURE_UDL_EXIT=0

FIXTURE_UDL_JSON=$(make_policy '[]' '{}' 2)
expect_both_fail 'version != 1' 'unsupported udl policy version'

FIXTURE_UDL_JSON='{"version":1,"paths":{},"append_folders":[],"archive_only":[],"unresolved":[],"extra":true}'
expect_both_fail 'unknown field' 'unexpected policy fields'

FIXTURE_UDL_JSON='{"version":1,"paths":{},"append_folders":[],"archive_only":[],"unresolved":[]} trailing'
expect_both_fail 'trailing data' 'trailing data'

# 9. Omitted folder in .stignore fails check-folder.sh.
FIXTURE_UDL_JSON=$(make_policy '[{"source":"s1","path":"real/Nested","exact":true},{"source":"s2","path":"extra","exact":true}]')
write_ignore '/real/Nested'
if run_check >"$work/output" 2>&1; then
    cat "$work/output" >&2
    printf 'Expected check-folder.sh to fail when a folder is omitted from .stignore\n' >&2
    exit 1
fi
grep -Fq 'FAIL .stignore' "$work/output"

# 10. Extra ignore line in .stignore fails check-folder.sh.
FIXTURE_UDL_JSON=$(make_policy '[{"source":"s1","path":"real/Nested","exact":true}]')
write_ignore '/real/Nested' '/extra'
if run_check >"$work/output" 2>&1; then
    cat "$work/output" >&2
    printf 'Expected check-folder.sh to fail when .stignore has an extra ignore line\n' >&2
    exit 1
fi
grep -Fq 'FAIL .stignore' "$work/output"

# 11. Wrong peer, extra peer, missing peer, and peer == self fail check-folder.sh.
write_ignore '/real/Nested'

FIXTURE_DEVICES_JSON=$(jq -nc --arg s "$SELF_ID" --arg o "$OTHER_ID" '[{deviceID: $s}, {deviceID: $o}]')
if run_check "$PEER_ID" >"$work/output" 2>&1; then
    cat "$work/output" >&2
    printf 'Expected check-folder.sh to fail for wrong peer device\n' >&2
    exit 1
fi
grep -Fq 'FAIL peer device' "$work/output"

FIXTURE_DEVICES_JSON=$(jq -nc --arg s "$SELF_ID" --arg p "$PEER_ID" --arg o "$OTHER_ID" \
    '[{deviceID: $s}, {deviceID: $p}, {deviceID: $o}]')
if run_check "$PEER_ID" >"$work/output" 2>&1; then
    cat "$work/output" >&2
    printf 'Expected check-folder.sh to fail when udl-music has an extra peer device\n' >&2
    exit 1
fi
grep -Fq 'FAIL peer device' "$work/output"

FIXTURE_DEVICES_JSON=$(jq -nc --arg s "$SELF_ID" '[{deviceID: $s}]')
if run_check "$PEER_ID" >"$work/output" 2>&1; then
    cat "$work/output" >&2
    printf 'Expected check-folder.sh to fail when peer device is missing\n' >&2
    exit 1
fi
grep -Fq 'FAIL peer device' "$work/output"

FIXTURE_DEVICES_JSON=$(jq -nc --arg s "$SELF_ID" --arg p "$PEER_ID" '[{deviceID: $s}, {deviceID: $p}]')
if run_check "$SELF_ID" >"$work/output" 2>&1; then
    cat "$work/output" >&2
    printf 'Expected check-folder.sh to fail when peer device equals self\n' >&2
    exit 1
fi
grep -Fq 'FAIL peer device' "$work/output"

printf 'PASS syncthing configure and check enforce udl policy, exact spelling, ignore rules, and peer device\n'
