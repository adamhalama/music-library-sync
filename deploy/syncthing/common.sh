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

# udl reads the folders from its configuration, so none can be left out here.
load_append_folders() {
    local policy folders relative
    policy=$("$1" --config "$2" library append-only ids --protected-only --expect-root "$3" --json) ||
        die "failed to read append-only policy from $1"
    folders=$(python3 - "$policy" <<'PY'
import json
import sys

try:
    policy = json.loads(sys.argv[1])
    folders, records = policy["append_folders"], policy["paths"]
    inexact = [item["path"] for item in folders if item["exact"] is not True]
    if policy["version"] != 1 or not isinstance(records, dict):
        raise ValueError
except (KeyError, TypeError, ValueError):
    sys.exit("Unexpected policy reply from udl; install the same udl build on both machines")
if records:
    sys.exit(f"Protected record path inside the library share: {', '.join(sorted(records))}")
if inexact:
    sys.exit(f"Append-only target_dir must be the exact path on disk (exact=false): {', '.join(inexact)}")
print("\n".join(sorted({item["path"] for item in folders})))
PY
    ) || exit 1
    while IFS= read -r relative; do
        [ -z "$relative" ] || append_ignore_pattern "$relative"
    done <<<"$folders"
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
