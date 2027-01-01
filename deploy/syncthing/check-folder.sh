#!/usr/bin/env bash
set -eu
set -o pipefail

script_dir=$(cd -- "$(dirname -- "$0")" && pwd -P)
# shellcheck source=deploy/syncthing/common.sh
source "$script_dir/common.sh"

usage() {
    cat <<'USAGE'
Usage: check-folder.sh --peer-device ID --udl-config FILE [--udl BIN]
       [--home SYNCTHING_HOME] [--api-key-file FILE --gui-address URL]
USAGE
}

peer=
udl_config=
udl_bin=udl
home_args=()
api_key_file=
gui_address=${STGUIADDRESS:-}
append_patterns=
append_folders=()
while [ "$#" -gt 0 ]; do
    case "$1" in
        --peer-device|--udl-config|--udl|--home|--api-key-file|--gui-address)
            [ "$#" -gt 1 ] && [ -n "$2" ] && [[ $2 != --* ]] || die "$1 requires a value"
            case "$1" in
                --peer-device) peer=$2 ;;
                --udl-config) udl_config=$2 ;;
                --udl) udl_bin=$2 ;;
                --home) home_args=(--home "$2") ;;
                --api-key-file) api_key_file=$2 ;;
                --gui-address) gui_address=$2 ;;
            esac
            shift 2 ;;
        --help|-h) usage; exit 0 ;;
        *) usage >&2; die "unknown argument $1" ;;
    esac
done
[ -n "$peer" ] && [ -n "$udl_config" ] || { usage >&2; exit 1; }
validate_device_id "$peer"

command -v jq >/dev/null 2>&1 || die "jq is required"
if [ -n "$api_key_file" ]; then
    [ -f "$api_key_file" ] || die "API key file does not exist: $api_key_file"
    STGUIAPIKEY=$(cat "$api_key_file")
    [ -n "$STGUIAPIKEY" ] || die "API key file is empty"
    STGUIADDRESS=${gui_address:-http://127.0.0.1:8384}
    export STGUIADDRESS STGUIAPIKEY
elif [ -n "$gui_address" ] && [ -z "${STGUIAPIKEY:-}" ]; then
    die "--gui-address requires --api-key-file or STGUIAPIKEY"
fi
if [ -n "$gui_address" ]; then
    STGUIADDRESS=$gui_address
    export STGUIADDRESS
fi
failed=0
check() {
    local description=$1
    shift
    if "$@"; then
        printf 'PASS %s\n' "$description"
    else
        printf 'FAIL %s\n' "$description"
        failed=1
    fi
}

if ! folder=$(st_cli config folders udl-music dump-json); then
    printf 'FAIL read live config for udl-music\n'
    exit 1
fi
if ! my_id=$(st_cli show system | jq -er '.myID | select(type == "string" and length > 0)'); then
    printf 'FAIL read local Syncthing device ID\n'
    exit 1
fi
root=$(jq -er '.path | select(type == "string" and length > 0)' <<<"$folder")
load_append_folders "$udl_bin" "$udl_config" "$root"
validate_append_folders

matches_config() {
    jq -e "$1" <<<"$folder" >/dev/null
}

matches_peer() {
    jq -e --arg peer "$peer" --arg self "$my_id" '
        ($peer != $self)
        and (.devices | type == "array")
        and all(.devices[]; (.deviceID | type == "string") and (.deviceID == $peer or .deviceID == $self))
        and any(.devices[]; .deviceID == $peer)
    ' <<<"$folder" >/dev/null
}

matches_ignore() {
    [ -n "$root" ] && [ ! -L "$root/.stignore" ] && [ -f "$root/.stignore" ] &&
        render_ignore | cmp -s "$root/.stignore" -
}

check 'folder ID and sendreceive mode' matches_config '.id == "udl-music" and .type == "sendreceive"'
check 'peer device is the only other device on udl-music' matches_peer
check 'ignoreDelete is true' matches_config '.ignoreDelete == true'
check 'permissions ignored' matches_config '.ignorePerms == true'
check 'filesystem watcher on with a 2 second delay' matches_config '.fsWatcherEnabled == true and .fsWatcherDelayS == 2'
check 'staggered versioning for 30 days in .stversions' matches_config '
    .versioning.type == "staggered" and .versioning.params.maxAge == "2592000"
    and .versioning.fsPath == ".stversions" and .versioning.fsType == "basic"'
check '.stignore matches the template and append-only folders from udl' matches_ignore
exit "$failed"
