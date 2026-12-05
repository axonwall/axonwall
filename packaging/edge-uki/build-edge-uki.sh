#!/usr/bin/env bash
# ==============================================================================
# Axonwall Super-Slim Edge NGFW — Hardware-SKU Kernel & EFI UKI Builder
# Produces:
#   1. Zero-Shell Static Go PID 1 Initramfs (axonwall-edge-<sku>-initramfs.cpio.gz)
#   2. Merged Monolithic Kernel Config (axonwall-edge-<sku>.kernel.config)
#   3. Single-File UEFI Unified Kernel Image (axonwall-edge-<sku>.efi / BOOTX64.EFI)
# ==============================================================================
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
PROFILES_DIR="${SCRIPT_DIR}/profiles"
OUTPUT_DIR="${SCRIPT_DIR}/output"

SKU="sku-vm-virtio"
MODE="initramfs-only"
KERNEL_VERSION="6.12.15"
# Pinned upstream kernel.org tarball SHA-256 for Linux 6.12.15 LTS
KERNEL_SHA256="5ff5bd84ea0e22c53437302db5d394d0a92d8b8b1a88ce20d1098298e9f7630a"
EXTRA_CMDLINE=""
HUB_URL="wss://axonwall.local:2966/ws/satellite"
KEXEC_SIGN_CERT="${AXONWALL_UKI_SIGN_CERT:-}"
KEXEC_SIGN_KEY="${AXONWALL_UKI_SIGN_KEY:-}"
RELEASE_PUBKEY="${AXONWALL_RELEASE_PUBKEY:-}"
RELEASE_PUBKEY_EXPLICIT=0

usage() {
  cat <<EOF
Usage: $(basename "$0") [options]

Options:
  --sku <profile>         Hardware SKU profile name (default: sku-vm-virtio)
                          Available SKUs:
                            - sku-vm-virtio (default — KVM/QEMU/Proxmox/Cloud VirtIO)
                            - sku-x86-intel-n100-i226
                            - sku-x86-enterprise-10g-25g
                            - sku-arm64-router
  --mode <mode>           Build mode: 'initramfs-only' (fast) or 'full-uki' (compiles kernel)
  --hub <wss-url>         Default Axonwall Core Hub WebSocket URL
  --cmdline <args>        Additional kernel command-line arguments baked into UKI
  --kexec-sign-cert <pem> X.509 PEM cert embedded in CONFIG_SYSTEM_TRUSTED_KEYS for signed kexec_file_load
  --kexec-sign-key <key>  Private key PEM paired with --kexec-sign-cert to PE-sign full-uki with sbsign
  --release-pubkey <pem>  Release signing public key PEM packaged at /etc/axonwall/certs/release-signing.pub
  --list-skus             List available hardware manufacturing SKU profiles
  -h, --help              Show this help message
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --sku)
      SKU="${2:-}"
      shift 2
      ;;
    --mode)
      MODE="${2:-initramfs-only}"
      shift 2
      ;;
    --hub)
      HUB_URL="${2:-}"
      shift 2
      ;;
    --cmdline)
      EXTRA_CMDLINE="${2:-}"
      shift 2
      ;;
    --kexec-sign-cert)
      KEXEC_SIGN_CERT="${2:-}"
      shift 2
      ;;
    --kexec-sign-key)
      KEXEC_SIGN_KEY="${2:-}"
      shift 2
      ;;
    --release-pubkey)
      RELEASE_PUBKEY="${2:-}"
      RELEASE_PUBKEY_EXPLICIT=1
      shift 2
      ;;
    --list-skus)
      for f in "${PROFILES_DIR}"/sku-*.config; do
        basename "${f}" .config
      done
      exit 0
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "[!] Unknown option: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

BASE_CONFIG="${PROFILES_DIR}/base-hardened-ngfw.config"
SKU_CONFIG="${PROFILES_DIR}/${SKU}.config"

