# Stasis UDP v1 — media, input and feedback

Custom transport over a single configurable UDP port (default `40000`). All multi-byte numbers are **big-endian**. It replaces WebRTC (ADR-0002) to meet the Moonlight-class SLA.

## 1. Datagram and encryption

Maximum datagram size: **1200 bytes** (`udp.max_datagram_bytes`, to avoid IP fragmentation). Common outer header (30 bytes):

| Offset | Bytes | Field | Notes |
|---|---|---|---|
| 0 | 1 | `magic` | `0x53` ('S') |
| 1 | 1 | `version` | `0x01` |
| 2 | 1 | `channel` | `0=handshake`, `1=video`, `2=audio`, `3=input`, `4=feedback` |
| 3 | 1 | `flags` | Reserved; 0 in v1 (channels ignore it if undefined) |
| 4 | 16 | `session_id` | App Session UUID in raw bytes |
| 20 | 8 | `seq` | Sequence per channel and direction; `0` in handshake; media starts at `1` |
| 28 | 2 | `payload_len` | Bytes following the header (`ciphertext+tag` or handshake payload) |

- **Channels 1–4:** payload encrypted with **AES-256-GCM**; `payload_len = plaintext_len + 16` (tag). AAD = the 30 header bytes. 12-byte nonce = `0x00000000 || seq` (8 bytes); keys are per direction and channel, so `seq` restarts at 1 on each handshake without nonce reuse.
- **Channel 0 (handshake):** cleartext payload + HMAC (section 2). `payload_len` = 49.
- Maximum useful payload (channels 1–4) = `1200 − 30 − 16 = 1154` bytes.
- Reception: discard datagrams with invalid magic/version, unknown `session_id`, invalid GCM, inconsistent `payload_len`, or `seq` outside the anti-replay window (1024; duplicates and too-old packets are discarded). No response is sent to invalid packets.

## 2. Handshake and key derivation

The `session_secret` (32 random bytes) is delivered only over TLS when creating the session (`POST .../sessions` → `session_secret` base64url). The `session_id` is in the header and in the authenticated body.

Channel 0 payload (`seq=0`, 49 bytes): `type u8` (`1=HELLO` client→server, `2=ACCEPT` server→client), `nonce[16]`, `hmac[32]`.

- **HELLO** (client→server): `nonce = client_nonce`; `hmac = HMAC-SHA256(session_secret, "stasis/udp/v1/hello" || session_id || client_nonce)`.
- **ACCEPT** (server→client): `nonce = server_nonce`; `hmac = HMAC-SHA256(session_secret, "stasis/udp/v1/accept" || session_id || client_nonce || server_nonce)`.
- The Server validates HELLO, records the client's `IP:port` for that session (ignores datagrams from another address until a new valid HELLO), responds with ACCEPT and starts sending media. The client validates ACCEPT before accepting encrypted packets.
- **HKDF-SHA256** (`IKM = session_secret`, `salt = client_nonce || server_nonce`, `info`):
  - `stasis/udp/v1/s2c/video` → server→client video key.
  - `stasis/udp/v1/s2c/audio` → server→client audio key.
  - `stasis/udp/v1/s2c/feedback` → server→client feedback key (INPUT_ACK).
  - `stasis/udp/v1/c2s/input` → client→server input key.
  - `stasis/udp/v1/c2s/feedback` → client→server feedback key (NACK/PLI/STATS/BITRATE/KEEPALIVE).
  - 32-byte output each. Each key's `seq` starts at 1. Channel 4 is bidirectional: each direction encrypts with its key and carries its own sequence.
- Resuming within grace: the client reopens WSS and UDP with a new `HELLO` (new `client_nonce`/`server_nonce`); new keys and sequences; same `session_secret` and `session_id`. The Server discards the previous keys upon accepting the new HELLO.

## 3. Channel 1 — Video

Inner payload (plaintext, before encryption; 28-byte inner header + shard of up to 1024 bytes):

