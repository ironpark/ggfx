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

# Record one run. The arguments are the name of the run, the program, the argument of the program,
# and "caps" or "nocaps". With "caps", the recorder replies with /work/caps.bin when it exists.
record() {
	name=$1
	prog=$2
	arg=$3
	mode=$4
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
	if [ "$mode" = caps ] && [ -f /work/caps.bin ]; then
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
		timeout 60 "$prog" $arg >"$OUT/$name.txt" 2>&1
	rc=$?

	# The recorder ends when the client closes. Its timeout stops it if it does not end.
	wait "$rec"
	recrc=$?
	kill "$srv" 2>/dev/null
	wait "$srv" 2>/dev/null

	if [ "$rc" -ne 0 ]; then
		cat "$OUT/$name.txt"
		cat "/tmp/server-$name.log"
		fail "$prog $name exit status $rc"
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

# Run one program on llvmpipe. The arguments are the output name, the program, and its argument.
llvmpipe() {
	GALLIUM_DRIVER=llvmpipe LIBGL_ALWAYS_SOFTWARE=1 EGL_PLATFORM=surfaceless \
		timeout 60 "$2" $3 >"$OUT/$1.txt" 2>&1 || { cat "$OUT/$1.txt"; fail "llvmpipe run $1"; }
	cat "$OUT/$1.txt"
}

export DEBIAN_FRONTEND=noninteractive
mkdir -p "$OUT" || fail "cannot create $OUT"

apt-get update -qq >/tmp/apt.log 2>&1 || { tail -20 /tmp/apt.log; fail "apt-get update"; }
apt-get install -y -qq --no-install-recommends virgl-server libegl-dev libgles-dev libgl-dev libopengl-dev \
	libegl1 libgles2 libgl1-mesa-dri gcc libc6-dev >>/tmp/apt.log 2>&1 ||
	{ tail -20 /tmp/apt.log; fail "apt-get install"; }
dpkg -l >"$OUT/versions.txt" || fail "dpkg -l"

# Copy the programs to /tmp, because the mount may not allow execution.
cp /work/recorder /tmp/recorder && chmod +x /tmp/recorder || fail "copy recorder"
gcc -O1 -Wall -o /tmp/triangle /work/triangle.c -lEGL -lGLESv2 || fail "gcc triangle"
gcc -O1 -Wall -o /tmp/probe /work/probe.c -lEGL -lOpenGL || fail "gcc probe"

echo "== llvmpipe"
llvmpipe llvmpipe /tmp/triangle ""

echo "== triangle"
record triangle /tmp/triangle "" caps
cat "$OUT/triangle.txt"

echo "== clear"
record clear /tmp/triangle clear caps
cat "$OUT/clear.txt"

echo "== scene llvmpipe"
llvmpipe scene_llvmpipe /tmp/triangle scene

echo "== scene"
record scene /tmp/triangle scene caps
cat "$OUT/scene.txt"

echo "== texture llvmpipe"
llvmpipe texture_llvmpipe /tmp/triangle texture

echo "== texture"
record texture /tmp/triangle texture caps
cat "$OUT/texture.txt"

# The scenes of the shader opcodes: compares and arithmetic, integers, discard with gl_FragCoord,
# branches, loops, and derivatives.
for scene in arith integer kill branch loop deriv; do
	echo "== $scene llvmpipe"
	llvmpipe "${scene}_llvmpipe" /tmp/triangle "$scene"
	echo "== $scene"
	record "$scene" /tmp/triangle "$scene" caps
	cat "$OUT/$scene.txt"
done

# The EGL configs, the GL extensions, and the limits that Mesa reports for the capsets. The run draws
# nothing, so run.sh keeps only its text.
echo "== configs"
record configs /tmp/triangle configs caps
cat "$OUT/configs.txt"

# The depth and stencil scenes: the stencil clip, the depth test, the depth and stencil clear, the DSA
# fields, the stencil references, the references of two faces, the depth texture, and the polygon offset
# without and with the depth test.
for scene in stencil depth dsclear dsafields stencilref stencilref2 depthtex offset offset2; do
	echo "== $scene llvmpipe"
	llvmpipe "${scene}_llvmpipe" /tmp/triangle "$scene"
	echo "== $scene"
	record "$scene" /tmp/triangle "$scene" caps
	cat "$OUT/$scene.txt"
done

# The copy scenes: glCopyTexSubImage2D between textures, glCopyTexImage2D into a new texture,
# glCopyTexSubImage2D into an RGB texture, glCopyTexSubImage2D from a pbuffer, and glGenerateMipmap. Mesa
# sends BLIT for each copy and for each level of the mipmap.
for scene in copysub copyimg copyrgb copypb mipmap; do
	echo "== $scene llvmpipe"
	llvmpipe "${scene}_llvmpipe" /tmp/triangle "$scene"
	echo "== $scene"
	record "$scene" /tmp/triangle "$scene" caps
	cat "$OUT/$scene.txt"
done

# The vertex scenes: the vertex format of each GL type, a constant attribute, the attribute of
# GL_UNSIGNED_SHORT with 2 components that is not normalized, the instanced draws, the draw modes from
# GL_POINTS to GL_TRIANGLE_FAN, and gl_PointCoord.
for scene in vformats constattr ushort2 instanced lines pointcoord; do
	echo "== $scene llvmpipe"
	llvmpipe "${scene}_llvmpipe" /tmp/triangle "$scene"
	echo "== $scene"
	record "$scene" /tmp/triangle "$scene" caps
	cat "$OUT/$scene.txt"
done

# The probe needs texture views and swizzles of desktop OpenGL, so it gets the capsets of the server.
echo "== probe"
record probe /tmp/probe "" nocaps
cat "$OUT/probe.txt"

echo "RECORD-OK"
