#!/bin/sh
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

# Runs in the debian:trixie guest of the decoder gate. It starts socat, which
# forwards the vtest socket of Mesa to the virgl-vtest server of the host. Then it
# runs the triangle program for the clear, the triangle, and the scene. The argument
# is the TCP port of the server. The outputs go to /work/out. The last line is
# GUEST-OK, or GUEST-FAILED with the reason.

socat_pid=

# fail prints GUEST-FAILED with the reason, stops socat, and exits with 1.
fail() {
	echo "GUEST-FAILED: $*"
	if [ -n "$socat_pid" ]; then
		kill "$socat_pid" 2>/dev/null
	fi
	exit 1
}

port=${1:-}
[ -n "$port" ] || fail "the port argument is missing"

export DEBIAN_FRONTEND=noninteractive
if ! apt-get update -qq >/work/apt.log 2>&1 ||
	! apt-get install -y -qq --no-install-recommends socat libegl-dev libgles-dev libegl1 libgles2 libgl1-mesa-dri gcc libc6-dev >>/work/apt.log 2>&1; then
	tail -n 20 /work/apt.log
	fail "apt-get could not install the packages"
fi
echo INSTALLED

gcc -O1 -Wall -o /tmp/triangle /work/triangle.c -lEGL -lGLESv2 || fail "gcc could not build triangle.c"
mkdir -p /work/out || fail "cannot create /work/out"

rm -f /tmp/.virgl_test
socat "UNIX-LISTEN:/tmp/.virgl_test,fork" "TCP:10.0.2.2:$port" &
socat_pid=$!

# Wait up to 20 seconds for the socket. Then wait one second more, so that socat calls listen.
i=0
while [ ! -S /tmp/.virgl_test ]; do
	i=$((i + 1))
	[ "$i" -le 20 ] || fail "socat did not create /tmp/.virgl_test"
	sleep 1
done
sleep 1

# run_case runs triangle with the arguments that follow the name. It keeps the output in out/NAME.txt.
run_case() {
	name=$1
	shift
	GALLIUM_DRIVER=virpipe LIBGL_ALWAYS_SOFTWARE=1 EGL_PLATFORM=surfaceless \
		timeout 120 /tmp/triangle "$@" >"/work/out/$name.txt" 2>&1
	rc=$?
	if [ "$rc" -ne 0 ]; then
		cat "/work/out/$name.txt"
		fail "$name exit status $rc"
	fi
}

run_case clear clear
run_case triangle
run_case scene scene
kill "$socat_pid" 2>/dev/null
echo GUEST-OK
