# Stasis — Phase 1 Architecture

> Status: **Stage 1 complete (steps 1–6)**, verified on a reference Ubuntu host with Docker: instances, apps/APK, App Session with `scrcpy-server` v5.2, end-to-end UDP (handshake, H.264 video with FEC/parity, AAC audio, input with ACK, close), and `docker compose` deployment with the `Dockerfile` (`adb`/`aapt2`/scrcpy tools inside the image, host=container `data_dir`). Pro/Managed features and the hardware HEVC path remain future work; the native iOS client lives in the sibling `stasis-ios` repository. This document is the design contract for the `stasis-server` repository; the ADRs in `docs/adr/` have the final word on any conflict.

## Product

Stasis (`Your space never moves.`) streams **individual Android Apps** from your own Host to iPhone/iPad with low latency. The user installs APKs (including `.apks/.xapk/.apkm` bundles and OBB), the Apps appear in the iOS app and each one opens in its own App Session without showing the rest of Android.

- **Free:** self-hosted, 1 Instance, unlimited Apps, 1 active App Session, 720p30 H.264, APK.
- **Pro:** StoreKit license on your own Host (multi-Instance, 1080p60 HEVC with hardware, PiP, concurrency > 1, manual bitrate, metrics, advanced input, background audio).
- **Managed:** future plan with our Control Plane and Hosts; requires strong isolation and its own pricing/quotas. Blocked until that is met (ADR-0004, security).

## Recorded decisions

- [ADR-0001](adr/0001-server-owns-instances.md): one Server per Host, manages Instances via Docker Engine API.
- [ADR-0002](adr/0002-custom-udp-transport.md): custom UDP transport + native iOS pipeline; WebRTC discarded due to the Moonlight-class SLA (≤50 ms/60 fps).
- [ADR-0003](adr/0003-apk-only-no-play-store.md): APK-only product; GMS/Play Store remains a spike/documentation item.
- [ADR-0004](adr/0004-pro-license-managed-hosting.md): Pro = license on your own Host; Managed = separate hosting.
- [ADR-0005](adr/0005-sqlite-state-store.md): state and metadata in pure Go SQLite.
- [ADR-0006](adr/0006-remote-streaming-not-local-vm.md): remote streaming client, not local Android on iOS.
- [ADR-0007](adr/0007-apps-stream-on-virtual-displays.md): each App streams on its virtual display.

## Topology

```mermaid
flowchart LR
  iOS["iPhone / iPad — Stasis app<br/>VideoToolbox · Metal · AudioToolbox"] -->|"HTTPS / WSS 8443<br/>control + signaling"| S["stasisd — Server<br/>network_mode: host"]
  iOS -->|"UDP 40000 /v1<br/>video · audio · input · feedback"| S
  S -->|"Docker Engine API"| D["Docker daemon"]
  D --> I1["Redroid Instance<br/>stasis-internal (no published ADB)"]
  I1 --> VD["Per-App-Session VirtualDisplay<br/>scrcpy-server v5.2"]
```

One Host = one `stasisd`. Redroid Instances are containers managed by the Server with labels (`stasis.managed`, `stasis.instance`) and a `/data` bind mount at `data_dir/instances/<uuid>/data`; they live on the internal Docker network `stasis-internal`, with no published ports. The Server (host networking) gets its IP via Docker API and speaks ADB to `IP:5555`.

## Server components

| Package | Responsibility |
|---|---|
| `cmd/stasisd` | entry point, flags, wiring |
| `internal/config` | `config.yaml`, defaults, validation |
| `internal/identity` | bearer token generation/loading, self-signed TLS certificate and fingerprint |
| `internal/store` | SQLite (migrations, models), reconciliation with Docker |
| `internal/docker` | minimal Docker Engine API client over a Unix socket (networks, images, containers) |
| `internal/instance` | Instance lifecycle: create/reconcile/resume/pause/stop/delete, labels, limits |
| `internal/app` | uploads, bundles/splits/OBB, validation, SHA-256 blobs, `adb install-multiple`, metadata/icon |
| `internal/adb` | TCP `adb` wrapper to the Instance IP |
| `internal/capture` | `scrcpy-server` v5.2: virtual display, launch app, video/audio/control sockets, frame parsing, input |
| `internal/session` | App Session: states, locks, grace, inactivity, Instance timers |
| `internal/transport` | UDP v1: handshake/HKDF, AES-256-GCM, framing, FEC RS, AAC audio, input, feedback |
| `internal/udpserver` | real UDP server: peers, media, input ACK/dedupe, NACK/PLI/STATS, adaptive FEC, `session.MediaSink` |
| `internal/httpapi` | REST `/v1`, WSS `/v1/sessions/{id}/signal`, self-signed TLS, token |

