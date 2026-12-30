# Operating `stasisd` — Phase 1 self-hosted

Scope: one Linux Host = one `stasisd`. The Server manages Redroid Instances via the Docker Engine API (ADR-0001), serves the REST/WSS API over HTTPS and media/input over UDP v1. Free is self-hosted with 1 Instance and 1 active App Session; hardware HEVC 1080p60 (Pro) is still subject to a spike; Managed is blocked (ADR-0004).

Contract references: [`architecture.md`](architecture.md), [`protocol/session-states.md`](protocol/session-states.md), [`protocol/udp-v1.md`](protocol/udp-v1.md), [`../api/openapi.yaml`](../api/openapi.yaml).

## 1. Host requirements

| Requirement | Verification / action |
|---|---|
| Linux x86_64 (reference: Ubuntu 24.04 on KVM, 4 vCPU / 8 GB, no GPU) | `redroid/redroid:14.0.0-latest` image architecture is x86_64; ARM64/native bridge is out of scope for Phase 1. |
| Kernel with `binder_linux` | `modprobe binder_linux devices="binder,hwbinder,vndbinder"` and `lsmod \| grep binder_linux`. On Ubuntu generic the module lives in `linux-modules-extra-$(uname -r)`: `sudo apt-get install -y --no-install-recommends linux-modules-extra-$(uname -r)`. |
| `binder_linux` persistence | `/etc/modprobe.d/redroid.conf`: `options binder_linux devices=binder,hwbinder,vndbinder`; `/etc/modules-load.d/redroid.conf`: `binder_linux`. |
| Running kernel vs expected | Compare `uname -r` with the kernel for which you installed `linux-modules-extra`; after an upgrade install the package for the new kernel and reboot into it (otherwise `binder_linux` will not appear). |
| 4 KB pages | `getconf PAGE_SIZE` must return `4096`. |
| `memfd` | Kernel with `CONFIG_MEMFD_CREATE=y` (check `/boot/config-$(uname -r)`). |
| IPv6 | Enabled on the host (`ip -6 addr`); Redroid requirement. |
| Docker Engine and Compose | Docker Engine 28+ and Compose v2 (tested reference: Engine 28.4.0 / Compose 2.39.4). The Server accesses `/var/run/docker.sock`. |
| GPU | **Optional**. Free does not require it: `instance.gpu_mode: guest` uses software video (H.264 720p30). `gpu_mode: host` is experimental; Pro hardware HEVC 1080p60 requires a prior spike and a GPU. |
| Ports | `http.bind` default `0.0.0.0:8443` (8443/tcp) and `udp.bind` default `0.0.0.0:40000` (40000/udp); both configurable. The client uses the same IP/host for HTTPS/WSS and UDP. |
| Firewall / overlay | Open only 8443/tcp and the UDP port to the client; use LAN or Zero-Trust (Tailscale/WireGuard/NetBird). Prefer pinning the LAN/overlay IP in `http.bind`/`udp.bind` instead of `0.0.0.0`. |
| Instance network / ADB | `instance.network` default `stasis-internal`: Docker bridge network created by the Server, with no published ports. ADB (`IP:5555`) is used only from the Server inside that network; **never** publish it on the host or Internet. |

## 2. Installation with `docker compose`

```bash
cp deploy/config.example.yaml deploy/config.yaml
# edit deploy/config.yaml: data_dir, instance.network, http.bind, udp.bind
docker compose -f deploy/docker-compose.yml up -d --build
docker compose -f deploy/docker-compose.yml logs -f stasisd
```

Before starting:

- `data_dir` default `/var/lib/stasis`. It must be an **absolute** path.
- **Mandatory mount with host=container equality:** when creating each Redroid, the Server passes `data_dir` as-is to the host Docker daemon as bind `<data_dir>/instances/<id>/data:/data`. Phase 1 compose mounts `- /var/lib/stasis:/var/lib/stasis`. If you change `data_dir` in `deploy/config.yaml`, also change the compose mount to that same absolute path (e.g. `data_dir: /mnt/stasis` + `- /mnt/stasis:/mnt/stasis`). A host/container mismatch breaks the Redroid `/data` bind.
- `instance.network` default `stasis-internal`; `http.bind` default `0.0.0.0:8443`; `udp.bind` default `0.0.0.0:40000`. `0.0.0.0` is only acceptable on a trusted LAN or with a firewall; on an overlay, pin the proper IP.
- Compose declares the Server with `network_mode: host`, `docker.sock` mounted rw, `deploy/config.yaml` mounted ro at `/etc/stasis/config.yaml`, `restart: unless-stopped` and `stop_grace_period: 30s`. It does not start Redroid as a service: the Server creates Instances via the Docker API.
- On first boot the Redroid image is pulled if not local (`docker pull redroid/redroid:14.0.0-latest` requires network) and the default Instance is provisioned (`instance.auto_provision_default: true`), initially stopped.

