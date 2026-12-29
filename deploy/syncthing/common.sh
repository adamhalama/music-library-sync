#!/usr/bin/env bash
# Shared by configure-folder.sh and check-folder.sh.

die() {
    printf 'Error: %s\n' "$*" >&2
    exit 1
}

validate_device_id() {
    [[ $1 =~ ^[A-Z2-7]{7}(-[A-Z2-7]{7}){7}$ ]] || die "invalid peer device ID format"
}

append_ignore_pattern() {
    local relative=$1
    case "$relative" in
        ''|/*|*/|*//*|*$'\n'*|*$'\r'*|*[[:space:]])
            die "expected a root-relative append-only folder: $relative" ;;
    esac
    case "/$relative/" in
        */./*|*/../*) die "append-only folder must not contain . or ..: $relative" ;;
    esac
    append_folders+=("$relative")
    # Escape glob metacharacters for Syncthing's macOS/Linux ignore parser.
    relative=$(printf '%s\n' "$relative" | sed 's/[][?*{}\\]/\\&/g')
    append_patterns="$append_patterns/$relative"$'\n'
}

load_append_folders() {
    local udl_bin=$1 udl_config=$2 expected_root=$3
    local payload parsed_folders rel
    payload=$("$udl_bin" --config "$udl_config" library append-only ids \
        --protected-only --expect-root "$expected_root" --json) ||
        die "failed to read append-only policy from $udl_bin"
    parsed_folders=$(python3 - "$payload" <<'PY'
import json, sys

raw = sys.argv[1].strip()
try:
    data, end = json.JSONDecoder().raw_decode(raw)
except json.JSONDecodeError as exc:
    sys.exit(f"invalid policy JSON from udl ({exc}); install the same udl build on both machines")
if raw[end:].strip():
    sys.exit("trailing data in policy reply from udl; install the same udl build on both machines")
if not isinstance(data, dict) or set(data) != {"version", "paths", "append_folders", "archive_only", "unresolved"}:
    sys.exit("unexpected policy fields from udl; install the same udl build on both machines")
if type(data["version"]) is not int or data["version"] != 1:
    sys.exit(f"unsupported udl policy version {data['version']!r}; install the same udl build on both machines")
if not isinstance(data["paths"], dict):
    sys.exit("invalid policy paths from udl; install the same udl build on both machines")
if data["paths"]:
    sys.exit(f"protected record path inside the library share: {', '.join(sorted(map(str, data['paths'])))}")
if not isinstance(data["append_folders"], list) or not isinstance(data["archive_only"], list) or not isinstance(data["unresolved"], list):
    sys.exit("invalid policy collections from udl; install the same udl build on both machines")

paths = set()
for item in data["append_folders"]:
    if not isinstance(item, dict) or set(item) != {"source", "path", "exact"} or not isinstance(item["source"], str) or not isinstance(item["path"], str) or type(item["exact"]) is not bool:
        sys.exit("invalid append_folders entry from udl; install the same udl build on both machines")
    if not item["exact"]:
        sys.exit(f"append-only folder is not exact (exact=false): {item['path']}")
    paths.add(item["path"])
for rel in sorted(paths):
    print(rel)
PY
    ) || exit 1
    if [ -n "$parsed_folders" ]; then
        while IFS= read -r rel; do
            append_ignore_pattern "$rel"
        done <<<"$parsed_folders"
    fi
}

validate_append_folders() {
    [ -n "$append_patterns" ] || return 0
    python3 - "$root" ${append_folders[@]+"${append_folders[@]}"} <<'PY'
import os
from pathlib import Path
import sys

root = Path(sys.argv[1]).resolve(strict=True)
for relative in sys.argv[2:]:
    path = root / relative
    if path.resolve() != path:
        sys.exit(f"Append-only folder must be a resolved path under the library root: {relative}")
    parent = root
    for name in Path(relative).parts:
        entries = os.listdir(os.fsencode(parent))
        if os.fsencode(name) not in entries:
            if not (parent / name).exists():
                sys.exit(f"Append-only folder does not exist yet; create it under the library root first: {relative}")
            sys.exit(f"Append-only folder must use the exact spelling on disk: {relative}")
        parent /= name
    if not path.is_dir():
        sys.exit(f"Append-only folder must be a directory under the library root: {relative}")
PY
}

render_ignore() {
    cat "$script_dir/stignore.template" || return
    printf '%s' "$append_patterns"
}

st_cli() {
    "${SYNCTHING_BIN:-syncthing}" cli ${home_args[@]+"${home_args[@]}"} "$@"
}
