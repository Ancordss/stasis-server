# App Session — states, signaling and timers

This document defines the lifecycle of an App Session and the signaling WebSocket contract (`WSS /v1/sessions/{session_id}/signal`). Media/input transport goes over UDP (see `udp-v1.md`).

## Instance (Android substrate)

States exposed by the API: `stopped`, `starting`, `running`, `paused`, `stopping`.

```mermaid
stateDiagram-v2
  [*] --> stopped
  stopped --> starting: open App / manual resume
  starting --> running: ADB responds and boot complete
  running --> paused: manual pause or idle_pause_after
  paused --> running: Wake (open App) / manual resume
  running --> stopping: manual stop or idle_stop_after
  paused --> stopping: manual stop
  stopping --> stopped: docker stop completes
```

- `starting` includes `docker start` + waiting for `sys.boot_completed=1` + ADB connected. Cold boot on the test Host: ~20–40 s.
- `paused` is `docker pause` (retains RAM and state); unpause ~1–2 s.
- `stopped` releases RAM; `/data` persists.
- **Wake** is automatic when creating an App Session if the Instance is `paused`/`stopped`.
- Manual `POST pause|stop` is rejected with `409` (`instance_busy`) if an App Session exists in `preparing|active|suspended` (including grace).
- Configurable timers: `idle_pause_after: 5m`, `idle_stop_after: 60m`, start when no active/suspended App Session remains and are canceled when a new one is created.

## App Session

States: `preparing`, `active`, `suspended`, `closed`.

```mermaid
stateDiagram-v2
  [*] --> preparing: POST .../sessions
  preparing --> active: Instance Running + virtual display + app launched
  preparing --> closed: error or DELETE
  active --> suspended: client requests suspend / WSS or UDP disconnect / inactivity >5s
  suspended --> active: client reopens WSS + UDP HELLO within grace
  suspended --> closed: grace expires (60s) / DELETE
  active --> closed: DELETE / client close / fatal error
```

Rules:

- A single `preparing|active|suspended` App Session per **App** (`(instance, package)`); a second `POST` responds `409 session_already_exists` with the existing `session_id` in `error.details` (if it is `suspended`, the client can resume it if it still has `session_secret`; otherwise wait for grace or close it with `DELETE`).
- `max_concurrent_sessions` per Instance (default 1); exceeding it returns `409 max_concurrent_sessions`.
- **Suspension:** the video/audio stream stops immediately; the virtual display and app stay alive during `session.grace` (default 60 s) to resume. When grace expires the virtual display is destroyed (the app is finished; data persists).
- UDP inactivity (> `session.inactivity_timeout`, default 5 s) suspends the session even without a WSS message; losing WSS also does.
- Closing (`DELETE` or `close` message) terminates the App Session immediately, without grace.
- `DELETE .../apps/{package}` first closes the App Session, then uninstalls and removes data/OBB.

## Creation sequence

1. Client: `POST /v1/instances/{instance_id}/apps/{package}/sessions` with `capabilities` (codecs, max width/height/fps, bitrate).
2. Server responds `201` with `Session` + `session_secret` (32 bytes base64url, delivered only here), `signal_url`, `udp_port`; state `preparing`.
3. Client opens WSS `signal_url` with `Authorization: Bearer <token>`.
4. Server, in parallel: wakes the Instance if needed, creates the virtual display in `scrcpy-server` v5.2, launches the App and negotiates parameters. Emits `state`.
5. Once `active`, the Server emits `state` + `params`; the client performs the UDP `HELLO` with `session_secret` (`udp-v1.md`). The Server starts sending media upon receiving/accepting the handshake.
6. Client closes with `DELETE /v1/sessions/{id}` or WSS `close` message; the Server emits `closed` and closes WSS.

`GET /v1/sessions/{id}` returns the current state (without `session_secret`).

## WSS messages (text JSON)

Server → client:

```json
{"type":"state","state":"preparing"}
{"type":"state","state":"active","params":{"width":720,"height":1600,"dpi":320,"fps":30,"video_codec":"h264","video_bitrate_kbps":3000,"audio_codec":"aac"}}
{"type":"state","state":"suspended","reason":"udp_inactivity"}
{"type":"state","state":"closed","reason":"grace_expired"}
{"type":"error","code":"capture_failed","message":"scrcpy server exited"}
```

Client → server:

```json
{"type":"suspend"}
{"type":"close"}
{"type":"bitrate_request","kbps":15000}
{"type":"ping","id":1}
```

- `bitrate_request` (Pro) is accepted only when dynamic bitrate control of the encoder/transport is available; in the current Phase 1 build the Server responds `{"type":"error","code":"bitrate_not_supported","message":"..."}` without closing the session, and the bitrate stays at the negotiated profile (automatic/Free).
- Server responds `{"type":"pong","id":1}` to `ping`.
- When WSS connects, the Server immediately sends a `state` with the current state.
- Clean socket close: code 1000; auth errors: HTTP `401` before upgrade.
- Reconnection within grace: client reopens WSS (same `session_id`) and a new UDP `HELLO`; the Server resends current `state` and params; grace timers reset while the session becomes `active`.
- Unknown messages or invalid JSON: `{"type":"error","code":"bad_message"}` without closing the session.

## Auth

- REST and WSS use `Authorization: Bearer <token>` (Server token in `data_dir/token`).
- `session_secret` never travels in cleartext over UDP: it is used as IKM to derive keys and for the handshake HMAC (`udp-v1.md`).
- Session token/capabilities are not stored in logs.