Relevant configuration (`deploy/config.yaml`):

| Field | Default | Use |
|---|---|---|
| `data_dir` | `/var/lib/stasis` | Local persistence; same absolute path as the compose mount. |
| `http.bind` | `0.0.0.0:8443` | HTTPS/WSS bind; pin LAN/Tailscale IP + firewall. |
| `udp.bind` | `0.0.0.0:40000` | Single UDP v1 port; `udp.max_datagram_bytes: 1200`. |
| `instance.image` | `redroid/redroid:14.0.0-latest` | Redroid image; pin by digest in production. |
| `instance.memory`, `instance.cpus` | `2g`, `2` | Docker limits for the Instance. |
| `instance.gpu_mode` | `guest` | `guest` software; `host` GPU (spike). |
| `instance.network` | `stasis-internal` | Docker network for Instances; do not publish its ports. |
| `session.grace` | `60s` | Window to resume a suspended session. |
| `session.inactivity_timeout` | `5s` | No UDP packets → `suspended`. |
| `session.max_concurrent` | `1` | Active/preparing/suspended App Sessions per Instance (Free=1). |
| `session.idle_pause_after` | `5m` | No sessions → `docker pause`. |
| `session.idle_stop_after` | `60m` | No sessions → `docker stop` (frees RAM). |
| `uploads.max_bytes` | `4294967296` (4 GiB) | Maximum size per upload request. |
| `uploads.keep_blobs` | `true` | Retain APKs/OBB in `blobs/<sha256>`. |
| `uploads.max_zip_entries` | `20000` | Bundle ZIP entry limit. |
| `uploads.max_zip_uncompressed_bytes` | `8589934592` (8 GiB) | Anti zip-bomb limit. |

Environment variables and flags:

- `STASIS_CONFIG` (default `/etc/stasis/config.yaml`; compose pins it to that path), `STASIS_SCRCPY_SERVER` (default `/usr/local/share/stasis/scrcpy-server`), `STASIS_AAPT2` (default `aapt2`; the image pins `/usr/local/bin/aapt2`), `STASIS_DOCKER_SOCKET` (default `/var/run/docker.sock`).
- Binary flags: `--config <path>` and `--version`. No other configuration flags.

First boot:

- `stasisd` creates `data_dir` (`0700`), generates the 256-bit bearer token (base64url) in `data_dir/token` (`0600`) and prints it **once** in the log (`generated server token`) for client pairing. Later boots load the token from the file without reprinting it.
- Generates a self-signed ECDSA P-256 TLS certificate in `data_dir/tls/cert.pem` (`0644`) and `key.pem` (`0600`). The SHA-256 fingerprint (lowercase hex) appears in the log (`tls_fingerprint`) and in `GET /v1/status`.
- Creates `stasis.db` (SQLite WAL) and reconciles Instances with Docker.

Quick check:

```bash
curl -sk https://127.0.0.1:8443/healthz
TOKEN=$(sudo cat /var/lib/stasis/token)
curl -sk -H "Authorization: Bearer $TOKEN" https://127.0.0.1:8443/v1/status
```

`/healthz` responds `{"status":"ok"}` without authentication. `/v1/status` requires the bearer token and returns `version`, `tls_fingerprint`, `udp_port`, `default_instance_id` and `limits` (`max_concurrent_sessions`, `session_grace_seconds`, `inactivity_timeout_seconds`, `idle_pause_after_seconds`, `idle_stop_after_seconds`, `max_upload_bytes`). If you pinned a different bind, replace `127.0.0.1:8443` with that IP/port (`-k` accepts the self-signed certificate).

## 3. Pairing and access

