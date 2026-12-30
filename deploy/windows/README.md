# Stasis Server on Windows 11 + WSL2 (LAN testing)

Goal: run `stasisd` + Redroid on a Windows 11 PC with an 8-core CPU, 32 GB RAM
and a discrete GPU, reachable from the iPad on the same LAN at
`https://<WINDOWS_LAN_IP>:8443` + UDP 40000.

> Important:
> - Redroid **does not run on the standard WSL2 kernel**: a WSL2 kernel
>   rebuilt with BinderFS/ASHMEM and Docker networking is required.
> - Use **native Docker Engine inside Ubuntu WSL2**. Docker Desktop uses its
>   own WSL distro/kernel and will not see this kernel's BinderFS.
> - The GPU **is not exposed to Redroid/WSL2 as `/dev/dri`**; Redroid's encoder
>   remains software (`OMX.redroid.h264.encoder`). Performance comes from the
>   CPU (6 vCPU for the Instance) and the lightweight profile.
> - AOSP Instance: **does not include GApps**. Aurora Store is installed as a
>   normal APK (see below).

## 0. File overview

- `build-wsl-binderfs-kernel.sh`: builds the x86_64 WSL2 kernel with BinderFS
  and networking for Docker. Run inside Ubuntu WSL2.
- `redroid-binderfs.service`: systemd unit that mounts `/dev/binderfs` before
  Docker.
- `wslconfig.template`: template for `%USERPROFILE%\.wslconfig` with a custom
  kernel and `networkingMode=mirrored`.
- `config.lan.windows.example.yaml`: Stasis config with 6 vCPU / 6 GB for
  Redroid and DEBUG logs.
- `Set-StasisFirewall.ps1`: creates Windows Firewall rules for TCP 8443 and
  UDP 40000.
- `verify-wsl-redroid.sh`: quick preflight (binderfs, Docker, ports).

## 1. Windows/WSL2 base

In an **Administrator** PowerShell:

```powershell
wsl --install -d Ubuntu-24.04
wsl --set-default Ubuntu-24.04
wsl --update
```

Reboot Windows if prompted. Open Ubuntu (the first run creates the
user/password) and enable systemd:

```bash
printf '\n[boot]\nsystemd=true\n' | sudo tee -a /etc/wsl.conf
sudo apt-get update
sudo apt-get install -y docker.io docker-compose-plugin \
  git build-essential flex bison bc libssl-dev libelf-dev dwarves \
  ca-certificates curl rsync iproute2
sudo systemctl enable --now docker
sudo usermod -aG docker "$USER"
```

Log out of Ubuntu and restart WSL from PowerShell:

```powershell
wsl --shutdown
wsl -d Ubuntu-24.04
docker info
```

If `docker info` fails due to permissions, close and reopen the WSL terminal
to refresh the `docker` group.

## 2. Copy the project to WSL ext4 (not `/mnt/c`)

The kernel and Docker are much slower on NTFS `/mnt/c`. Copy the repo to
`/opt/stasis-server` inside WSL:

```bash
sudo mkdir -p /opt/stasis-server
# Assuming the repo is at C:\path\to\stasis-server (adjust the path):
sudo rsync -a --exclude '.git' /mnt/c/path/to/stasis-server/ /opt/stasis-server/
sudo chown -R "$USER:$USER" /opt/stasis-server
cd /opt/stasis-server
```

## 3. WSL2 kernel with BinderFS

Inside Ubuntu WSL2:

```bash
cd /opt/stasis-server
bash deploy/windows/build-wsl-binderfs-kernel.sh
```

The script clones `microsoft/WSL2-Linux-Kernel` (default branch
`linux-msft-wsl-6.18.y`, aligned with WSL 3; can be changed with
`WSL_BRANCH=...`), enables Redroid/Docker configs and leaves the kernel at:

```text
C:\wsl-kernel\bzImage-redroid-binderfs
```

Edit `%USERPROFILE%\.wslconfig` on Windows with a variant of
`deploy/windows/wslconfig.template`:

```ini
[general]
instanceIdleTimeout=-1

[wsl2]
kernel=C:\\wsl-kernel\\bzImage-redroid-binderfs
memory=16GB
processors=8
nestedVirtualization=true
networkingMode=mirrored
vmIdleTimeout=-1
```

> `instanceIdleTimeout=-1` is critical on WSL 3: with the default (~15 s) the
> distro shuts down from inactivity and Docker/Redroid/stasisd die between
> commands. `vmIdleTimeout=-1` keeps the WSL VM alive even with no sessions.

> `networkingMode=mirrored` requires a recent Windows 11 + WSL 2.0+ and is the
> clean way for the iPad to reach UDP 40000 on the Windows LAN IP. Without
> mirrored, UDP forwarding is problematic (`netsh portproxy` only does TCP).
> `localhostForwarding=true` does not apply in mirrored mode (WSL ignores it).

Restart WSL from PowerShell:

```powershell
wsl --shutdown
wsl -d Ubuntu-24.04 -- uname -a
wsl -d Ubuntu-24.04 -- bash -lc "grep -w binder /proc/filesystems"
```

`nodev binder` must appear. Then mount BinderFS automatically:

```bash
sudo install -m 0644 /opt/stasis-server/deploy/windows/redroid-binderfs.service \
  /etc/systemd/system/redroid-binderfs.service
sudo systemctl daemon-reload
sudo systemctl enable --now redroid-binderfs.service
mount | grep binder
```

Expected output: `binder on /dev/binderfs type binder ... max=1048576`.

If Docker does not bring up the container network in WSL, try legacy iptables:

```bash
sudo update-alternatives --set iptables /usr/sbin/iptables-legacy
sudo update-alternatives --set ip6tables /usr/sbin/ip6tables-legacy
sudo systemctl restart docker
```

## 4. Start Stasis Server

```bash
cd /opt/stasis-server/deploy
cp windows/config.lan.windows.example.yaml config.yaml
# Optional: to pin the lighter Free profile, edit capture.profiles.phone_free.
docker compose up -d --build
```

Wait for first boot (pulls `redroid/redroid:14.0.0-latest`). Check logs:

```bash
docker compose logs -f stasisd
```

Note from the log:
- `tls_fingerprint=...`
- token: `docker exec stasisd cat /var/lib/stasis/token` (or it appears once
  at creation in the log)

Verify health:

```bash
curl -k https://127.0.0.1:8443/healthz
```

## 5. Expose to the LAN on Windows

In an **Administrator** PowerShell (from the repo's `deploy/windows` folder):

```powershell
powershell -ExecutionPolicy Bypass -File .\Set-StasisFirewall.ps1
ipconfig
```

Use the IPv4 address of the Windows LAN interface (for example `192.0.2.50`).
From the iPad (on the same network):

```text
https://192.0.2.50:8443/healthz
```

It must respond `{"status":"ok"}` (the iOS app knows the self-signed
certificate pinning).

If `networkingMode=mirrored` is not available in your Windows/WSL build,
update WSL (`wsl --update`) or use a Linux machine/VM for UDP; WSL NAT is not
recommended for UDP 40000.

## 6. Pair the iPad (LAN)

**Fast way (QR)** from the Mac on the same LAN:

```bash
cd /path/to/stasis-ios
TOKEN='<Server token>'
PIN='<tls_fingerprint from the log>'
Tools/stasis-cli/.build/debug/stasis-cli \
  --base-url "https://192.0.2.50:8443" \
  --token "$TOKEN" --pin "$PIN" pair
```

A QR image opens; on the iPad: **Stasis → Scan QR** (single-use, 5 min).
Manual alternative: **Configure manually** with URL
`https://192.0.2.50:8443`, token and fingerprint from the log.

## 7. Aurora Store and apps installed from stores

The Instance does not ship GApps. To install **Aurora Store** (Play Store
client without GMS) in the new Instance:

```bash
curl -4 -fsSL -o /tmp/aurora-store.apk \
  https://f-droid.org/repo/com.aurora.store_76.apk
cd /path/to/stasis-ios
Tools/stasis-cli/.build/debug/stasis-cli \
  --base-url "https://192.0.2.50:8443" \
  --token "$TOKEN" --pin "$PIN" upload /tmp/aurora-store.apk
```

The Server now syncs third-party packages installed in Android when listing
Apps (`pm list packages -3`, `pm path` + `adb pull` + `aapt2`), so anything
installed from **Aurora Store or F-Droid** appears automatically when returning
to the Apps list (it may take a few seconds the first time if icon/label must
be extracted from a large APK).

## 8. Check performance on the PC

- In the app: **Apps → … → Enable debug mode** and in a session the bug button
  (HUD with fps, loss, decode, RTT, input/render queues, audio).
- **Apps → … → Server Logs** to see the backend without SSH; or from the Mac:
  ```bash
  Tools/stasis-cli/.build/debug/stasis-cli \
    --base-url "https://192.0.2.50:8443" --token "$TOKEN" --pin "$PIN" \
    logs --limit 200
  ```
- Recommended to install **Metronome** (`com.bobek.metronome`, from F-Droid) and
  a video/animated app to measure real fps; the logs show
  `session: capture media rate` and `udpserver: client stats`.
- Quick performance adjustments: lower `capture.profiles.phone_free` to
  480×1066/30/1500 kbps or 540×1200/30/2000 kbps; raise `instance.cpus` (max
  ~6 on this CPU) and `instance.memory` (4–6g); keep `logging.level: debug`
  only during testing.

## 9. Troubleshooting

- `mount: unknown filesystem type 'binder'` or `grep binder` empty: you are on
  the standard WSL kernel; check the path in `.wslconfig`, run
  `wsl --shutdown` and make sure `C:\wsl-kernel\bzImage-redroid-binderfs`
  exists.
- `redroid` restarts/crashes: verify `/dev/binderfs` is mounted **before**
  Docker (`systemctl status redroid-binderfs.service`), `--privileged` (created
  by `stasisd`) and that Docker is WSL's native Engine, not Docker Desktop.
- On WSL2 6.18, `adb start-server` can hang while daemonizing
  (`fork-server`). The Server image starts `adb nodaemon server` in
  `deploy/entrypoint.sh` before `stasisd`; if you change the Dockerfile, rebuild
  with `docker compose up -d --build`. With `ip6tables: false` in
  `/etc/docker/daemon.json`, IPv6 warnings are avoided if IPv6 is not used on
  the LAN.
- The iPad does not connect: `curl -k https://<LAN_IP>:8443/healthz` from
  another machine on the LAN, check the firewall and that WSL uses
  `networkingMode=mirrored`; UDP 40000 is not forwarded with `netsh portproxy`.
- Odd Docker networking: legacy iptables (see step 3) or check that the kernel
  has `CONFIG_NETFILTER`, `CONFIG_IP_NF_IPTABLES`, `CONFIG_BRIDGE`.
- `adb` does not see the Instance: `docker ps`, `docker exec stasisd adb devices`,
  `stasisd` logs; do not connect Windows ADB to container port 5555 if
  `stasisd` already manages it; the Server does it via internal IP.
- After rebooting Windows: `systemctl status docker redroid-binderfs`; data
  and token/TLS remain in `/var/lib/stasis` if you do not delete the
  volume/path.