| Offset | Bytes | Field | Notes |
|---|---|---|---|
| 0 | 4 | `frame_id` u32 | Monotonic per session; one access unit = one `frame_id` (includes config) |
| 4 | 8 | `timestamp_us` i64 | Device PTS delivered by scrcpy (µs) |
| 12 | 1 | `frame_flags` | bit0 keyframe, bit1 config (SPS/PPS), bit2 parity shard |
| 13 | 1 | `reserved` | 0 |
| 14 | 2 | `group_id` u16 | FEC group index within the frame |
| 16 | 2 | `shard_index` u16 | `0..group_data_shards-1` data; `group_data_shards..total-1` parity |
| 18 | 2 | `group_data_shards` u16 | Group `k` (1..64) |
| 20 | 2 | `group_parity_shards` u16 | Group `r` (0..16) |
| 22 | 4 | `frame_size` u32 | Total access unit bytes (without padding) |
| 26 | 2 | `reserved` | 0 |
| 28 | ≤1024 | `shard` | Data or parity; last shard zero-padded |

- **Fragmentation:** the access unit is split into 1024-byte shards (the last shard of each group is zero-padded to 1024); the first `k` shards of each group are data. The inner payload is always 28 + 1024 bytes; maximum datagram is 30 + 16 + 28 + 1024 = **1098 bytes**.
- **FEC:** systematic Reed-Solomon over GF(256) within each group (max 64 data + 16 parity, 1024 bytes per shard); parity shards carry `frame_flags.bit2=1` and `shard_index >= k`. The client reconstructs a group from any `k` shards; the frame is complete when all its groups are complete (concatenate and truncate to `frame_size`).
- **Adaptive redundancy:** `r = clamp(ceil(k * fec_ratio), 0, 16)`; initial `fec_ratio` 0 on a clean LAN, rises up to 0.30 with loss reported by `STATS`/`NACK`. The Server may retransmit specific shards requested by `NACK` if they are in its recent cache (by default last ~30 frames / 8 MB), resending them as new video packets (new outer `seq`, same `frame_id`/`group_id`/`shard_index`); the client ignores duplicates by (frame_id, group_id, shard_index).
- **Loss:** if the client does not complete a frame or a referenced shard is missing, it sends `NACK` for missing shards and/or `PLI`. `PLI` is **best effort**: the Server asks the encoder for an IDR if `scrcpy-server` allows it; otherwise it keeps periodic keyframes (target interval ≤1 s) and, as a last resort, can recreate the capture source while keeping the virtual display (see pending spike).
- **Codec configuration:** the first relevant access unit of the stream (H.264 SPS/PPS or H.265 VPS/SPS/PPS) is sent as a frame with `frame_flags.bit1=1` before the frames that reference it; the client stores it to initialize the decoder.

## 4. Channel 2 — Audio

Inner payload (plaintext): `timestamp_us i64` (8) + `flags u8` (bit0 = config) + 3 reserved bytes + AAC payload. One datagram per access unit (unfragmented; if an AAC access unit exceeds 1154−12 bytes it is dropped and an error is logged).

- Initial codec: **AAC-LC**, 48 kHz, stereo; the first packet has `flags.bit0=1` with the `AudioSpecificConfig` (MediaCodec csd-0); following ones are raw AAC frames of 1024 samples (~21.3 ms). The client configures AudioToolbox with the ASC and decodes in `seq`/timestamp order; minimal jitter buffer; lost frames are concealed/waited until the next one (no blocking retransmission).
- The codec is negotiated over WSS (`params.audio_codec`); future versions may add Opus if the image supports it.

## 5. Channel 3 — Input (client→server)

Inner payload: 8-byte header + variable body:

| Offset | Bytes | Field |
|---|---|---|
| 0 | 4 | `input_id` u32 (monotonic per client session; starts at 1) |
| 4 | 1 | `type` |
| 5 | 1 | `pointer_id` u8 (0..9 in touch; `0xFF` in non-touch) |
| 6 | 1 | `flags` |
| 7 | 1 | `reserved` |

Types:

1. `TOUCH_DOWN`, 2. `TOUCH_MOVE`, 3. `TOUCH_UP`, 4. `TOUCH_CANCEL`: body `x_norm u16, y_norm u16, pressure u16`; coordinates fixed 0..65535 = 0.0..1.0 of the virtual display width/height; `pointer_id` distinguishes fingers (multi-touch).
5. `KEY`: `keycode u32, action u8 (0 down, 1 up), repeat u16`; also covers Back (`KEYCODE_BACK`), Home (`KEYCODE_HOME`) and Recents (`KEYCODE_APP_SWITCH`).
6. `TEXT`: UTF-8 (1..256 bytes).
7. `SCROLL`: `x_norm u16, y_norm u16, dx i16, dy i16`; normalized position 0..65535 and normalized delta -32768..32767 = -1..1 of the viewport.
8. `CLIPBOARD`: UTF-8 (clipboard; later phase: the Phase 1 Server ignores it without ACK).

Delivery rules:

- **Discrete events** (`TOUCH_DOWN/UP/CANCEL`, `KEY`, `TEXT`, `SCROLL`, `CLIPBOARD`): the Server responds `INPUT_ACK(input_id)` over the feedback channel after applying them; the client retries the same `input_id` every 30 ms until ACK or 1 s (then gives up and logs an error). The Server deduplicates over a window of 1024 `input_id` values and applies exactly once. A `TOUCH_UP` is never silently discarded: if there is no ACK it is retried and, when exhausted, the client sends `TOUCH_CANCEL` to avoid stuck fingers.
- **`TOUCH_MOVE`** is not ACKed: the client coalesces and sends the last state (max ~120 Hz) per `pointer_id`; the Server ignores moves with an `input_id` lower than the last applied for that pointer and applies in arrival order. Losing a move is harmless.
- The Server maps `x_norm/y_norm` to virtual display pixels and translates to the `scrcpy-server` control protocol (multi-touch with pointerId, `inject_keycode`, `inject_text`); clamps ranges (0..65535) and rejects `pointer_id > 9`.

## 6. Channel 4 — Feedback (client→server)

Payload: `type u8` + body. **Client→server** (key `c2s/feedback`): types 1–4 and 6. **Server→client** (key `s2c/feedback`): type 5.

| type | Name | Body | Direction / Effect |
|---|---|---|---|
| 1 | `NACK` | `frame_id u32, count u16, (group_id u16, shard_index u16)[count]` (max 256) | C→S: retransmit missing shards from cache |
| 2 | `PLI` | `frame_id u32` (0 = any) | C→S: request keyframe/IDR (best effort) |
| 3 | `STATS` | `rtt_us u32, decode_us u32, loss_permille u16, fps_x100 u16` | C→S: adjust FEC/bitrate (every ~500 ms while active) |
| 4 | `BITRATE_REQUEST` | `kbps u32` | C→S: Pro/manual only (pending in Phase 1) |
| 5 | `INPUT_ACK` | `input_id u32` | S→C: confirms discrete input events |
| 6 | `KEEPALIVE` | — | C→S: keeps the UDP session alive; any packet counts as activity |

- The Server sends `KEEPALIVE`/audio/video as appropriate; the session suspends on client inactivity > `session.inactivity_timeout` (5 s default).
- **Bitrate:** Free automatic (the Server adjusts between 2–4 Mbps based on `STATS`, loss and queue); Pro manual (2–25 Mbps if the Host allows); video packets are paced to avoid bursts at the network edge.
- Type/range errors: ignored and counted as drops; they do not close the session.

## 7. Limits and extensibility

- `version=1`; unknown channels/flags/types are ignored (they do not break the session). Fixed lengths and fields allow an allocation-free parser per packet.
- `MAX_DATAGRAM=1200`, `SHARD_SIZE=1024`; any format change bumps `version` and is negotiated over WSS.
- Mandatory `internal/transport` packet tests: HKDF/HMAC vectors, AEAD roundtrip, anti-replay, fragmentation/assembly/FEC, input dedupe/ACK, golden bytes for each type.
