#!/usr/bin/env bash
# Run on Linux with /dev/fuse, fusermount3, Bash, and Python 3.
# Upstream OpenAI mcpfs revision: 48b359f59fb58b7d679594d42dadaa205fd2e62c.
# In that checkout, run cargo build --locked --release -p mcpfs-fusefs.
set -euo pipefail

if [[ $# != 3 ]]; then
    printf 'Usage: %s COMPUTER MCPFS_CHECKOUT MCPFS_FUSEFS\n' "$0" >&2
    exit 2
fi
computer=$(realpath -- "$1")
fixture=$(realpath -- "$2/tests/mcp_server.py")
fusefs=$(realpath -- "$3")
python=$(command -v python3)
if [[ ! -x "$computer" || ! -f "$fixture" || ! -x "$fusefs" ]]; then
    printf 'Need both built executables and the upstream fixture file\n' >&2
    exit 2
fi

work=$(mktemp -d)
mount=$work/mount
pid=''
mkdir "$mount"
cleanup() {
    if mountpoint -q "$mount"; then
        fusermount3 -uz -- "$mount" || true
    fi
    if [[ -n "$pid" ]]; then
        kill "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
    fi
    rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

"$fusefs" mount "$mount" \
    --server alpha stdio:// --command "$python" "$fixture" --tools-only --fixture-name alpha --call-log "$work/fuse-alpha" \
    --server beta stdio:// --command "$python" "$fixture" --tools-only --fixture-name beta --call-log "$work/fuse-beta" \
    >"$work/fuse.log" 2>&1 &
pid=$!
for ((attempt = 0; attempt < 100; attempt++)); do
    if mountpoint -q "$mount"; then
        break
    fi
    if ! kill -0 "$pid" 2>/dev/null; then
        break
    fi
    sleep 0.1
done
if ! mountpoint -q "$mount"; then
    cat "$work/fuse.log" >&2
    printf 'FUSE mount did not become ready\n' >&2
    exit 1
fi

"$python" - "$fixture" "$work" >"$work/computer.json" <<'PY'
import json
import sys

fixture, work = sys.argv[1:]
json.dump(
    {"mcpServers": {
        name: {
            "command": sys.executable,
            "args": [fixture, "--tools-only", "--fixture-name", name,
                     "--call-log", f"{work}/computer-{name}"],
        }
        for name in ("alpha", "beta")
    }},
    sys.stdout,
)
PY

common=$(cat <<'SH'
set -eu
expect() {
    if [[ "$1" != "$2" ]]; then
        printf '%s\nexpected: %s\nactual:   %s\n' "$3" "$1" "$2" >&2
        exit 1
    fi
}
expect_output() {
    local want=$1 actual
    shift
    # Keep trailing newlines inside the substitution and propagate a failed command.
    actual=$("$@" && printf '.') || return $?
    expect "$want." "$actual" "$*"
}
status() {
    expected=$1
    shift
    got=0
    "$@" >/dev/null 2>&1 || got=$?
    expect "$expected" "$got" "$* exit status"
}
SH
)
discovery=$(cat <<'SH'
expect_output $'tools/alpha:do_stuff\ntools/beta:do_stuff\n' "$root/search" --tools DO_STUFF
expect_output $'tools/alpha_only\n' "$root/search" alpha_only
expect_output '' "$root/search" --skills do_stuff
status 1 "$root/search" --unknown
status 0 "$root/search" --help
status 0 test -x "$root/alpha/tools/do_stuff"
status 1 test -e "$root/tools/do_stuff"
manual=$(cat "$root/alpha/tools/do_stuff")
[[ $manual == *"Return the arguments"* ]]
help=$("$root/tools/alpha:do_stuff" --help)
[[ $help == *"An item count."* ]]
SH
)
calls=$(cat <<'SH'
expect_output $'{"fixture":"alpha:do_stuff","foo":7}\n' "$root/alpha/tools/do_stuff" --foo 7
printf '%s' '{"enabled":true}' | expect_output $'{"enabled":true,"fixture":"beta:do_stuff"}\n' "$root/tools/beta:do_stuff" -
expect_output $'{"fixture":"beta:beta_only","value":"text"}\n' "$root/tools/beta_only" '{"value":"text"}'
expect_output $'{\n  "fixture": "alpha:do_stuff",\n  "pretty": false\n}\n' "$root/tools/alpha:do_stuff" --pretty -- --pretty=false
expect_output $'first\nsecond\r\nlast' "$root/tools/beta:result_format" --value=text
status 2 "$root/tools/alpha:do_stuff" --foo
status 1 "$root/tools/alpha:do_stuff" --foo=bad
expect_output $'{"fixture":"beta:bad/tool"}\n' "$root/beta/tools/bad%2Ftool" </dev/null
got=0
failure=$("$root/tools/alpha:fail" '{}') || got=$?
expect 1 "$got" 'tool error exit status'
got=0
rpc_error=$("$root/tools/beta:rpc_error" '{}') || got=$?
expect 1 "$got" 'RPC error exit status'
printf '%s\n' "$failure" "$rpc_error"
SH
)

run_both() {
    local payload fuse_root
    payload=$common$'\n'$1
    printf -v fuse_root '%q' "$mount"
    printf 'OpenAI mcpfs: %s\n' "$2"
    timeout 45s bash -c "root=$fuse_root"$'\n'"$payload" </dev/null >"$work/fuse.out"
    printf 'computer: %s\n' "$2"
    timeout 45s "$computer" -config "$work/computer.json" -mcp-root /catalog \
        -c "root=/catalog"$'\n'"$payload" </dev/null >"$work/computer.out"
}

run_both "$discovery" 'catalog discovery'
for label in fuse computer; do
    for server in alpha beta; do
        if [[ -s "$work/$label-$server" ]]; then
            printf '%s invoked %s during discovery\n' "$label" "$server" >&2
            cat "$work/$label-$server" >&2
            exit 1
        fi
    done
done
run_both "$calls" 'tool invocation'
for label in fuse computer; do
    diff -u <(printf '%s\n' do_stuff do_stuff fail) "$work/$label-alpha"
    diff -u <(printf '%s\n' do_stuff beta_only result_format bad/tool rpc_error) "$work/$label-beta"
done
"$python" - "$work/fuse.out" "$work/computer.out" <<'PYTEST'
import json
import sys

for path in sys.argv[1:]:
    with open(path) as output:
        tool_error, rpc_error = map(json.loads, output)
    assert tool_error["isError"] is True, (path, tool_error)
    assert tool_error["content"] == [{"type": "text", "text": "alpha:fail"}], (
        path, tool_error
    )
    assert "-32601" in rpc_error["error"]["message"], (path, rpc_error)
    assert "tool rpc error" in rpc_error["error"]["message"], (path, rpc_error)
PYTEST
printf 'Both implementations passed MCP tool conformance checks\n'