if [[ ! -f "${BASE_CONFIG}" ]]; then
  echo "[!] ERROR: Missing base kernel config: ${BASE_CONFIG}" >&2
  exit 1
fi
if [[ ! -f "${SKU_CONFIG}" ]]; then
  echo "[!] ERROR: Unknown hardware SKU profile '${SKU}' (expected ${SKU_CONFIG})" >&2
  exit 1
fi

# Extract compiler target metadata from SKU profile header
SKU_ARCH="$(sed -n 's/^# AXONWALL_SKU_ARCH=//p' "${SKU_CONFIG}" | head -n 1 | tr -d '[:space:]')"
SKU_GOAMD64="$(sed -n 's/^# AXONWALL_GOAMD64=//p' "${SKU_CONFIG}" | head -n 1 | tr -d '[:space:]')"
SKU_KCFLAGS="$(sed -n 's/^# AXONWALL_KCFLAGS=//p' "${SKU_CONFIG}" | head -n 1)"
SKU_ARCH="${SKU_ARCH:-amd64}"

# D-M10: the kernel build is arch-aware. SKU_ARCH=amd64 builds a native
# x86_64 kernel (bzImage); SKU_ARCH=arm64 cross-compiles with
# aarch64-linux-gnu- (Image). Before this, every full-uki build ran
# host-arch make, required the x86 CONFIG_64BIT symbol, and copied
# arch/x86/boot/bzImage — so the arm64 SKU could never build (the x86
# compiler rejects its -mcpu=cortex-a73 KCFLAGS outright).
case "${SKU_ARCH}" in
  amd64)
    KERNEL_ARCH="x86_64"
    CROSS_COMPILE=""
    KERNEL_IMAGE="bzImage"
    KERNEL_IMAGE_PATH="arch/x86/boot/bzImage"
    ;;
  arm64)
    KERNEL_ARCH="arm64"
    CROSS_COMPILE="aarch64-linux-gnu-"
    KERNEL_IMAGE="Image"
    KERNEL_IMAGE_PATH="arch/arm64/boot/Image"
    ;;
  *)
    echo "[!] ERROR: Unsupported SKU arch '${SKU_ARCH}' (expected amd64 or arm64)" >&2
    exit 1
    ;;
esac

mkdir -p "${OUTPUT_DIR}"
WORK_DIR="$(mktemp -d /tmp/axonwall-edge-uki.XXXXXX)"
trap 'rm -rf "${WORK_DIR}"' EXIT

echo "================================================================================"
echo "=== Axonwall Super-Slim Edge NGFW Builder                                    ==="
echo "=== Hardware SKU : ${SKU} (arch=${SKU_ARCH}, GOAMD64=${SKU_GOAMD64:-default})"
echo "=== Build Mode   : ${MODE}"
echo "================================================================================"

# 1. Compile static Go PID 1 binary (CGO_ENABLED=0)
INITRAMFS_ROOT="${WORK_DIR}/initramfs"
mkdir -p \
  "${INITRAMFS_ROOT}/dev" \
  "${INITRAMFS_ROOT}/proc" \
  "${INITRAMFS_ROOT}/sys" \
  "${INITRAMFS_ROOT}/run" \
  "${INITRAMFS_ROOT}/tmp" \
  "${INITRAMFS_ROOT}/sbin" \
  "${INITRAMFS_ROOT}/etc/axonwall/certs" \
  "${INITRAMFS_ROOT}/etc/ssl/certs" \
  "${INITRAMFS_ROOT}/etc/wireguard"

