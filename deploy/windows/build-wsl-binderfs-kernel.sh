#!/usr/bin/env bash
# Build an x86_64 WSL2 kernel with BinderFS/ASHMEM and networking for Docker/Redroid.
# Run inside Ubuntu WSL2 (ext4 filesystem, NOT on /mnt/c).
set -Eeuo pipefail

BUILD_ROOT=${BUILD_ROOT:-"$HOME/wsl-redroid-kernel"}
JOBS=${JOBS:-"$(nproc)"}
WSL_BRANCH=${WSL_BRANCH:-linux-msft-wsl-6.18.y}
OUT_WIN=${OUT_WIN:-/mnt/c/wsl-kernel/bzImage-redroid-binderfs}

mkdir -p "$BUILD_ROOT"
SOURCE_DIR="$BUILD_ROOT/WSL2-Linux-Kernel"

if [ ! -d "$SOURCE_DIR/.git" ]; then
  git clone --depth 1 --branch "$WSL_BRANCH" \
    https://github.com/microsoft/WSL2-Linux-Kernel.git "$SOURCE_DIR"
fi
cd "$SOURCE_DIR"

# Start from the official WSL config and enable what Redroid/Docker need.
cp Microsoft/config-wsl .config
scripts/config --file .config \
  --enable ANDROID \
  --enable ANDROID_BINDER_IPC \
  --enable ANDROID_BINDERFS \
  --set-str ANDROID_BINDER_DEVICES "binder,hwbinder,vndbinder" \
  --enable DMABUF_HEAPS \
  --enable DMABUF_HEAPS_SYSTEM \
  --enable OVERLAY_FS \
  --enable PSI \
  --enable MEMCG \
  --enable CGROUPS \
  --enable IPV6 \
  --enable IPV6_ROUTER_PREF \
  --enable IPV6_ROUTE_INFO \
  --enable IPV6_MULTIPLE_TABLES \
  --enable IPV6_SUBTREES \
  --enable BRIDGE \
  --enable BRIDGE_NETFILTER \
  --enable VETH \
  --enable NETFILTER \
  --enable NETFILTER_ADVANCED \
  --enable NETFILTER_XTABLES \
  --enable NETFILTER_XT_MATCH_ADDRTYPE \
  --enable NETFILTER_XT_MATCH_COMMENT \
  --enable NETFILTER_XT_MATCH_CONNTRACK \
  --enable NF_CONNTRACK \
  --enable NF_NAT \
  --enable NFT_COMPAT \
  --enable IP_NF_IPTABLES \
  --enable IP_NF_IPTABLES_LEGACY \
  --enable IP_NF_FILTER \
  --enable IP_NF_NAT \
  --enable IP_NF_TARGET_MASQUERADE \
  --enable IP_NF_MANGLE \
  --enable IP_NF_RAW

# Optional depending on source kernel version.
if grep -q '^config ASHMEM' drivers/staging/android/Kconfig 2>/dev/null; then
  scripts/config --file .config --enable ASHMEM
fi
if grep -q '^config STAGING' drivers/staging/Kconfig 2>/dev/null; then
  scripts/config --file .config --enable STAGING
fi

make -j"$JOBS" KCONFIG_CONFIG=.config olddefconfig
echo "--- kernel config redroid ---"
grep -E 'CONFIG_ANDROID_BINDER|CONFIG_ANDROID_BINDERFS|CONFIG_ANDROID_BINDER_DEVICES|CONFIG_DMABUF_HEAPS|CONFIG_OVERLAY_FS|CONFIG_BRIDGE=|CONFIG_NETFILTER=' .config || true

make -j"$JOBS" KCONFIG_CONFIG=.config LOCALVERSION=-redroid-binderfs
KERNEL_IMAGE="arch/x86/boot/bzImage"
if [ ! -f "$KERNEL_IMAGE" ]; then
  echo "Could not find $KERNEL_IMAGE" >&2
  exit 1
fi

mkdir -p "$(dirname "$OUT_WIN")"
cp "$KERNEL_IMAGE" "$OUT_WIN"
KERNEL_RELEASE=$(make -s KCONFIG_CONFIG=.config kernelrelease LOCALVERSION=-redroid-binderfs)
echo "WSL_KERNEL_READY=$OUT_WIN"
echo "KERNEL_RELEASE=$KERNEL_RELEASE"
echo "Windows path: C:\\wsl-kernel\\$(basename "$OUT_WIN")"
echo "Next: put kernel=C:\\\\wsl-kernel\\\\$(basename "$OUT_WIN") in %USERPROFILE%\\.wslconfig and run 'wsl --shutdown'."
