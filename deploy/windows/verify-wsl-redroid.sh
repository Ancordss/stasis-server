#!/usr/bin/env bash
# Preflight check inside Ubuntu WSL2 before starting Stasis/Redroid.
set -u

ok() { printf 'OK   %s\n' "$1"; }
bad() { printf 'FAIL %s\n' "$1"; }

if grep -qw binder /proc/filesystems; then
  ok "kernel exposes binderfs"
else
  bad "kernel without binderfs: missing custom WSL kernel and WSL restart"
fi

if mountpoint -q /dev/binderfs 2>/dev/null && [ -e /dev/binderfs/binder ]; then
  ok "/dev/binderfs mounted"
else
  bad "/dev/binderfs not mounted: sudo systemctl start redroid-binderfs.service"
fi

if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
  ok "Docker Engine responds"
else
  bad "Docker does not respond: sudo systemctl enable --now docker (or add user to docker group)"
fi

if ss -ltn 2>/dev/null | grep -q ':8443 '; then
  ok "TCP 8443 listening"
else
  echo "INFO TCP 8443 not listening yet (normal before docker compose up)."
fi

echo "--- WSL IPs ---"
ip -4 addr show scope global 2>/dev/null | grep -E 'inet ' || true
