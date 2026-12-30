# App isolation model (design draft)

Status: initial proposal for discussion before implementation. The current
Phase validates the iOS client, the UDP protocol and the session lifecycle; the
product goal is for each installed App to run isolated from the shared Android
system.

## Current situation

- There is an **Instance** = one Redroid container (Android 14). Inside there is a
  single user (`UserInfo{0:Owner}`), a single `/sdcard` partition, a single
  Settings/IME/Launcher package and all user-installed Apps coexist in that
  Android.
- `scrcpy-server` starts a **virtual display** per App Session
  (`new_display=WxH/DPI`, without system decorations). That isolates the window
  being streamed, but not data or processes: Diva, F-Droid, Metronome and any
  App share UID space, user storage, clipboard, IME and network of the same
  Android.
- Since this change the virtual display hides the Android IME
  (`display_ime_policy=hide`) and the iOS client injects text with the
  iPad/iPhone keyboard (`TEXT`/`KEY`). It is the first host integration step,
  not complete isolation.

## Goals

1. An App cannot read/write data, preferences or files of another App.
2. The Android system of an App does not mix Launcher, notifications, IME or
   accounts with those of another App.
3. Keyboard, clipboard and audio belong to the host (iPad/iPhone) and the
   virtual display only shows the App.
4. Uninstalling/reinstalling an App can explicitly discard or preserve its state.
5. Startup remains reasonably fast (warm pool / current wake).

## Options

### A. Secondary Android user per App (same container)

Create an Android user per App (`pm create-user`), install the App in that
user and start the virtual display/activity as that user
(`am start --user N --display D`).

- Pros: real data/UID separation per user, low extra overhead, fast creation,
  same kernel/Instance.
- Cons: Redroid currently only exposes user 0; we must validate
  `pm create-user`, shell permissions, `scrcpy-server` focus/input between
  users and that the virtual display is visible to the right user.
- Risk: Android multi-user + scrcpy-server may require running the server as
  the target user or one service per user. Not tested on Redroid.

### B. Redroid container per App (dedicated Instance)

Each installed App belongs to its own Instance/Android container (common base
image + container data volume or per-App volume). The session resolves
`app → instance` and starts the container if it is asleep.

- Pros: strong isolation (own kernel/init/Android/network/data), does not share
  IME/Launcher/storage, compatible with the current `Instance` architecture,
  allows quotas and full deletion.
- Cons: more RAM/CPU and wake time per App; needs a container **warm pool**,
  group lifecycle (idle pause/stop) per App and budget resources; today the
  Server assumes one Instance with many Apps.

### C. MicroVM per App (Firecracker/KVM)

- Maximum isolation and fast snapshots, but changes the whole execution and
  mount/network stack. Leave as a future goal if the business model requires
  running untrusted Apps with hypervisor isolation.

## Phased recommendation

1. **Now (L0):** host keyboard + hidden Android IME, debug metrics in the App,
   passwords/assisted installation and no system decorations.
2. **Spike L1:** test `pm create-user` on Redroid, install a test APK, start
   the activity on a virtual display as a secondary user, inject
   touch/text/back/home and verify `scrcpy-server` with that user. If it works,
   L1 serves to separate lightweight Apps within one Instance.
3. **Main goal L2:** migrate the execution unit from shared `Instance` to
   **one sandbox per App** (container per App) with a warm pool. The API can
   keep `Instance` as an abstraction of "one App sandbox" or introduce
   `Sandbox`/`Profile`; the Apps UI installs/opens each App in its sandbox and
   the list shows only those Apps.
4. **L3** only if hypervisor isolation or untrusted APK execution is required.

## Host integration

- **Keyboard:** Android never shows an IME on the virtual display; the host
  captures the iPad/iPhone keyboard + hardware keyboard and sends `TEXT`/`KEY`
  (arrows, tab, enter, delete, navigation). For L1/L2 the keyboard still lives
  on the host, not in each Android.
- **Audio:** sandbox audio is streamed over the AAC channel; the host owns the
  `AVAudioSession` (output and routing).
- **Clipboard:** currently `CLIPBOARD` is ignored; if enabled it must be an
  explicit host→sandbox and sandbox→host action, never silent sharing.
- **Navigation:** Back/Home/Recents controls are protocol events; in L2 each
  sandbox has its own Home and history.
- **Installation:** uploading an APK creates/updates the App inside its
  sandbox; if F-Droid installs inside its sandbox, Stasis's visible list must
  reflect/decide whether to expose those Apps or keep them private to the
  sandbox.

## Questions to close the design

- Does each App have a persistent sandbox until uninstalled, or can it be
  ephemeral per session?
- Do we want to allow a "work instance" with several trusted Apps, or always
  one App = one sandbox?
- What isolation level is required for untrusted Apps (L1/L2/L3)?
- How many simultaneous sandboxes must the Host sustain and how much RAM do we
  dedicate to the warm pool?

## Next technical verification

On the test Redroid: `pm create-user stasis-test`, `pm list users`,
try installing/starting an App as that user on a virtual display and test
input with `scrcpy-server`. Report the result and decide whether L1 is viable
or we go straight to L2.
