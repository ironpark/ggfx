#!/usr/bin/env bash
set -euo pipefail

if [[ "${1:-}" == "-h" || "${1:-}" == "--help" ]]; then
  cat <<'USAGE'
Usage: scripts/test-dmabuf-lima.sh [go test binary flags]

Runs the DMA-BUF import tests of internal/graphicsdriver/zigdriver on lavapipe, with Vulkan
validation, in a Lima virtual machine. They need a Linux kernel with udmabuf and sw_sync, which
container runtimes on macOS may not have (gVisor has neither).

The driver and the tests are cross-compiled on the host. The machine is made at the first run,
mounts nothing of the host, and is kept. To remove it: limactl delete -f ggfx-dmabuf

Arguments are passed to the test binary. By default it runs -test.run DMABuf; to run all of the
package's tests: scripts/test-dmabuf-lima.sh -test.shuffle=on

Environment:
  GGFX_LIMA_INSTANCE  Lima instance to run in (default: ggfx-dmabuf).
  ZIG                 Zig binary to use (default: zig on PATH).
USAGE
  exit 0
fi

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
VM="${GGFX_LIMA_INSTANCE:-ggfx-dmabuf}"
[[ $# -gt 0 ]] || set -- -test.v -test.run DMABuf

if ! limactl list -q | grep -qx "$VM"; then
  limactl create --name="$VM" --cpus=4 --memory=4 --disk=20 --mount-none --containerd=none \
    --tty=false template:ubuntu-24.04
fi
[[ "$(limactl list --format '{{.Status}}' "$VM")" == Running ]] || limactl start --tty=false "$VM"
vm() { limactl shell --workdir / "$VM" "$@"; }

if ! vm test -f /usr/share/vulkan/explicit_layer.d/VkLayer_khronos_validation.json; then
  vm sudo apt-get update
  vm sudo env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    libvulkan1 mesa-vulkan-drivers vulkan-validationlayers
fi

case "$(vm uname -m)" in
  aarch64) ZIG_ARCH=aarch64 GO_ARCH=arm64 ;;
  x86_64) ZIG_ARCH=x86_64 GO_ARCH=amd64 ;;
  *) echo "Unsupported architecture" >&2; exit 1 ;;
esac

OUT="$ROOT_DIR/zig/zig-out/dmabuf"
(cd "$ROOT_DIR/zig" && "${ZIG:-zig}" build -Dtarget="$ZIG_ARCH-linux-gnu" -Doptimize=Debug --prefix "$OUT")
(cd "$ROOT_DIR" && CGO_ENABLED=0 GOOS=linux GOARCH="$GO_ARCH" \
  go test -c -o "$OUT/zigdriver.test" ./internal/graphicsdriver/zigdriver)

DIR="$(vm mktemp -d /tmp/ggfx-dmabuf.XXXXXX)"
LOG="$(mktemp)"
trap 'rm -f "$LOG"; vm sudo rm -rf "$DIR"' EXIT
# The tests read the golden batches by their path in the repository.
PKG="$DIR/internal/graphicsdriver/zigdriver"
vm mkdir -p "$PKG" "$DIR/zig/tests/golden"
limactl copy "$OUT/zigdriver.test" "$OUT/lib/libggfx_driver.so" "$VM:$PKG/"
limactl copy "$ROOT_DIR"/zig/tests/golden/*.bin "$VM:$DIR/zig/tests/golden/"

# Root opens /dev/udmabuf and sw_sync. GGFX_DMABUF_STRICT makes a missing one a failure.
set +e
vm sudo env -C "$PKG" GGFX_DRIVER=zig GGFX_DRIVER_STRICT=1 GGFX_DMABUF_STRICT=1 \
  GGFX_DRIVER_LIB="$PKG/libggfx_driver.so" \
  VK_INSTANCE_LAYERS=VK_LAYER_KHRONOS_validation \
  VK_LAYER_ENABLES=VK_VALIDATION_FEATURE_ENABLE_SYNCHRONIZATION_VALIDATION_EXT \
  timeout -s KILL 120 ./zigdriver.test "$@" 2>&1 | tee "$LOG"
STATUS="${PIPESTATUS[0]}"
set -e

# lavapipe leaves a VkDrmFormatModifierPropertiesList2EXT as it is (Mesa 25.2), from which the layer
# concludes that a modifier has no format feature. VkDrmFormatModifierPropertiesListEXT, which the
# driver uses, has them.
COUNT="$(grep -E 'Validation (Error|Warning):|VUID-|SYNC-|UNASSIGNED-' "$LOG" \
  | grep -vc '^VUID-VkImageViewCreateInfo-None-02273' || true)"
echo "==> Vulkan validation messages: $COUNT"
[[ "$STATUS" -eq 0 ]] || exit "$STATUS"
[[ "$COUNT" -eq 0 ]] || { echo "FAIL: Vulkan validation reported $COUNT message(s)" >&2; exit 1; }