- The iOS client needs: base URL `https://<ip-or-overlay>:8443`, bearer token from `data_dir/token`, and TLS fingerprint from `GET /v1/status` or the log.
- **Single-use QR:** `POST /v1/pairing-codes` (with bearer) issues a 5 min TTL code and a `stasis://pair?v=1&url=...&code=...&pin=...` URI. `POST /v1/pairing-codes/exchange` (no bearer) exchanges the code once for the token; issuing another code invalidates the previous one. The iOS client scans the QR and completes pairing without typing URL/token. On macOS:
  ```bash
  STASIS_BASE_URL=https://stasis.example.com STASIS_TOKEN="$TOKEN" STASIS_PIN='system-ca:' \
    Tools/stasis-cli/.build/debug/stasis-cli pair
  ```
  This opens the CoreImage-generated QR image; `--json` returns `code`, `expires_at` and `pairing_uri` without opening it. Behind a proxy with a public CA use `system-ca:`; directly against self-signed TLS use the leaf fingerprint.
- **Apps installed from stores:** when listing Apps, if the Instance is `running`, the Server reconciles `pm list packages -3` with the `apps` table; for each new package it gets the base path (`pm path`), runs `adb pull`, extracts label/version/icon with `aapt2` and saves it. It also removes rows for packages that are no longer in Android. Thus F-Droid, Aurora Store or any installation made inside the virtual display appears in the iOS app when returning to Apps without restarting the Server. Aurora Store (`com.aurora.store`) is installed in the test Instance; there are no GApps/Play Services.
- **Server logs for debug:** the logger writes to stderr and an in-memory buffer of 4096 entries (secrets redacted). `GET /v1/debug/logs?limit=200&level=debug&after_seq=N` (bearer) returns JSON; from macOS:
  ```bash
  STASIS_BASE_URL=https://stasis.example.com STASIS_TOKEN="$TOKEN" STASIS_PIN='system-ca:' \
    Tools/stasis-cli/.build/debug/stasis-cli logs --limit 200
  ```
  To see `DEBUG` (client stats, capture fps, FEC, closes) the Server must start with `logging.level: debug` in `config.yaml`. The iOS app also shows them in **Apps → … → Server Logs**. Failed or closing sessions log `capture started`, `capture media rate` every 5 s, `udpserver: client stats` and `force-stopped app on capture close`; when an App Session closes, `am force-stop` runs for the package so it does not keep playing/running in the background.
- Do not expose 8443/tcp or 40000/udp to the open Internet. Access via LAN or a Zero-Trust overlay (WireGuard/Tailscale/NetBird) with a firewall that allows only clients.
- HTTPS always (TLS 1.2+ with self-signed certificate and fingerprint pinning). This build does not expose cleartext HTTP mode; any future debug HTTP would be a debug flag only and is not documented/implemented.
- The same host/IP from the base URL is used for WSS and UDP; the UDP port is given by `udp_port` in `/v1/status` and in the session.

## 4. Daily operation

| Operation | Endpoint / action |
|---|---|
| List Instances | `GET /v1/instances`; states `stopped`, `starting`, `running`, `paused`, `stopping`. Default in `default_instance_id`. |
| Wake/pause/stop Instance | `POST /v1/instances/{id}/resume`, `.../pause`, `.../stop`. Manual pause/stop returns `409` if there are `preparing`/`active`/`suspended` sessions. Opening an App wakes the Instance automatically. |
| Upload APK/bundle/OBB | `POST /v1/instances/{id}/apps` multipart: `files` field (required; one or more `.apk`, splits `base.apk` + `split_*.apk`, or a `.apks`/`.xapk`/`.apkm` container; do not mix a container with other files) and optional `obb` field (`.obb`). Responds `202` with `AppInstall`. |
| Upload limits | `uploads.max_bytes` default 4 GiB per request (`413` if exceeded); up to 64 `files` and 64 `obb`; bundle ZIPs limited by `uploads.max_zip_entries` and `uploads.max_zip_uncompressed_bytes`. |
| Check installation | `GET /v1/instances/{id}/app-installs/{install_id}`; states `validating` → `installing` → `installed` or `failed` (with `error.code`/`message`). |
| Apps and icons | `GET /v1/instances/{id}/apps`; `GET .../apps/{package}`; `GET .../apps/{package}/icon` returns PNG. If the APK only ships an XML adaptive icon without a density PNG, the icon returns `404` and the client uses a placeholder. |
| Create App Session | `POST /v1/instances/{id}/apps/{package}/sessions`, optional body `{"capabilities":{"max_width":...,"max_height":...,"max_fps":...,"video_codecs":["h264"],"audio_codecs":["aac"],"max_bitrate_kbps":...,"orientation":"portrait"}}`. Responds `201` with `Session` (state `preparing`), `session_secret` (once only, over TLS), `signal_url`, `udp_port` and, if `udp.advertised_host` is configured, `udp_host` for deployments behind a TCP/HTTPS proxy that does not forward UDP. Selects a compatible profile; `422` if none is compatible. |
| Signaling | WSS `/v1/sessions/{id}/signal` with `Authorization: Bearer <token>`; `state`/`params`/`error` events and `ping`/`suspend`/`close` messages. See [`protocol/session-states.md`](protocol/session-states.md). |
| Media/input | UDP v1 on `udp_port` after `HELLO`/`ACCEPT` with `session_secret`; see [`protocol/udp-v1.md`](protocol/udp-v1.md). The session becomes `active` after capture is prepared; any UDP packet counts as activity. |
| Logs | `docker compose -f deploy/docker-compose.yml logs -f stasisd`; raise verbosity with `logging.level: debug` and recreate the service. |

