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
    # Escape glob metacharacters for Syncthing's macOS/Linux ignore parser.
    relative=$(printf '%s\n' "$relative" | sed 's/[][?*{}\\]/\\&/g')
    append_patterns="$append_patterns/$relative"$'\n'
}

render_ignore() {
    cat "$script_dir/stignore.template" || return
    printf '%s' "$append_patterns"
}

st_cli() {
    "${SYNCTHING_BIN:-syncthing}" cli ${home_args[@]+"${home_args[@]}"} "$@"
}