## Domain model

See `CONTEXT.md` for the canonical glossary. Operational summary:

- **Instance**: persistent Redroid container; states `stopped → starting → running ↔ paused → stopping → stopped`. Default is provisioned on first boot.
- **App**: `(instance_id, package)`; metadata in SQLite, icon/label extracted from the APK with `aapt2`. Asynchronous installation (`AppInstall`: `validating → installing → installed | failed`); deleting an App closes its App Session and removes data/OBB. Note: XML adaptive icons are resolved to PNG when the APK ships a density PNG; if there is only XML, `icon` returns `404` and the client uses a placeholder (future improvement).
- **App Session**: `preparing → active ↔ suspended → closed`; one active/suspended per App; `max_concurrent_sessions` per Instance (default 1). UDP disconnect or inactivity >5 s suspends; 60 s grace (configurable) to resume; on expiry the virtual display and app are destroyed; data persists.
- **Instance timers**: `idle_pause_after: 5m` (`docker pause`), `idle_stop_after: 60m` (`docker stop`), both configurable; opening an App automatically wakes the Instance (Wake). Manual `pause`/`stop` via API is rejected with active/suspended sessions.

## Persistence

`data_dir` (default `/var/lib/stasis`) mounted as a volume:

```text
stasis.db              SQLite (modernc.org/sqlite, WAL)
tls/cert.pem, key.pem  self-signed ECDSA (generated on first boot)
token                  256-bit bearer token (0600; printed once)
blobs/<sha256>/         deduplicated APKs/splits/OBB (configurable retention)
tmp/                   in-progress uploads; cleaned on boot
instances/<uuid>/data  /data of each Redroid Instance
```

Docker is the source of truth for Instances; on boot, labels are reconciled against SQLite. No external DB.

## API and protocols

- REST `/v1` over HTTPS/TLS with Bearer token: [`api/openapi.yaml`](../api/openapi.yaml).
- WSS `/v1/sessions/{id}/signal`: state and control events; see [`docs/protocol/session-states.md`](protocol/session-states.md).
- UDP v1 on a single configurable port (default `40000/udp`): encrypted media/input/feedback; see [`docs/protocol/udp-v1.md`](protocol/udp-v1.md).
- `POST /v1/instances/{id}/apps` multipart: `files[]` + `obb[]` upload; responds `202` with `AppInstall`; poll `GET .../app-installs/{id}`.
- `POST /v1/instances/{id}/apps/{package}/sessions` creates the App Session and returns `session_secret` (256 bits) over TLS; the client opens WSS and performs the UDP HELLO.

## Video/audio/input capture

- `scrcpy-server` **v5.2** embedded in the image (JAR SHA-256 verified at build). Per App Session: `--new-display=<WxH>/<dpi> --no-vd-system-decorations --display-ime-policy=local --start-app=<package> --audio-codec=aac --video-codec=<h264|hevc> --max-fps=<fps> --video-bit-rate=<bps>`; control remains enabled.
- **Phone profile** (Phase 1): Free `720x1600 @ 320 dpi`, 30 fps, software H.264, automatic bitrate initially 2–4 Mbps; Pro `1080x2400 @ 420 dpi`, 60 fps, hardware HEVC, manual bitrate 2–25 Mbps. Orientation follows the app; on iPad it is letterboxed/expanded.
- **Audio**: AAC-LC 48 kHz stereo (Opus fails on Redroid 14 with scrcpy 5.2; see spike); iOS decodes with AudioToolbox. The codec is negotiated in capabilities to support Opus later.
- **Video**: the Server does not re-encode; it packetizes H.264/HEVC access units into RTP-like UDP with fragmentation/FEC. Low-latency options: no B-frames, short keyframe (1 s target), CBR mode.
- **Input**: normalized 0.0–1.0 UDP messages → scrcpy control protocol (multi-pointerId touch, Back/Home/Recents keycodes, text, scroll). `move` is coalesced; discrete events use ACK/retry.
- **Pending spikes**: see final section.