`data_dir` layout (default `/var/lib/stasis`):

```text
stasis.db                 SQLite (WAL; -wal/-shm appear while running)
tls/cert.pem              self-signed TLS certificate (0644)
tls/key.pem               TLS private key (0600)
token                     Server bearer token (0600)
blobs/<sha256>/<file>     uploaded APKs/splits/OBB (if uploads.keep_blobs=true)
blobs/icons/<sha>.png     extracted icons
tmp/upload-<uuid>/        in-progress uploads (tmp/ is 0700; the Server deletes tmp/ on boot)
instances/<uuid>/data     /data of each Redroid Instance (0750)
```

Operational notes:

- Upload and validation use `data_dir/tmp`; final files remain under `blobs` and in the Instance. This is not a backup directory.
- `uploads.max_bytes` applies to the entire multipart request; if the client uploads large bundles, allow for asynchronous install time and poll `app-installs`.
- Deleting an App (`DELETE .../apps/{package}`) closes its App Session, uninstalls and removes data/OBB. Deleting an Instance is rejected if it has active sessions.

## 5. Backup and restore

What is included in a full `data_dir` backup:

| Component | Reason |
|---|---|
| `stasis.db` (with `-wal`/`-shm` when present) | Instance, App, installation and Session metadata. |
| `instances/<uuid>/data` | Persistent Android state of each Instance (`/data`). |
| `blobs/` | Retained APKs/splits/OBB and icons for reinstall. |
| `tls/` | Certificate/key to keep the paired fingerprint. |
| `token` | Bearer token to avoid re-pairing clients. |
| `tmp/` | **Do not copy**; temporary uploads. |

Procedure:

1. Close App Sessions and stop Instances before copying their `/data`: `docker ps --filter label=stasis.managed=true` and `docker stop <container>` (names `stasis-instance-<uuid>`). For an offline backup, also stop the service: `docker compose -f deploy/docker-compose.yml stop`.
2. SQLite: hot, `sqlite3 /var/lib/stasis/stasis.db ".backup '/backup/stasis.db'"`; or with `stasisd` stopped copy `stasis.db` together with `stasis.db-wal`/`stasis.db-shm` if present.
3. Copy the rest of `data_dir` (blobs, `instances/*/data`, `tls`, `token`) excluding `tmp/`. Preserve paths and permissions; sensitive files (`token`, `tls/key.pem`) must remain `0600`; the container process runs as root.

Restore:

1. Stop `stasisd` and Instances; restore the content at the **same absolute path** `data_dir` (and the same host=container mount in `deploy/docker-compose.yml`).
2. Start: `docker compose -f deploy/docker-compose.yml up -d`. The Server reconciles Docker labels against SQLite, recreates missing containers and reuses existing ones.
3. Verify `/healthz`, `/v1/status` and `GET /v1/instances`. If you changed the `data_dir` path, existing Instance bind mounts point to the old path: recreate the Instances or keep the original path.

## 6. Upgrade and rotation

Server:

```bash
docker compose -f deploy/docker-compose.yml build --pull
docker compose -f deploy/docker-compose.yml up -d
```

