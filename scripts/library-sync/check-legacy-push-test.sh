#!/usr/bin/env bash
set -eu
set -o pipefail

repo=$(cd -- "$(dirname -- "$0")/../.." && pwd -P)
checker="$repo/deploy/macos/check-legacy-push.sh"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
work=$(cd -- "$work" && pwd -P)

mkdir -p "$work/fakebin" "$work/newbin" "$work/oldbin" "$work/home/.config/udl" "$work/cwd"

cat >"$work/fakebin/launchctl" <<'SH'
#!/usr/bin/env bash
set -eu
case "${1:-}" in
    list) cat -- "$FIXTURE_LCTL_LIST" ;;
    print) cat -- "$FIXTURE_LCTL_DIR/${2##*/}" ;;
    *) exit 2 ;;
esac
SH
cat >"$work/fakebin/pgrep" <<'SH'
#!/usr/bin/env bash
set -eu
[ "$#" -eq 2 ] && [ "$1" = "-fl" ] || exit 2
[ -s "$FIXTURE_PS" ] || exit 1
grep -E -- "$2" "$FIXTURE_PS"
SH
cat >"$work/newbin/udl" <<'SH'
#!/usr/bin/env bash
printf 'Usage:\n  udl navidrome [command]\n\nAvailable Commands:\n  export-db   backup\n  status      check\n'
SH
cat >"$work/oldbin/udl" <<'SH'
#!/usr/bin/env bash
printf 'Usage:\n  udl navidrome [command]\n\nAvailable Commands:\n  export-db   backup\n  push        legacy mirror\n'
SH
chmod +x "$work/fakebin/launchctl" "$work/fakebin/pgrep" "$work/newbin/udl" "$work/oldbin/udl"

write_plist() {
    local dest=$1 label=$2; shift 2
    python3 - "$dest" "$label" "$@" <<'PY'
import plistlib, sys
with open(sys.argv[1], "wb") as fh:
    plistlib.dump({"Label": sys.argv[2], "ProgramArguments": sys.argv[3:]}, fh)
PY
}

reset_case() {
    rm -rf -- "$work/agents" "$work/lctl" "$work/ps" "$work/home/.config/udl/navidrome.yaml" "$work/cwd/udl.navidrome.yaml"
    mkdir -p "$work/agents" "$work/lctl/jobs"
    printf 'PID\tStatus\tLabel\n-\t0\tcom.apple.Finder\n' >"$work/lctl/list"
    : >"$work/ps"
    export FIXTURE_LCTL_LIST="$work/lctl/list" FIXTURE_LCTL_DIR="$work/lctl/jobs" FIXTURE_PS="$work/ps"
}

run_case() {
    local name=$1 want_rc=$2 want_re=$3 path_prefix=$4; shift 4
    local rc=0
    (cd "$work/cwd" && env -u UDL_NAVIDROME_CONFIG HOME="$work/home" XDG_CONFIG_HOME="$work/home/.config" \
        PATH="$path_prefix:$work/fakebin:$PATH" "$checker" --agents-dir "$work/agents" "$@") >"$work/out" 2>&1 || rc=$?
    if [ "$rc" -ne "$want_rc" ] || ! grep -Eq "$want_re" "$work/out" || ! grep -Fq 'NOTE ' "$work/out"; then
        cat "$work/out" >&2
        printf 'Case %q failed: got rc=%d want=%d\n' "$name" "$rc" "$want_rc" >&2
        exit 1
    fi
}

# Clean machine.
reset_case
run_case "clean" 0 '^PASS installed agents' "$work/newbin"

# Weekly navidrome export-db on the same old binary (installed, loaded, running) + read-only check.
reset_case
write_plist "$work/agents/com.example.navidrome-export.plist" "com.example.navidrome-export" \
    "$work/oldbin/udl" "navidrome" "export-db" "--out" "$work/backups"
printf -- '-\t0\tcom.example.navidrome-export\n' >>"$FIXTURE_LCTL_LIST"
printf 'arguments = {\n\t%s/oldbin/udl\n\tnavidrome\n\texport-db\n}\n' "$work" >"$FIXTURE_LCTL_DIR/com.example.navidrome-export"
printf '4321 %s/oldbin/udl navidrome export-db --out /tmp/push\n' "$work" >"$FIXTURE_PS"
before=$(ls -la "$work/agents")
run_case "weekly export-db on old binary" 0 '^PASS loaded launchd jobs' "$work/newbin"
[ "$before" = "$(ls -la "$work/agents")" ]

# Installed agent (not loaded), unreadable plist, loaded job (not installed).
reset_case
write_plist "$work/agents/push [1].plist" "com.example.push" "/bin/sh" "-c" "udl navidrome push"
run_case "installed not loaded" 1 '^FAIL installed agent: runs navidrome push: push \[1\]\.plist' "$work/newbin"

reset_case
printf 'not a plist\n' >"$work/agents/bad.plist"
run_case "unreadable plist" 1 '^FAIL installed agent: unreadable plist' "$work/newbin"

reset_case
printf -- '-\t0\tcom.example.udl.push\n' >>"$FIXTURE_LCTL_LIST"
printf 'arguments = {\n\t/usr/local/bin/udl\n\tnavidrome\n\tpush\n}\n' >"$FIXTURE_LCTL_DIR/com.example.udl.push"
run_case "loaded not installed" 1 '^FAIL loaded launchd job runs navidrome push: com\.example\.udl\.push' "$work/newbin"

# Config cases: enabled remote, enabled: false, enabled non-remote, mode-only.
reset_case
printf 'enabled: true\nmode: remote\n' >"$work/home/.config/udl/navidrome.yaml"
run_case "enabled remote" 1 'set enabled: false' "$work/newbin"
printf 'enabled: false # off\nmode: remote\n' >"$work/home/.config/udl/navidrome.yaml"
run_case "enabled false" 0 '^PASS navidrome config files' "$work/newbin"
printf 'enabled: true\nmode: local\n' >"$work/home/.config/udl/navidrome.yaml"
run_case "enabled non-remote" 1 'set enabled: false' "$work/newbin"
printf 'mode: local\n' >"$work/home/.config/udl/navidrome.yaml"
run_case "mode only" 0 '^PASS navidrome config files' "$work/newbin"

# Running processes, PATH shadowing, and explicit flags with spaces/globs.
reset_case
printf '9001 /usr/local/bin/udl navidrome push\n' >"$FIXTURE_PS"
run_case "running navidrome push" 1 '^FAIL running process:' "$work/newbin"
printf '9002 rsync -av --delete-delay /a /b\n' >"$FIXTURE_PS"
run_case "running rsync delete-delay" 1 '^FAIL running process:' "$work/newbin"

reset_case
run_case "old binary shadows PATH" 1 '^FAIL udl binary still offers navidrome push' "$work/oldbin:$work/newbin"
mkdir -p "$work/space dir"
printf 'enabled: false\n' >"$work/space dir/nav [1].yaml"
run_case "explicit flags with spaces" 0 '^PASS udl binary:' "$work/newbin" \
    --navidrome-config "$work/space dir/nav [1].yaml" --udl "$work/newbin/udl"

printf 'PASS check-legacy-push.sh offline tests\n'
