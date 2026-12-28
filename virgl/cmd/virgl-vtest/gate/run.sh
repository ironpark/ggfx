#!/usr/bin/env bash
# Copyright 2026 The ggfx Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Runs the guest GPU gate of virgl-vtest. The server draws on the host GPU. A
# debian:trixie guest under rungv sends the virgl commands of a triangle program
# to the server. The script then compares the output pixels with the references.
#
# Usage: RUNGV=<rungv program> [GVX_CACHE_DIR=<layer cache>] [GGFX_GATE_PORT=<port>]
#        [GGFX_GATE_WARP=1] bash virgl/cmd/virgl-vtest/gate/run.sh
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/../../.." && pwd) # the directory of the module
port=${GGFX_GATE_PORT:-7200}

case "$(uname -s)" in
MINGW* | MSYS* | CYGWIN*) exe=".exe" ;;
*) exe="" ;;
esac

TMP=""
server_pid=""
guest_pid=""

# native prints a path in the form that a native program reads.
native() {
	if command -v cygpath >/dev/null 2>&1; then
		cygpath -m "$1"
	else
		printf '%s\n' "$1"
	fi
}

# fail prints the reason of a failure to stderr, then exits with 1.
fail() {
	printf 'decoder gate: %s\n' "$1" >&2
	exit 1
}

# stop_pid stops the process with the PID $1. It waits up to 5 seconds for the process to end,
# then it kills the process. An empty PID does nothing.
stop_pid() {
	local pid=$1 i=0
	if [ -z "$pid" ]; then
		return 0
	fi
	kill "$pid" 2>/dev/null || true
	while kill -0 "$pid" 2>/dev/null && [ "$i" -lt 5 ]; do
		sleep 1
		i=$((i + 1))
	done
	kill -9 "$pid" 2>/dev/null || true
	wait "$pid" 2>/dev/null || true
}

# finish runs on every exit. It stops the guest and the server by their PIDs. After a success it
# removes the work directory. After a failure it prints the end of both logs and the work directory.
finish() {
	local rc=$?
	trap - EXIT
	set +e
	stop_pid "$guest_pid"
	stop_pid "$server_pid"
	if [ "$rc" -eq 0 ]; then
		if [ -n "$TMP" ]; then
			rm -rf "$TMP" 2>/dev/null
		fi
	else
		if [ -n "$TMP" ] && [ -f "$TMP/server.log" ]; then
			echo "last 30 lines of the server log:"
			tail -n 30 "$TMP/server.log"
		fi
		if [ -n "$TMP" ] && [ -f "$TMP/guest.log" ]; then
			echo "last 30 lines of the guest log:"
			tail -n 30 "$TMP/guest.log"
		fi
		if [ -n "$TMP" ]; then
			echo "work directory: $TMP"
		fi
	fi
	exit "$rc"
}
trap finish EXIT
trap 'exit 130' INT TERM

: "${RUNGV:?set RUNGV to the path of the rungv program}"

TMP=$(mktemp -d)
printf '%s\n' "$TMP"
mkdir -p "$TMP/work/out"

(cd "$root" && go build -o "$TMP/virgl-vtest$exe" ./cmd/virgl-vtest) || fail "build of virgl-vtest failed"
(cd "$root" && go build -o "$TMP/comparepix$exe" ./cmd/virgl-vtest/gate/comparepix) || fail "build of comparepix failed"
cp "$here/guest.sh" "$TMP/work/guest.sh"
cp "$root/testdata/record/triangle.c" "$TMP/work/triangle.c"

warp=()
if [ "${GGFX_GATE_WARP:-}" = 1 ]; then
	warp=(-warp)
fi
"$TMP/virgl-vtest$exe" -listen "127.0.0.1:$port" ${warp[@]+"${warp[@]}"} \
	>"$TMP/server.log" 2>&1 </dev/null &
server_pid=$!