- `up -d` recreates `stasisd` if the image changed (`stasis-server:dev`); `--force-recreate` forces recreation. Check logs and `/v1/status` after boot.
- A restart cuts in-progress sessions: on boot, previous `preparing`/`active`/`suspended` sessions are marked `closed` with reason `server_restart`.
- Redroid: pin `instance.image` by digest (`redroid/redroid@sha256:<digest>`) in production; avoid floating `latest`. The Server accepts tags or digests. Changing `instance.image` does not modify existing containers: it applies to new/recreated Instances; back up and validate `/data` compatibility before upgrading an existing Instance.
- Before any upgrade: back up `data_dir` (§5).

Rotations:

- **Token:** stop `stasisd`, delete `data_dir/token` and start again. A new 256-bit token is generated, printed once in the log and the previous one becomes invalid; reconfigure the iOS client. TLS, Instances and DB are retained.
- **TLS:** stop `stasisd`, delete **both** `data_dir/tls/cert.pem` and `data_dir/tls/key.pem` and start. A new certificate/fingerprint is generated (visible in log and `/v1/status`); update the pin in the client. If only one of the two files is missing, startup fails with incomplete TLS material. The token does not change.
- **Kernel / reboot:** confirm `uname -r`, install `linux-modules-extra-$(uname -r)` for the kernel that will be active, reboot and verify `modinfo binder_linux` and `lsmod | grep binder_linux`. Confirm that the `stasisd` service and the Docker socket started; Instances wake when opening an App or with `resume`.

## 7. Security and trust boundary

| Component | Boundary / risk |
|---|---|
| Redroid Instances | The Server creates them with `--privileged` (Redroid requirement), single bind `<data_dir>/instances/<id>/data:/data`, `stasis-internal` network with no published ports, no Docker socket inside and `--memory`/`--cpus` limits. Still, a privileged container shares the kernel with the host. |
| APKs | Untrusted code executed inside Android and the Instance. Do not trust the content: uploads are validated (size/ZIP limits, no path traversal/symlinks, parsing outside a shell), but real isolation is the Instance/host. |
| Server (`stasisd`) | Non-privileged container, but `network_mode: host` and rw `/var/run/docker.sock`: equivalent to root on the host. Protect access to the host, `docker.sock`, `data_dir`, token and TLS; do not mount the socket into other containers. |
| Network | 8443/tcp and UDP exposed per `http.bind`/`udp.bind`; use firewall/overlay. REST/WSS: bearer token + TLS pinning. UDP: HMAC handshake and AES-256-GCM derived from `session_secret` (`docs/protocol/udp-v1.md`). |
| Shared Host / Managed | Do not run privileged Instances on a Host shared with production or as a multi-tenant service. Managed is blocked until strong isolation is achieved (per-tenant VM or dedicated Host). |
| Product scope | APK only (no Play Store/GMS); hardware HEVC Pro not promised until the spike. `session_secret` is delivered only at session creation over TLS; do not log tokens/secrets. |

## 8. Troubleshooting

