# Stasis Server

Self-hosted backend for **Stasis** — *Your space never moves.* Stasis Server
runs Android Apps in isolated Redroid instances on a Linux host and streams each
App Session to the [Stasis iOS/iPadOS client](https://github.com/Ancordss/stasis-ios)
over TLS-pinned HTTPS/WSS signaling and an encrypted low-latency UDP media/input
protocol. Apps are installed from APK files into a per-instance virtual display;
the rest of Android is not exposed.

## Features

- REST + WebSocket signaling API (`/v1`) with bearer authentication and
  single-use QR pairing codes.
- TLS leaf SHA-256 pinning and self-signed certificate generation.
- Redroid container lifecycle (create, resume, pause, stop, restart), plus
  instance controls for memory trimming, app force-stop, app data clearing, and
  opening Android app settings.
- APK upload/install jobs (APK, APKS, XAPK, APKM, OBB), icon/label extraction,
  and automatic sync of user-installed store apps.
- Per-App virtual displays driven by scrcpy v5.2: H.264/H.265 video, AAC audio,
  touch/key/text/scroll input, and session grace/inactivity timers.
- Custom UDP v1 transport: X25519/HKDF handshake, AES-256-GCM, Reed-Solomon FEC,
  NACK/PLI recovery, adaptive bitrate/FEC, input ACK/retransmission, and
  keepalive/stats feedback.
- In-memory debug log ring and `/v1/debug/logs` endpoint for client-side log
  viewing.
- Docker Compose deployment for Linux hosts and a WSL2 guide for Windows test
  machines.

## Quick start

Requirements: Linux x86_64 with Docker Engine, a kernel exposing `binderfs`
(see [`docs/operations.md`](docs/operations.md)), and ports `8443/tcp` and
`40000/udp` reachable by clients.

```bash
cd deploy
cp config.example.yaml config.yaml
# Edit config.yaml (data_dir, listen addresses, profiles, image, ...)
docker compose up -d --build
docker compose logs -f stasisd
```

On first start the Server generates a bearer token and self-signed TLS
certificate in `data_dir`; the token and certificate fingerprint are printed in
the logs. Pair the iOS client with a QR code from the CLI or manual URL/token.

Windows/WSL2 instructions (custom BinderFS kernel, mirrored networking,
firewall, and Redroid setup) are in
[`deploy/windows/README.md`](deploy/windows/README.md).

## Documentation

- [`CONTEXT.md`](CONTEXT.md) — domain glossary (Host, Instance, App, App Session).
- [`docs/architecture.md`](docs/architecture.md) — architecture, components, SLA,
  security, and implementation notes.
- [`docs/adr/`](docs/adr/) — architecture decision records.
- [`api/openapi.yaml`](api/openapi.yaml) — REST API `/v1`.
- [`docs/protocol/session-states.md`](docs/protocol/session-states.md) — session
  states, WSS signaling, and timers.
- [`docs/protocol/udp-v1.md`](docs/protocol/udp-v1.md) — UDP media/input/feedback
  protocol.
- [`docs/operations.md`](docs/operations.md) — host setup, deployment, pairing,
  backups, upgrades, security, and troubleshooting.
- [`docs/spikes/`](docs/spikes/) — exploratory notes on GApps/Play Store and
  scrcpy virtual displays/audio.
- [`docs/isolation-model.md`](docs/isolation-model.md) — threat model and
  isolation comparison.

## Repository layout

```text
api/openapi.yaml
cmd/stasisd/
internal/{adb,app,capture,config,docker,httpapi,identity,instance,logring,session,store,transport,udpserver,version}/
deploy/{Dockerfile,docker-compose.yml,config.example.yaml,entrypoint.sh,windows/}
docs/{adr,protocol,spikes}/
```

## Testing

```bash
go test ./...
gofmt -l cmd internal
go vet ./...
```

CI also validates the OpenAPI document and builds the Docker image.

## Related repositories

- [Stasis iOS client](https://github.com/Ancordss/stasis-ios)

## License

MIT — see [`LICENSE`](LICENSE).
