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

# Records the Mesa virgl streams. This script runs in debian:trixie.
# The directory /work is the mount that holds the recorder and the outputs.

OUT=/work/out

fail() {
	echo "GUEST-FAIL: $*"
	exit 1
}

# Wait up to 20 seconds for a socket file.
wait_socket() {
	i=0
	while [ ! -S "$1" ]; do
		i=$((i + 1))
		[ "$i" -le 20 ] || return 1
		sleep 1
	done
	return 0
}

# Record one run. The first argument names the run, and the second is the argument of triangle.
record() {
	name=$1
	arg=$2
	rm -f /tmp/.virgl_real /tmp/.virgl_test

	LIBGL_ALWAYS_SOFTWARE=1 virgl_test_server --use-egl-surfaceless --use-gles \
		--socket-path=/tmp/.virgl_real >"/tmp/server-$name.log" 2>&1 &
	srv=$!
	if ! wait_socket /tmp/.virgl_real; then
		cat "/tmp/server-$name.log"
		kill "$srv" 2>/dev/null
		fail "virgl_test_server did not start for $name"
	fi

	caps=
	if [ -f /work/caps.bin ]; then
		caps="-caps /work/caps.bin"
	fi
	timeout 150 /tmp/recorder -listen /tmp/.virgl_test -server /tmp/.virgl_real \
		-out "$OUT/$name.stream" $caps >"/tmp/recorder-$name.log" 2>&1 &
	rec=$!
	if ! wait_socket /tmp/.virgl_test; then
		cat "/tmp/recorder-$name.log"
		kill "$rec" "$srv" 2>/dev/null
		fail "recorder did not listen for $name"
	fi

	GALLIUM_DRIVER=virpipe LIBGL_ALWAYS_SOFTWARE=1 EGL_PLATFORM=surfaceless \
		timeout 60 /tmp/triangle $arg >"$OUT/$name.txt" 2>&1
	rc=$?

	# The recorder ends when the client closes. Its timeout stops it if it does not end.
	wait "$rec"
	recrc=$?
	kill "$srv" 2>/dev/null
	wait "$srv" 2>/dev/null

	if [ "$rc" -ne 0 ]; then
		cat "$OUT/$name.txt"
		cat "/tmp/server-$name.log"
		fail "triangle $name exit status $rc"
	fi
	if [ "$recrc" -ne 0 ]; then
		cat "/tmp/recorder-$name.log"
		fail "recorder $name exit status $recrc"
	fi
	grep -q '^GL_RENDERER: virgl' "$OUT/$name.txt" || {
		cat "$OUT/$name.txt"
		fail "$name did not render with virgl"
	}
	grep -q '^glError 0$' "$OUT/$name.txt" || {
		cat "$OUT/$name.txt"
		fail "$name reported a GL error"
	}
	return 0
}

export DEBIAN_FRONTEND=noninteractive
mkdir -p "$OUT" || fail "cannot create $OUT"

apt-get update -qq >/tmp/apt.log 2>&1 || { tail -20 /tmp/apt.log; fail "apt-get update"; }
apt-get install -y -qq --no-install-recommends virgl-server libegl-dev libgles-dev \
	libegl1 libgles2 libgl1-mesa-dri gcc libc6-dev >>/tmp/apt.log 2>&1 ||
	{ tail -20 /tmp/apt.log; fail "apt-get install"; }
dpkg -l >"$OUT/versions.txt" || fail "dpkg -l"

# Copy the programs to /tmp, because the mount may not allow execution.
cp /work/recorder /tmp/recorder && chmod +x /tmp/recorder || fail "copy recorder"
gcc -O1 -Wall -o /tmp/triangle /work/triangle.c -lEGL -lGLESv2 || fail "gcc"

echo "== llvmpipe"
GALLIUM_DRIVER=llvmpipe LIBGL_ALWAYS_SOFTWARE=1 EGL_PLATFORM=surfaceless \
	timeout 60 /tmp/triangle >"$OUT/llvmpipe.txt" 2>&1 || { cat "$OUT/llvmpipe.txt"; fail "llvmpipe run"; }
cat "$OUT/llvmpipe.txt"

echo "== triangle"
record triangle ""
cat "$OUT/triangle.txt"

echo "== clear"
record clear clear
cat "$OUT/clear.txt"

echo "== scene llvmpipe"
GALLIUM_DRIVER=llvmpipe LIBGL_ALWAYS_SOFTWARE=1 EGL_PLATFORM=surfaceless \
	timeout 60 /tmp/triangle scene >"$OUT/scene_llvmpipe.txt" 2>&1 || { cat "$OUT/scene_llvmpipe.txt"; fail "llvmpipe scene run"; }
cat "$OUT/scene_llvmpipe.txt"

echo "== scene"
record scene scene
cat "$OUT/scene.txt"

echo "RECORD-OK"