# Wait up to 30 seconds for the adapter line of the server. Stop at once when the server ends.
adapter=""
i=0
while :; do
	adapter=$(sed -n 's/^virgl-vtest: \(.*\) on [^ ]*$/\1/p' "$TMP/server.log" 2>/dev/null | tr -d '\r' | head -n 1) || true
	[ -z "$adapter" ] || break
	kill -0 "$server_pid" 2>/dev/null || fail "the server ended before it named its adapter"
	[ "$i" -lt 30 ] || fail "the server did not name its adapter within 30 seconds"
	sleep 1
	i=$((i + 1))
done

if [ "${GGFX_GATE_WARP:-}" != 1 ] && [ "$adapter" = "Microsoft Basic Render Driver" ]; then
	fail "the server uses the software adapter, set GGFX_GATE_WARP=1 for it"
fi

cache_args=()
if [ -n "${GVX_CACHE_DIR:-}" ]; then
	cache_args=(-cache-dir "$GVX_CACHE_DIR")
fi
limit=()
if command -v timeout >/dev/null 2>&1; then
	limit=(timeout 600)
fi
MSYS_NO_PATHCONV=1 ${limit[@]+"${limit[@]}"} "$RUNGV" run ${cache_args[@]+"${cache_args[@]}"} -net nat \
	--mount "type=bind,src=$(native "$TMP/work"),dst=/work" \
	--entrypoint /bin/sh debian:trixie /work/guest.sh "$port" \
	>"$TMP/guest.log" 2>&1 </dev/null &
guest_pid=$!

guest_rc=0
wait "$guest_pid" || guest_rc=$?
guest_pid=""
if [ "$guest_rc" -ne 0 ]; then
	fail "the guest ended with status $guest_rc"
fi
if [ "$(tail -n 1 "$TMP/guest.log" | tr -d '\r')" != "GUEST-OK" ]; then
	fail "the guest did not end with GUEST-OK"
fi

# Wait briefly for the server to finish closing and logging the three guest connections
# (clear, triangle, scene) before shutting it down.
i=0
while [ "$i" -lt 25 ]; do
	if awk '{ sub(/\r$/, "") }
		/^virgl-vtest: connection [0-9]+: closed$/ { closed++; next }
		/connection/ { err = 1 }
		END { exit !(err || closed >= 3) }' "$TMP/server.log" 2>/dev/null; then
		break
	fi
	sleep 0.2
	i=$((i + 1))
done

stop_pid "$server_pid"
server_pid=""

# has_line succeeds when a line of the file $1 equals the text $2, after the CR of the line is removed.
has_line() {
	tr -d '\r' <"$1" | TEXT="$2" awk '$0 == ENVIRON["TEXT"] { found = 1 } END { exit !found }'
}

renderer="GL_RENDERER: virgl ($adapter)"
for name in clear triangle scene; do
	if ! has_line "$TMP/work/out/$name.txt" "$renderer"; then
		fail "$name.txt does not hold \"$renderer\""
	fi
	if ! has_line "$TMP/work/out/$name.txt" "glError 0"; then
		fail "$name.txt does not hold glError 0"
	fi
done

if ! "$TMP/comparepix$exe" -const 51,102,153,255 "$(native "$TMP/work/out/clear.txt")" 1; then
	fail "clear.txt does not hold the clear color 51 102 153 255"
fi
if ! "$TMP/comparepix$exe" "$(native "$root/testdata/llvmpipe.txt")" "$(native "$TMP/work/out/triangle.txt")" 2; then
	fail "triangle.txt differs from virgl/testdata/llvmpipe.txt"
fi
if ! "$TMP/comparepix$exe" "$(native "$root/testdata/limited/scene_llvmpipe.txt")" "$(native "$TMP/work/out/scene.txt")" 2; then
	fail "scene.txt differs from virgl/testdata/limited/scene_llvmpipe.txt"
fi

# A connection ends without an error only with the exact text of a normal close. An error can hold the word
# closed too. Require at least the three gate connections (clear, triangle, scene); an unreadable log fails.
if ! awk '{ sub(/\r$/, "") }
	/^virgl-vtest: connection [0-9]+: closed$/ { closed++; next }
	/connection/ { bad = 1 }
	END { exit bad || closed < 3 }' "$TMP/server.log"; then
	fail "the server log holds a connection error or missed a closed connection"
fi

echo "DECODER-GATE-OK"