## Network, configuration and deployment

- `stasisd` with `network_mode: host`; `http.bind` (default `0.0.0.0:8443`) and `udp.bind` (default `0.0.0.0:40000`) configurable. Docs recommend a LAN/Tailscale IP or firewall; TLS is always self-signed; HTTP is only a debug flag.
- Compose at [`deploy/docker-compose.yml`](../deploy/docker-compose.yml) mounts `docker.sock` (rw), `./data:/var/lib/stasis`, `config.yaml` ro; no `privileged`. The Server creates Instances with `--privileged` (self-hosted; see Security).
- Example config: [`deploy/config.example.yaml`](../deploy/config.example.yaml).
- **Redroid Host prerequisites**: Linux kernel with `binder_linux` (`modprobe binder_linux devices="binder,hwbinder,vndbinder"`, persisted in `/etc/modprobe.d/stasis.conf` + `/etc/modules-load.d/stasis.conf`), `linux-modules-extra-$(uname -r)`, 4 KB pages (`getconf PAGE_SIZE` = 4096), `CONFIG_MEMFD_CREATE=y`, Docker Engine; IPv6 enabled; optional GPU/host bridge.
- **Privileged/security**: Redroid Instances require `--privileged`; single `/data` bind mount, internal network with no published ports, no docker.sock inside the Instance, `--memory/--cpus` limits. Uploads: size/ZIP entry limits, no path traversal/symlinks, APK parsing outside a shell, temp under `data_dir/tmp`. The Server is not privileged but has docker.sock. Managed is not launched without strong isolation (per-tenant VM/dedicated Host).

## SLA and measurement

- **Pro self-hosted (hard):** 1080p60 HEVC, hardware encoder/decoder, wired LAN/Wi-Fi 6 (RTT ≤ 2 ms, no loss), glass-to-glass touch-to-photon: **p50 ≤ 50 ms, p95 ≤ 66 ms**. Requires a prior hardware encoder spike on Redroid (currently only software `c2.android.*`) — not promised before that.
- **Free:** best-effort 720p30 software H.264 on LAN; p50 ≤ 100 ms reference, no SLA.
- **Zero-Trust overlay:** supported; budget = SLA + overlay RTT.
- **Managed:** regional WAN SLA when available.
- Measurement: per-stage timestamps (device PTS → packetization → network → decode → present) + automated probe; physical validation with a ≥240 fps camera for touch-to-photon.

## Phase 1 implementation order

1. `config` + self-signed TLS/token + SQLite `store` + `stasisd` with `/healthz` and `/v1/status`.
2. `instance`: Docker Engine API, internal network, default provisioning, reconciliation, limits, health.
3. `app`: multipart uploads, bundles/splits/OBB, parser/metadata/icon, SHA-256 blobs, ADB install-multiple/uninstall, Apps API and `AppInstall`.
4. `session` + `capture`: scrcpy-server v5.2, virtual display, App launch, states/grace/timers; AAC audio; input.
5. `transport`: UDP v1 (handshake, AEAD, fragmentation/FEC, feedback/NACK/PLI, input) + WSS signal.
6. Hardening (upload limits, `tmp` cleanup on boot, `MaxHeaderBytes`), tests/race, validated OpenAPI, CI (`gofmt`/`vet`/`test -race`/build/OpenAPI/Docker), real image build and working `docker compose`, and [`docs/operations.md`](operations.md).

## Pending spikes (risks)

- **Advanced virtual display**: multi-touch/IME/virtual keyboard via control socket, rotation/orientation, `--display-ime-policy=local`; the current spike covered display + app + video + AAC.
- **ARM native bridge** (`libndk_translation`/libhoudini) on Redroid x86_64 for arm64-only APKs; requires rebuilding the image or an ARM64 Host.
- **Bundles/splits/OBB**: `adb install-multiple`; push OBB to `/sdcard/Android/obb/<pkg>/` with Android 14 permissions.
- **Hardware encoder** (VA-API/NVENC on Redroid or host-side encoding) for the Pro SLA; without hardware, 1080p60 HEVC is not viable.
- **Latency probe**: end-to-end instrumentation and high-speed camera; validate p50/p95 on LAN with hardware.
- **Managed**: multi-tenant isolation; do not start until resolved.