VERSION="$(cat "${REPO_ROOT}/VERSION" 2>/dev/null | tr -d '[:space:]' || true)"
if [ -z "$VERSION" ]; then
  VERSION="$(grep -m1 '"version"' "${REPO_ROOT}/package.json" 2>/dev/null | sed -E 's/.*"version": *"([^"]+)".*/\1/' || true)"
fi
if [ -z "$VERSION" ]; then
  echo "[-] ERROR: cannot determine release version (VERSION file and package.json both missing or unreadable); refusing to stamp a hardcoded fallback version." >&2
  exit 1
fi
echo "[+] Compiling static Go PID 1 binary (/init) for ${SKU}..."
(
  cd "${REPO_ROOT}/apps/axonwall-satellite"
  if [[ -n "${SKU_GOAMD64}" ]]; then
    CGO_ENABLED=0 GOOS=linux GOARCH="${SKU_ARCH}" GOAMD64="${SKU_GOAMD64}" \
      go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" \
      -o "${INITRAMFS_ROOT}/init" main.go
  else
    CGO_ENABLED=0 GOOS=linux GOARCH="${SKU_ARCH}" \
      go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" \
      -o "${INITRAMFS_ROOT}/init" main.go
  fi
)
chmod 0755 "${INITRAMFS_ROOT}/init"

# 2. Populate minimal certificates & fail-closed baseline nftables ruleset
if [[ -f /etc/ssl/certs/ca-certificates.crt ]]; then
  cp /etc/ssl/certs/ca-certificates.crt "${INITRAMFS_ROOT}/etc/ssl/certs/ca-certificates.crt"
fi
DEFAULT_RELEASE_PUBKEY="${REPO_ROOT}/packaging/iso/config/includes.chroot/etc/axonwall/release-signing.pub"
if [[ "${RELEASE_PUBKEY_EXPLICIT}" -eq 1 || -n "${RELEASE_PUBKEY}" ]]; then
  if [[ ! -s "${RELEASE_PUBKEY}" ]]; then
    echo "[!] ERROR: Missing or empty release signing public key: ${RELEASE_PUBKEY}" >&2
    exit 1
  fi
  cp "${RELEASE_PUBKEY}" "${INITRAMFS_ROOT}/etc/axonwall/certs/release-signing.pub"
  chmod 0644 "${INITRAMFS_ROOT}/etc/axonwall/certs/release-signing.pub"
elif [[ -s "${DEFAULT_RELEASE_PUBKEY}" ]]; then
  cp "${DEFAULT_RELEASE_PUBKEY}" "${INITRAMFS_ROOT}/etc/axonwall/certs/release-signing.pub"
  chmod 0644 "${INITRAMFS_ROOT}/etc/axonwall/certs/release-signing.pub"
else
  echo "[!] WARNING: release-signing.pub not found at ${DEFAULT_RELEASE_PUBKEY}; edge UKI initramfs will omit /etc/axonwall/certs/release-signing.pub" >&2
fi
if [[ -f "${REPO_ROOT}/packaging/debian/lockdown.nft" ]]; then
  cp "${REPO_ROOT}/packaging/debian/lockdown.nft" "${INITRAMFS_ROOT}/etc/nftables.conf"
fi

cat <<EOF > "${INITRAMFS_ROOT}/etc/axonwall/sku-profile"
SKU=${SKU}
ARCH=${SKU_ARCH}
GOAMD64=${SKU_GOAMD64:-baseline}
VERSION=${VERSION}
EOF

# Verify that NO shell (/bin/sh, /bin/bash, busybox) exists inside the initramfs
if [[ -e "${INITRAMFS_ROOT}/bin/sh" || -e "${INITRAMFS_ROOT}/bin/bash" || -e "${INITRAMFS_ROOT}/bin/busybox" ]]; then
  echo "[!] SECURITY VIOLATION: Shell binary detected inside Super-Slim Edge NGFW initramfs!" >&2
  exit 1
fi

# 3. Pack initramfs cpio.gz archive with root:root ownership and essential /dev nodes
INITRAMFS_OUT="${OUTPUT_DIR}/axonwall-edge-${SKU}-initramfs.cpio.gz"
echo "[+] Packing zero-shell initramfs archive: ${INITRAMFS_OUT}..."
(
  cd "${INITRAMFS_ROOT}"
  {
    python3 - << 'PY'
def cpio_entry(name: str, mode: int, rdev_maj: int = 0, rdev_min: int = 0) -> bytes:
    nb = name.encode("ascii") + b"\x00"
    nlink = 2 if (mode & 0o170000) == 0o040000 else 1
    hdr = (
        f"070701"
        f"{0:08x}{mode:08x}{0:08x}{0:08x}"
        f"{nlink:08x}{0:08x}{0:08x}"
        f"{0:08x}{0:08x}{rdev_maj:08x}{rdev_min:08x}"
        f"{len(nb):08x}{0:08x}"
    ).encode("ascii")
    rec = hdr + nb
    if len(rec) % 4:
        rec += b"\x00" * (4 - len(rec) % 4)
    return rec

import sys
sys.stdout.buffer.write(b"".join([
    cpio_entry("dev", 0o040755),
    cpio_entry("dev/console", 0o020600, 5, 1),
    cpio_entry("dev/null", 0o020666, 1, 3),
    cpio_entry("TRAILER!!!", 0, 0, 0),
]))
PY
    find . -print0 | cpio --null -o --format=newc --owner=0:0 2>/dev/null
  } | gzip -9 > "${INITRAMFS_OUT}"
)

# 4. Generate merged monolithic kernel configuration
MERGED_KCONFIG="${OUTPUT_DIR}/axonwall-edge-${SKU}.kernel.config"
DEFAULT_CMDLINE="quiet lsm=lockdown,yama,integrity,bpf console=ttyS0,9600 console=tty0 axonwall.sku=${SKU} axonwall.hub=${HUB_URL} ${EXTRA_CMDLINE}"
cat "${BASE_CONFIG}" "${SKU_CONFIG}" > "${MERGED_KCONFIG}"
cat <<EOF >> "${MERGED_KCONFIG}"

# Baked-in UKI Initramfs & Command Line
CONFIG_BLK_DEV_INITRD=y
CONFIG_INITRAMFS_SOURCE="${INITRAMFS_OUT}"
CONFIG_INITRAMFS_ROOT_UID=0
CONFIG_INITRAMFS_ROOT_GID=0
CONFIG_RD_GZIP=y
CONFIG_INITRAMFS_COMPRESSION_GZIP=y
CONFIG_CMDLINE_BOOL=y
CONFIG_CMDLINE="${DEFAULT_CMDLINE}"
EOF

if [[ -n "${KEXEC_SIGN_CERT}" ]]; then
  if [[ ! -f "${KEXEC_SIGN_CERT}" ]]; then
    echo "[!] ERROR: Missing kexec signing certificate: ${KEXEC_SIGN_CERT}" >&2
    exit 1
  fi
  KEXEC_SIGN_CERT="$(readlink -f "${KEXEC_SIGN_CERT}")"
  echo "CONFIG_SYSTEM_TRUSTED_KEYS=\"${KEXEC_SIGN_CERT}\"" >> "${MERGED_KCONFIG}"
fi

echo "[✓] Generated merged monolithic kernel config: ${MERGED_KCONFIG}"
(cd "${OUTPUT_DIR}" && sha256sum "$(basename "${INITRAMFS_OUT}")" > "$(basename "${INITRAMFS_OUT}").sha256")

# Verify critical security invariants in merged config
if ! grep -q "^CONFIG_MODULES=n$" "${MERGED_KCONFIG}"; then
  echo "[!] SECURITY VIOLATION: CONFIG_MODULES=n missing from merged kernel config!" >&2
  exit 1
fi
if ! grep -q "^CONFIG_EFI_STUB=y$" "${MERGED_KCONFIG}"; then
  echo "[!] ERROR: CONFIG_EFI_STUB=y missing from merged kernel config!" >&2
  exit 1
fi
if ! grep -q "^CONFIG_KEXEC_FILE=y$" "${MERGED_KCONFIG}"; then
  echo "[!] ERROR: CONFIG_KEXEC_FILE=y missing from merged kernel config!" >&2
  exit 1
fi
if grep -q "^CONFIG_KEXEC=y$" "${MERGED_KCONFIG}"; then
  echo "[!] SECURITY VIOLATION: Legacy unsigned CONFIG_KEXEC=y must never be enabled!" >&2
  exit 1
fi

# 5. Optional Full Linux Kernel + Single-File EFI UKI compilation
if [[ "${MODE}" == "full-uki" ]]; then
  if [[ ( -n "${KEXEC_SIGN_CERT}" && -z "${KEXEC_SIGN_KEY}" ) || ( -z "${KEXEC_SIGN_CERT}" && -n "${KEXEC_SIGN_KEY}" ) ]]; then
    echo "[!] ERROR: In full-uki mode, --kexec-sign-cert and --kexec-sign-key must be supplied together." >&2
    exit 1
  fi
  if [[ -n "${KEXEC_SIGN_KEY}" ]]; then
    if [[ ! -f "${KEXEC_SIGN_KEY}" ]]; then
      echo "[!] ERROR: Missing kexec signing key: ${KEXEC_SIGN_KEY}" >&2
      exit 1
    fi
    if ! command -v sbsign >/dev/null 2>&1; then
      echo "[!] ERROR: sbsign is required to sign axonwall-edge-${SKU}.efi when --kexec-sign-key is set!" >&2
      exit 1
    fi
  fi
  # D-M10: fail fast when the cross toolchain is absent, before spending
  # time downloading the kernel tarball.
  if [[ -n "${CROSS_COMPILE}" ]] && ! command -v "${CROSS_COMPILE}gcc" >/dev/null 2>&1; then
    echo "[!] ERROR: SKU '${SKU}' needs the ${CROSS_COMPILE} cross toolchain (${CROSS_COMPILE}gcc not found in PATH). On Debian: apt install gcc-aarch64-linux-gnu." >&2
    exit 1
  fi
  CACHE_DIR="${SCRIPT_DIR}/.cache"
  mkdir -p "${CACHE_DIR}"
  TARBALL="${CACHE_DIR}/linux-${KERNEL_VERSION}.tar.xz"
  if [[ ! -f "${TARBALL}" ]]; then
    echo "[+] Downloading Linux ${KERNEL_VERSION} LTS source for full UKI compilation..."
    curl -fsSL -o "${TARBALL}" "https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-${KERNEL_VERSION}.tar.xz"
  fi
  echo "${KERNEL_SHA256}  ${TARBALL}" | sha256sum -c -
  echo "[+] Extracting Linux ${KERNEL_VERSION} source tree..."
  tar -xf "${TARBALL}" -C "${WORK_DIR}"
  KSRC="${WORK_DIR}/linux-${KERNEL_VERSION}"

  echo "[+] Configuring minimalist monolithic kernel for ${SKU} (tinyconfig + SKU fragment)..."
  # D-M10: make is always invoked with the target ARCH (and CROSS_COMPILE
  # when cross-building); merge_config.sh picks them up from the
  # environment.
  _kmake=(make -C "${KSRC}" "ARCH=${KERNEL_ARCH}")
  [[ -n "${CROSS_COMPILE}" ]] && _kmake+=("CROSS_COMPILE=${CROSS_COMPILE}")
  "${_kmake[@]}" tinyconfig >/dev/null
  ARCH="${KERNEL_ARCH}" CROSS_COMPILE="${CROSS_COMPILE}" KCONFIG_CONFIG="${KSRC}/.config" "${KSRC}/scripts/kconfig/merge_config.sh" -m "${KSRC}/.config" "${MERGED_KCONFIG}" >/dev/null
  "${_kmake[@]}" olddefconfig >/dev/null

  # D-M10: the 64-bit symbol is arch-specific (CONFIG_64BIT on x86_64,
  # CONFIG_ARM64 on arm64); the rest are arch-neutral.
  _required_syms=(
    CONFIG_EFI_STUB=y
    CONFIG_BLK_DEV_INITRD=y
    CONFIG_NF_TABLES=y
    CONFIG_WIREGUARD=y
    CONFIG_KEXEC_FILE=y
    CONFIG_KEXEC_SIG=y
    CONFIG_KEXEC_SIG_FORCE=y
    CONFIG_SIGNED_PE_FILE_VERIFICATION=y
    CONFIG_SYSTEM_TRUSTED_KEYRING=y
    CONFIG_CRYPTO_SHA256=y
  )
  if [[ "${KERNEL_ARCH}" == "arm64" ]]; then
    _required_syms+=(CONFIG_ARM64=y CONFIG_KEXEC_IMAGE_VERIFY_SIG=y)
  else
    _required_syms+=(CONFIG_64BIT=y CONFIG_KEXEC_BZIMAGE_VERIFY_SIG=y)
  fi
  for sym in "${_required_syms[@]}"; do
    if ! grep -q "^${sym}$" "${KSRC}/.config"; then
      echo "[!] ERROR: Required kernel symbol ${sym} was dropped after olddefconfig!" >&2
      exit 1
    fi
  done
  if [[ -n "${KEXEC_SIGN_CERT}" ]]; then
    if ! grep -qE '^CONFIG_SYSTEM_TRUSTED_KEYS="[^"]+"$' "${KSRC}/.config"; then
      echo "[!] ERROR: Non-empty CONFIG_SYSTEM_TRUSTED_KEYS was dropped after olddefconfig!" >&2
      exit 1
    fi
  fi

  echo "[+] Compiling Single-File EFI UKI (${KERNEL_IMAGE} with embedded PID 1 /init) using $(nproc) cores..."
  "${_kmake[@]}" -j"$(nproc)" KCFLAGS="${SKU_KCFLAGS}" "${KERNEL_IMAGE}"

  UKI_OUT="${OUTPUT_DIR}/axonwall-edge-${SKU}.efi"
  cp "${KSRC}/${KERNEL_IMAGE_PATH}" "${UKI_OUT}"
  if [[ -n "${KEXEC_SIGN_CERT}" && -n "${KEXEC_SIGN_KEY}" ]]; then
    if [[ ! -f "${KEXEC_SIGN_KEY}" ]]; then
      echo "[!] ERROR: Missing kexec signing key: ${KEXEC_SIGN_KEY}" >&2
      exit 1
    fi
    if ! command -v sbsign >/dev/null 2>&1; then
      echo "[!] ERROR: sbsign is required to sign ${UKI_OUT} when --kexec-sign-key is set!" >&2
      exit 1
    fi
    echo "[+] PE-signing UKI with ${KEXEC_SIGN_CERT} for signed kexec_file_load..."
    SIGNED_TMP="${WORK_DIR}/$(basename "${UKI_OUT}").signed"
    sbsign --key "${KEXEC_SIGN_KEY}" --cert "${KEXEC_SIGN_CERT}" --output "${SIGNED_TMP}" "${UKI_OUT}"
    if command -v sbverify >/dev/null 2>&1; then
      sbverify --cert "${KEXEC_SIGN_CERT}" "${SIGNED_TMP}"
    fi
    mv -f "${SIGNED_TMP}" "${UKI_OUT}"
  fi
  (cd "${OUTPUT_DIR}" && sha256sum "$(basename "${UKI_OUT}")" > "$(basename "${UKI_OUT}").sha256")
  (cd "${OUTPUT_DIR}" && sha256sum "$(basename "${INITRAMFS_OUT}")" > "$(basename "${INITRAMFS_OUT}").sha256")
  echo "[✓] Built Single-File UEFI Unified Kernel Image: ${UKI_OUT} ($(du -sh "${UKI_OUT}" | awk '{print $1}'))"
fi

INITRAMFS_SIZE="$(du -sh "${INITRAMFS_OUT}" | awk '{print $1}')"
echo "================================================================================"
echo "[✓] Axonwall Super-Slim Edge NGFW Artifacts Ready:"
echo "    Initramfs : ${INITRAMFS_OUT} (${INITRAMFS_SIZE})"
echo "    Kconfig   : ${MERGED_KCONFIG}"
echo "================================================================================"
