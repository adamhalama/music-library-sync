#!/usr/bin/env bash
# Shared by configure-folder.sh and check-folder.sh.

die() {
    printf 'Error: %s\n' "$*" >&2
    exit 1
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

validate_append_folders() {
    [ -n "$append_patterns" ] || return 0
    python3 - "$root" "${append_folders[@]}" <<'PY'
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
PY
}

render_ignore() {
    cat "$script_dir/stignore.template" || return
    printf '%s' "$append_patterns"
}

st_cli() {
    "${SYNCTHING_BIN:-syncthing}" cli ${home_args[@]+"${home_args[@]}"} "$@"
}
