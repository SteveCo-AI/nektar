#!/usr/bin/env bash
# Reproducible AMD SEV-SNP Confidential VM Initramfs + Launch Measurement Builder for Nektar
# Produces a deterministic, SSH-free, root-shell-free initramfs containing the static zero-CGO
# `nektar` binary and prints the exact 48-byte (96-hex) SHA-384 `allowedMeasurementsHex` digest.
set -euo pipefail

export LC_ALL=C
export TZ=UTC
export SOURCE_DATE_EPOCH="${SOURCE_DATE_EPOCH:-1700000000}"

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
OUT_DIR="${OUT_DIR:-${ROOT_DIR}/dist/confidential-vm}"
VCPUS="${VCPUS:-2}"
VCPU_TYPE="${VCPU_TYPE:-EPYC-v4}"
OVMF_PATH="${OVMF_PATH:-/usr/share/ovmf/OVMF.amdsev.fd}"
KERNEL_PATH="${KERNEL_PATH:-/boot/vmlinuz}"
CMDLINE="console=ttyS0 panic=-1 quiet noreplace-smp init=/init"

mkdir -p "${OUT_DIR}/rootfs/bin" "${OUT_DIR}/rootfs/dev" "${OUT_DIR}/rootfs/proc" "${OUT_DIR}/rootfs/sys" "${OUT_DIR}/rootfs/run"

echo "[1/4] Building deterministic zero-CGO nektar linux/amd64 binary..."
(
  cd "${ROOT_DIR}"
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -buildvcs=false -ldflags="-s -w -buildid=" \
    -o "${OUT_DIR}/rootfs/bin/nektar" ./cmd/nektar
)

cat > "${OUT_DIR}/rootfs/init" <<'EOF'
#!/bin/nektar
EOF
# Minimal static PID-1 wrapper is unnecessary when kernel boots `/bin/nektar serve` directly;
# override CMDLINE rdinit=/bin/nektar for pure single-binary TCB:
CMDLINE="console=ttyS0 panic=-1 quiet rdinit=/bin/nektar"
rm -f "${OUT_DIR}/rootfs/init"

chmod 0755 "${OUT_DIR}/rootfs/bin/nektar"
find "${OUT_DIR}/rootfs" -exec touch -h -d "@${SOURCE_DATE_EPOCH}" {} +

echo "[2/4] Packing deterministic cpio initramfs..."
(
  cd "${OUT_DIR}/rootfs"
  find . -print0 | LC_ALL=C sort -z | cpio --null -o -H newc --reproducible > "${OUT_DIR}/initramfs.cpio" 2>/dev/null
)
gzip -n -9 -f "${OUT_DIR}/initramfs.cpio"

BIN_SHA256="$(sha256sum "${OUT_DIR}/rootfs/bin/nektar" | awk '{print $1}')"
INITRD_SHA256="$(sha256sum "${OUT_DIR}/initramfs.cpio.gz" | awk '{print $1}')"

echo "[3/4] Binary SHA-256:    ${BIN_SHA256}"
echo "      Initramfs SHA-256: ${INITRD_SHA256}"

echo "[4/4] Computing AMD SEV-SNP SHA-384 Launch Measurement..."
if command -v sev-snp-measure >/dev/null 2>&1 && [[ -f "${OVMF_PATH}" && -f "${KERNEL_PATH}" ]]; then
  MEASUREMENT_HEX="$(sev-snp-measure \
    --mode snp \
    --vcpus="${VCPUS}" \
    --vcpu-type="${VCPU_TYPE}" \
    --ovmf="${OVMF_PATH}" \
    --kernel="${KERNEL_PATH}" \
    --initrd="${OUT_DIR}/initramfs.cpio.gz" \
    --append="${CMDLINE}" \
    --output-format=hex)"
  cat > "${OUT_DIR}/measurement.json" <<EOF
{
  "scheme": "amd-sev-snp-v1",
  "vcpus": ${VCPUS},
  "vcpuType": "${VCPU_TYPE}",
  "nektarBinarySha256": "${BIN_SHA256}",
  "initramfsSha256": "${INITRD_SHA256}",
  "measurementHex": "${MEASUREMENT_HEX}"
}
EOF
  echo "      SEV-SNP Measurement (96-hex SHA-384): ${MEASUREMENT_HEX}"
  echo "      Saved -> ${OUT_DIR}/measurement.json"
else
  echo "      NOTE: Install 'sev-snp-measure' (pip install sev-snp-measure) and set OVMF_PATH + KERNEL_PATH"
  echo "      to compute the hardware launch digest for '${OUT_DIR}/initramfs.cpio.gz'."
fi