| Symptom | Likely cause / check / action |
|---|---|
| `binder_linux` does not load; Redroid does not start | `modinfo binder_linux`, `lsmod \| grep binder_linux`, `modprobe binder_linux devices="binder,hwbinder,vndbinder"`. Install `linux-modules-extra-$(uname -r)`, persist `/etc/modprobe.d/redroid.conf` and `/etc/modules-load.d/redroid.conf`, reboot. After a kernel upgrade verify that `uname -r` matches the kernel with `linux-modules-extra` installed (another kernel may have become active). |
| `aapt2` fails or APK upload errors | The image binary is `/usr/local/bin/aapt2`; check `docker exec stasisd ls -l /usr/local/bin/aapt2` and `docker exec stasisd aapt2 version` (or `STASIS_AAPT2` if using your own binary). Check `error.message` from `app-installs` and logs; validate the APK with `aapt2 dump badging <apk>`. A malformed APK/bundle or one without package/versionCode ends in `failed`/`422`. |
| ADB does not connect to `IP:5555` | ADB is not published: the IP is the container IP on the `instance.network` network (default `stasis-internal`). Verify the running container (`GET /v1/instances`, `docker ps` with label `stasis.managed=true`), the container IP in `docker network inspect stasis-internal` / `docker inspect`, that the network name matches `instance.network`, and try `adb connect <ip>:5555` + `adb -s <ip>:5555 shell getprop sys.boot_completed` (must be `1`; cold boot ~20–40s, boot timeout 2m). Check host firewall/forwarding to the bridge interface. |
| Sessions stay `closed` | Reasons observed in API/WSS: `capture_failed` (failure starting/running scrcpy; check logs, ADB and that the App is installed), `instance_error` (failure waking Instance, container IP or boot), `grace_expired` (`session.grace` expired after suspend), `closed_by_client` (session DELETE), `client_closed` (WSS `close` message), `capture_ended` (capture ended while active), `server_restart` (Server restart). `udp_inactivity` and `client_suspend` are reasons for the `suspended` state, not `closed`; if not resumed, they lead to `grace_expired`. |
| No UDP video | Confirm the firewall allows `udp.bind`/`udp_port`, that the client points to the base URL IP and the `udp_port` from `/v1/status`/session, and that the `HELLO`/`ACCEPT` handshake happens with the `session_secret` (see `protocol/udp-v1.md`). Without UDP packets from the client, after `session.inactivity_timeout` (5s) the session becomes `suspended` (reason `udp_inactivity`) and media stops; it resumes by reopening WSS + a new `HELLO` within `grace`, or ends with `grace_expired`. Verify you do not exceed `udp.max_datagram_bytes` (1200) and check logs. |
| Permission errors / `data_dir` | The process runs as root in the container and needs the mounted `data_dir` writable; the host=container bind must match `data_dir` (§2). `token` and `tls/key.pem` must be `0600`; an empty/non-base64url token or incomplete TLS material makes startup fail without overwriting invalid files (fix or rotate). Do not expose `data_dir` to untrusted users. |
| `data_dir/tmp` grows / leftovers after restart | There may be `upload-<uuid>` directories from a crash or kill; the Server cleans them when an upload finishes/fails and also deletes `data_dir/tmp` on boot. Do not include `tmp` in backups. |
| Boot / general connectivity | Check logs: `docker compose -f deploy/docker-compose.yml logs -f stasisd` (enable `logging.level: debug` if needed) and `docker logs stasis-instance-<uuid>`. Check that `http.bind`/`udp.bind` are free and reachable, the Docker socket (`STASIS_DOCKER_SOCKET`), and status with `/v1/status` and `GET /v1/instances`. |

## 9. Quick smoke test

With `BASE=https://<bind-ip>:8443` (or `https://127.0.0.1:8443` if the bind includes loopback) and `TOKEN=$(sudo cat /var/lib/stasis/token)`:

```bash
curl -sk "$BASE/healthz"
curl -sk -H "Authorization: Bearer $TOKEN" "$BASE/v1/status"
curl -sk -H "Authorization: Bearer $TOKEN" "$BASE/v1/instances"
```

Take `INSTANCE_ID` from `/v1/status` (`default_instance_id`) or from the list. Upload F-Droid and wait for installation:

```bash
curl -sk -X POST -H "Authorization: Bearer $TOKEN" \
  -F "files=@/path/F-Droid.apk" \
  "$BASE/v1/instances/$INSTANCE_ID/apps"
# 202 -> take install_id from the response

curl -sk -H "Authorization: Bearer $TOKEN" \
  "$BASE/v1/instances/$INSTANCE_ID/app-installs/$INSTALL_ID"
# repeat until state=installed (or failed with error)
```

Create a Free App Session (720x1600, 30 fps, H.264, AAC, max bitrate 4000) and watch it become `active`:

```bash
curl -sk -X POST -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"capabilities":{"max_width":720,"max_height":1600,"max_fps":30,"video_codecs":["h264"],"audio_codecs":["aac"],"max_bitrate_kbps":4000}}' \
  "$BASE/v1/instances/$INSTANCE_ID/apps/org.fdroid.fdroid/sessions"
# 201 -> save id and session_secret (not shown again)

curl -sk -H "Authorization: Bearer $TOKEN" "$BASE/v1/sessions/$SESSION_ID"
# wait for state=active and params (720x1600, dpi 320, 30 fps, h264, aac)

curl -sk -X DELETE -H "Authorization: Bearer $TOKEN" "$BASE/v1/sessions/$SESSION_ID"
# 204 -> subsequent GET shows state=closed, reason=closed_by_client
```

Full video/audio/input validation requires the WSS + UDP `HELLO` handshake and is defined in [`protocol/udp-v1.md`](protocol/udp-v1.md) (states and WSS in [`protocol/session-states.md`](protocol/session-states.md)). This smoke test only checks REST/TLS/token, upload, installation and session lifecycle.
