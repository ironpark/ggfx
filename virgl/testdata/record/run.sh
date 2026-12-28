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

# Records the Mesa virgl streams in a debian:trixie guest under rungv.
#
# Usage: RUNGV=<rungv program> [GVX_CACHE_DIR=<layer cache>] [CAPS=<caps file>] run.sh [DEST_DIR]
# DEST_DIR defaults to the virgl/testdata directory, the parent of this directory.
# The script copies clear.stream, triangle.stream, triangle.txt, and llvmpipe.txt to DEST_DIR.
# It also copies scene.stream, scene.txt, scene_llvmpipe.txt, texture.stream, texture.txt,
# texture_llvmpipe.txt, probe.stream, and probe.txt when the guest made them. The same holds for the
# stream, the text, and the llvmpipe text of the scenes arith, integer, kill, branch, loop, and deriv,
# and of the depth and stencil scenes stencil, depth, dsclear, dsafields, stencilref, stencilref2,
# depthtex, offset, and offset2. It copies the same three files of the copy scenes copysub, copyimg,
# copyrgb, copypb, and mipmap, and of the vertex scenes vformats, constattr, ushort2, instanced, lines,
# and pointcoord. It copies configs.txt, which holds the EGL configs, the GL extensions, and the limits
# that Mesa reports for the capsets.
# CAPS applies to every run except the probe, which gets the capsets of virgl_test_server.
# It keeps clear.txt in the work directory, which it prints.

set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd) || exit 1
dest=${1:-$(cd "$here/.." && pwd)} || exit 1
: "${RUNGV:?set RUNGV to the path of the rungv program}"

work=$(mktemp -d) || exit 1
mkdir -p "$work/out" "$dest" || exit 1
cp "$here/guest.sh" "$here/triangle.c" "$here/probe.c" "$work/" || exit 1
(cd "$here" && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o "$work/recorder" .) ||
	{ echo "run.sh: build of the recorder failed" >&2; exit 1; }
if [ -n "${CAPS:-}" ]; then
	cp "$CAPS" "$work/caps.bin" || exit 1
fi

# rungv needs a Windows path for the bind mount when the script runs in Git Bash.
if command -v cygpath >/dev/null 2>&1; then
	mount_src=$(cygpath -m "$work") || exit 1
else
	mount_src=$work
fi

cache_args=()
if [ -n "${GVX_CACHE_DIR:-}" ]; then
	cache_args=(-cache-dir "$GVX_CACHE_DIR")
fi

log="$work/guest.log"
MSYS_NO_PATHCONV=1 "$RUNGV" run "${cache_args[@]}" -net nat \
	--mount "type=bind,src=$mount_src,dst=/work" \
	--entrypoint /bin/sh debian:trixie /work/guest.sh 2>&1 | tee "$log"
status=${PIPESTATUS[0]}

last=$(tail -n 1 "$log" | tr -d '\r')
if [ "$status" -ne 0 ] || [ "$last" != "RECORD-OK" ]; then
	echo "run.sh: recording failed, see $log" >&2
	exit 1
fi

for f in clear.stream triangle.stream triangle.txt llvmpipe.txt; do
	cp "$work/out/$f" "$dest/$f" || exit 1
done
for f in scene.stream scene.txt scene_llvmpipe.txt texture.stream texture.txt texture_llvmpipe.txt probe.stream probe.txt \
	arith.stream arith.txt arith_llvmpipe.txt integer.stream integer.txt integer_llvmpipe.txt \
	kill.stream kill.txt kill_llvmpipe.txt branch.stream branch.txt branch_llvmpipe.txt \
	loop.stream loop.txt loop_llvmpipe.txt deriv.stream deriv.txt deriv_llvmpipe.txt configs.txt \
	stencil.stream stencil.txt stencil_llvmpipe.txt depth.stream depth.txt depth_llvmpipe.txt \
	dsclear.stream dsclear.txt dsclear_llvmpipe.txt dsafields.stream dsafields.txt dsafields_llvmpipe.txt \
	stencilref.stream stencilref.txt stencilref_llvmpipe.txt stencilref2.stream stencilref2.txt stencilref2_llvmpipe.txt \
	depthtex.stream depthtex.txt depthtex_llvmpipe.txt offset.stream offset.txt offset_llvmpipe.txt \
	offset2.stream offset2.txt offset2_llvmpipe.txt copysub.stream copysub.txt copysub_llvmpipe.txt \
	copyimg.stream copyimg.txt copyimg_llvmpipe.txt copyrgb.stream copyrgb.txt copyrgb_llvmpipe.txt \
	copypb.stream copypb.txt copypb_llvmpipe.txt mipmap.stream mipmap.txt mipmap_llvmpipe.txt \
	vformats.stream vformats.txt vformats_llvmpipe.txt constattr.stream constattr.txt constattr_llvmpipe.txt \
	ushort2.stream ushort2.txt ushort2_llvmpipe.txt instanced.stream instanced.txt instanced_llvmpipe.txt \
	lines.stream lines.txt lines_llvmpipe.txt pointcoord.stream pointcoord.txt pointcoord_llvmpipe.txt; do
	if [ -f "$work/out/$f" ]; then
		cp "$work/out/$f" "$dest/$f" || exit 1
	fi
done
echo "run.sh: copied the recordings and the text outputs to $dest"
echo "run.sh: clear.txt stays in $work/out/clear.txt"
