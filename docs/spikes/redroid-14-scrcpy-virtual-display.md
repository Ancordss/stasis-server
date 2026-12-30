# Spike: scrcpy virtual display + audio on Redroid 14 (x86_64)

Status: **exploratory spike** run on a reference test host (Ubuntu 24.04, kernel `6.8.0-134-generic` x86_64, no GPU, KVM 4 vCPU/8 GB).

## Goal

Validate the Question 25 pipeline: one virtual display per App Session with `scrcpy-server`, launch a third-party app there, capture video/audio and rule out codec incompatibilities before implementing the Server.

## Environment and versions

- Base: `redroid/redroid:14.0.0-latest` (Android 14, x86_64), `androidboot.redroid_gpu_mode=guest`, `--memory=2g --cpus=2`, ADB only on `127.0.0.1:15557`.
- Client: scrcpy `v5.2` Linux x86_64 (includes `adb` and `scrcpy-server` v5.2).
- Test app: F-Droid 13 MB (`org.fdroid.fdroid`).
- scrcpy default audio (Opus) and AAC alternative.

## Commands run

```bash
# On the test host
./adb connect 127.0.0.1:15557
./adb -s 127.0.0.1:15557 install -r F-Droid.apk

# Video without audio (headless)
SDL_VIDEODRIVER=dummy SDL_AUDIODRIVER=dummy ./scrcpy \
  --new-display=720x1600/320 --no-vd-system-decorations --display-ime-policy=local \
  --start-app=org.fdroid.fdroid \
  --no-audio --no-playback --no-window \
  --record=/tmp/vd-video.mp4 --time-limit=8

# Video + AAC audio
SDL_VIDEODRIVER=dummy SDL_AUDIODRIVER=dummy ./scrcpy \
  --new-display=720x1600/320 --no-vd-system-decorations \
  --start-app=org.fdroid.fdroid --audio-codec=aac \
  --no-playback --no-window \
  --record=/tmp/vd-aac.mp4 --time-limit=8
```

## Results

- **Virtual display OK:** the server reports `New display: 720x1600/320 (id=2)` and `Starting app "F-Droid" [org.fdroid.fdroid] on display 2...`; the app renders only on the virtual display (no launcher or status bar) and the display is destroyed when scrcpy closes. `--no-vd-system-decorations` removes system decorations.
- **Video OK:** H.264 Constrained Baseline, 720x1600, recorded to MP4 (ffprobe: ~12 fps on a static screen, 204 KB/8 s).
- **Audio:** the Opus attempt failed: `Could not create default audio encoder for opus`; scrcpy only listed `OMX.google.aac.encoder` and `OMX.google.flac.encoder`. With `--audio-codec=aac` it recorded **AAC-LC 48 kHz stereo** (~100 kb/s) alongside the video.
- **Note:** `c2.android.opus.encoder` appears in the device codec XMLs, but scrcpy-server 5.2 does not select it on Redroid 14 (must validate whether this is a scrcpy limitation or the codec on Redroid).
- `--start-app` requires control enabled: `--no-control` cannot be used with `--start-app` (error `Cannot start an Android app if control is disabled`). The `--no-playback --no-window` combination works for headless tests.
- Screenshot validated after extracting a frame with ffmpeg: F-Droid UI is visible at 720x1600 without status bar or launcher.

## Implications

- The audio protocol must negotiate the codec: use **AAC-LC** from the session (iOS decodes with AudioToolbox) or add a custom Opus encoder in the image; do not assume Opus on stock Redroid.
- The `scrcpy-server` JAR must be pinned in the Server image; the flags used (`--new-display=WxH/DPI`, `--start-app`, `--no-vd-system-decorations`, `--display-ime-policy=local`) exist in v5.2 and were tested.
- Pending: per-app/display audio when more than one session exists, `--display-ime-policy=local` with a virtual keyboard, multi-touch via control socket and rotation.
