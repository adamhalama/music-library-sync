#!/usr/bin/env bash
set -eu
set -o pipefail

script_dir=$(cd -- "$(dirname -- "$0")" && pwd -P)
# shellcheck source=deploy/syncthing/common.sh
source "$script_dir/common.sh"

usage() {
    cat <<'USAGE'
Usage: configure-folder.sh --root DIR --peer-device ID --udl-config FILE
       [--udl BIN] [--peer-address ADDR] [--state-dir DIR]
       [--rekordbox-dir DIR] [--home SYNCTHING_HOME] [--replace-ignore]
       [--dry-run]
USAGE
}

root=
peer=
udl_config=
udl_bin=udl
address=
state_dir=${XDG_STATE_HOME:-"$HOME/.local/state"}/udl
rekordbox_dir="$HOME/Library/Pioneer/rekordbox"
home_args=()
append_patterns=
append_folders=()
replace_ignore=false
dry_run=false
while [ "$#" -gt 0 ]; do
    case "$1" in
        --root|--peer-device|--udl-config|--udl|--peer-address|--state-dir|--rekordbox-dir|--home)
            [ "$#" -gt 1 ] && [ -n "$2" ] && [[ $2 != --* ]] || die "$1 requires a value"
            case "$1" in
                --root) root=$2 ;;
                --peer-device) peer=$2 ;;
                --udl-config) udl_config=$2 ;;
                --udl) udl_bin=$2 ;;
                --peer-address) address=$2 ;;
                --state-dir) state_dir=$2 ;;
                --rekordbox-dir) rekordbox_dir=$2 ;;
                --home) home_args=(--home "$2") ;;
            esac
            shift 2 ;;
        --replace-ignore) replace_ignore=true; shift ;;
        --dry-run) dry_run=true; shift ;;
        --help|-h) usage; exit 0 ;;
        *) usage >&2; die "unknown argument $1" ;;
    esac
done
[ -n "$root" ] && [ -n "$peer" ] && [ -n "$udl_config" ] || { usage >&2; exit 1; }
validate_device_id "$peer"

root=$(python3 - "$root" "$state_dir" "$rekordbox_dir" <<'PY'
import os
import pathlib
import sys

requested = pathlib.Path(sys.argv[1]).expanduser()
if requested.is_symlink() or not requested.is_dir():
    sys.exit(f"Library root must be an existing directory and not a symlink: {requested}")
root = requested.resolve(strict=True)

def contains(parent, child):
    # samefile also detects case and normalization aliases on macOS.
    for path in (child, *child.parents):
        if path == parent or (path.exists() and parent.exists() and path.samefile(parent)):
            return True
    return False

for name, raw in zip(("UDL state", "Rekordbox"), sys.argv[2:]):
    protected = pathlib.Path(raw).expanduser().resolve()
    if contains(root, protected) or contains(protected, root):
        sys.exit(f"Library root {root} overlaps {name} directory {protected}")
print(os.fspath(root))
PY
)
load_append_folders "$udl_bin" "$udl_config" "$root"
validate_append_folders
ignore="$root/.stignore"
if [ -L "$ignore" ] || { [ -e "$ignore" ] && [ ! -f "$ignore" ]; }; then
    die "expected a regular .stignore file: $ignore"
fi
write_ignore=true
if [ -f "$ignore" ]; then
    if render_ignore | cmp -s "$ignore" -; then
        write_ignore=false
    elif ! "$replace_ignore"; then
        die "existing .stignore differs; review it before using --replace-ignore"
    fi
fi

run_cli() {
    if "$dry_run"; then
        printf '%q ' "${SYNCTHING_BIN:-syncthing}" cli ${home_args[@]+"${home_args[@]}"} "$@"
        printf '\n'
    else
        st_cli "$@"
    fi
}

peer_exists=false
folder_exists=false
folder_device_exists=false
if ! "$dry_run"; then
    command -v jq >/dev/null 2>&1 || die "jq is required"
    config=$(st_cli config dump-json)
    my_id=$(st_cli show system | jq -er '.myID')
    [ "$peer" != "$my_id" ] || die "peer device ID is the local device ID"
    if jq -e --arg peer "$peer" '.devices | any(.deviceID == $peer)' <<<"$config" >/dev/null; then
        peer_exists=true
    fi
    existing=$(jq -c '.folders[] | select(.id == "udl-music")' <<<"$config")
    if [ -n "$existing" ]; then
        folder_exists=true
        existing_path=$(jq -er '.path' <<<"$existing")
        [ "$existing_path" -ef "$root" ] || die "udl-music already uses a different path: $existing_path"
        if jq -e --arg peer "$peer" --arg self "$my_id" \
            '.devices | any(.deviceID != $peer and .deviceID != $self)' <<<"$existing" >/dev/null; then
            die "udl-music already shares with an additional device"
        fi
        if jq -e --arg peer "$peer" '.devices | any(.deviceID == $peer)' <<<"$existing" >/dev/null; then
            folder_device_exists=true
        fi
        run_cli config folders udl-music paused set true
    fi
fi

if "$write_ignore"; then
    if "$dry_run"; then
        printf '(cat %q; printf %%s %q) > %q\n' "$script_dir/stignore.template" "$append_patterns" "$ignore"
    else
        temporary=$(mktemp "$root/.udl-ignore.XXXXXXXX")
        trap 'rm -f -- "$temporary"' EXIT
        render_ignore >"$temporary"
        chmod 644 "$temporary"
        python3 - "$temporary" "$ignore" "$replace_ignore" <<'PYTHON'
import os
import sys

source, target, replace = sys.argv[1:]
if replace == "true":
    os.replace(source, target)
else:
    os.link(source, target)
PYTHON
    fi
fi

if ! "$peer_exists"; then
    run_cli config devices add --device-id "$peer" --addresses "${address:-dynamic}"
elif [ -n "$address" ]; then
    # Keep other existing addresses. Add the requested one only if absent.
    if ! jq -e --arg peer "$peer" --arg address "$address" \
        '.devices[] | select(.deviceID == $peer) | .addresses | index($address) != null' <<<"$config" >/dev/null; then
        run_cli config devices "$peer" addresses add "$address"
    fi
fi

if ! "$folder_exists"; then
    run_cli config folders add --id udl-music --label 'UDL Music' --path "$root" \
        --type sendreceive --paused --ignore-delete --ignore-perms --fswatcher-enabled --fswatcher-delays 2
else
    run_cli config folders udl-music type set sendreceive
    run_cli config folders udl-music ignore-delete set true
    run_cli config folders udl-music ignore-perms set true
    run_cli config folders udl-music fswatcher-enabled set true
    run_cli config folders udl-music fswatcher-delays set 2
fi
run_cli config folders udl-music versioning type set staggered
run_cli config folders udl-music versioning params set maxAge 2592000
run_cli config folders udl-music versioning fspath set .stversions
run_cli config folders udl-music versioning fstype set basic

if ! "$folder_device_exists"; then
    run_cli config folders udl-music devices add --device-id "$peer"
fi

if "$dry_run"; then
    run_cli config folders udl-music dump-json
    run_cli config folders udl-music ignore-delete get
else
    st_cli config folders udl-music dump-json
    [ "$(st_cli config folders udl-music ignore-delete get)" = true ] || die "ignoreDelete is not true"
fi
