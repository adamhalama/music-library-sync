#!/usr/bin/env bash
set -eu
set -o pipefail

checker=$(cd -- "$(dirname -- "$0")/../.." && pwd -P)/deploy/macos/check-legacy-push.sh
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir -p "$work/bin" "$work/old" "$work/jobs" "$work/agents" "$work/home/.config/udl" "$work/cwd"
config="$work/home/.config/udl/navidrome.yaml"

cat >"$work/bin/launchctl" <<'SH'
#!/bin/sh
[ "$1" = list ] || exit 2
if [ "$#" -eq 1 ]; then
    printf 'PID\tStatus\tLabel\n'
    for job in "$JOBS"/*; do
        if [ -e "$job" ]; then printf -- '-\t0\t%s\n' "${job##*/}"; fi
    done
    exit 0
fi
[ -s "$JOBS/$2" ] && cat "$JOBS/$2"
SH
cat >"$work/bin/pgrep" <<'SH'
#!/bin/sh
[ "$1" = -f ] || exit 2
[ -e "$PROCESSES" ] || exit 1
grep -E -- "$2" "$PROCESSES" >/dev/null || exit 1
cut -d ' ' -f 1 "$PROCESSES"
SH
printf '#!/bin/sh\necho "  export-db  back up"\n' >"$work/bin/udl"
printf '#!/bin/sh\necho "  export-db  back up"\necho "  push  mirror"\n' >"$work/old/udl"
chmod +x "$work"/bin/* "$work/old/udl"

# The same layout as "launchctl list LABEL" on macOS.
job() {
    local label=$1 argument
    shift
    {
        printf '{\n\t"Label" = "%s";\n\t"ProgramArguments" = (\n' "$label"
        for argument in "$@"; do printf '\t\t"%s";\n' "$argument"; done
        printf '\t);\n};\n'
    } >"$work/jobs/$label"
}
agent() {
    python3 - "$work/agents/$1" "${@:2}" <<'PY'
import plistlib
import sys

with open(sys.argv[1], "wb") as output:
    plistlib.dump({"Label": "example", "ProgramArguments": sys.argv[2:]}, output, fmt=plistlib.FMT_BINARY)
PY
}
search_path="$work/bin:$PATH"
expect() {
    local want=$1 text=$2 name=$3 got=0
    shift 3
    (cd "$work/cwd" && env -u UDL_NAVIDROME_CONFIG -u XDG_CONFIG_HOME HOME="$work/home" JOBS="$work/jobs" \
        PROCESSES="$work/processes" PATH="$search_path" "$checker" --agents-dir "$work/agents" "$@") >"$work/out" 2>&1 || got=$?
    if [ "$got" -ne "$want" ] || ! grep -Fq -- "$text" "$work/out"; then
        cat "$work/out" >&2
        printf 'Case "%s": exit %s, want %s and "%s"\n' "$name" "$got" "$want" "$text" >&2
        exit 1
    fi
    rm -rf "$work/jobs" "$work/agents" "$work/processes" "$config" "$work/cwd/udl.navidrome.yaml"
    mkdir "$work/jobs" "$work/agents"
}

expect 0 'PASS loaded jobs' 'clean machine'
job com.example.export "$work/old/udl" navidrome export-db --out /backups/push
agent export.plist "$work/old/udl" navidrome export-db --out /backups/push
printf '5 udl navidrome export-db --out /backups/push\n' >"$work/processes"
expect 0 'PASS loaded jobs' 'weekly export with the old binary'

for label in com.example.music-mirror com.apple.example application.example 0x12.anonymous; do
    job "$label" /usr/local/bin/udl navidrome push
    expect 1 "$label runs navidrome push" "loaded push labelled $label"
done
job com.example.shell /bin/sh -c 'udl navidrome push'
expect 1 'com.example.shell runs navidrome push' 'loaded push in a shell command'
: >"$work/jobs/com.example.unreadable"
expect 1 'cannot read com.example.unreadable' 'unreadable loaded job'
agent 'a [1].plist' /bin/sh -c 'udl  navidrome push'
expect 1 'a [1].plist runs navidrome push' 'installed agent that is not loaded'
printf 'junk\n' >"$work/agents/bad.plist"
expect 1 'cannot read bad.plist' 'unreadable agent'
printf '7 rsync -a --delete-delay /private/music\n' >"$work/processes"
expect 1 'FAIL running pushes: process 7' 'running rsync'

config_case() {
    printf -- "$3" >"$config"
    expect "$1" "config $config" "config: $2"
}
config_case 0 'disabled' 'enabled: false # off\nmode: remote\n'
config_case 0 'local' 'enabled: true\nmode: local # this machine\n'
config_case 1 'remote' 'enabled: true\nmode: remote\n'
config_case 1 'enabled without a mode' 'enabled: true\n'
config_case 1 'mode without enabled' 'mode: remote\n'
config_case 1 'indented top level' ' enabled: true\n mode: remote\n'
config_case 1 'flow style' '---\n{enabled: true, mode: remote}\n'
config_case 1 'merge key' 'base: &b\n  enabled: true\n  mode: remote\n<<: *b\n'
config_case 1 'quoted key' '"enabled": true\nmode: remote\n'
config_case 1 'two values' 'enabled: false\nenabled: true\n'
config_case 1 'two documents' ' enabled: true\n mode: remote\n---\nenabled: false\n'
printf 'enabled: true\nmode: local\n' >"$config"
printf 'mode: remote\n' >"$work/cwd/udl.navidrome.yaml"
expect 1 'FAIL config udl.navidrome.yaml' 'second layer changes the mode'

search_path="$work/old:$search_path"
expect 1 'FAIL binary udl: still offers navidrome push' 'old binary first on PATH'
expect 1 'FAIL binary /missing/udl' 'missing binary' --udl /missing/udl
printf 'PASS check-legacy-push.sh\n'
