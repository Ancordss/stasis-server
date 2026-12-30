#!/bin/sh
set -eu

# Starting the adb daemon in the detached foreground avoids the fork-server
# hang observed on WSL2 6.18 kernels; the Server's adb clients
# (WaitBoot, installation, capture) connect to the 127.0.0.1:5037 listener.
if command -v adb >/dev/null 2>&1; then
  adb nodaemon server >/tmp/adb-server.log 2>&1 &
fi

exec /usr/local/bin/stasisd --config /etc/stasis/config.yaml
