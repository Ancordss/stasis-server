# Spike: GMS and Play Store on Redroid 14 (x86_64)

Status: **exploratory spike**, outside the product (see `docs/adr/0003-apk-only-no-play-store.md`). Goal: verify that a Redroid 14 image with GMS + Play Store can be built and document the procedure. No Google account login or Play Store app installation was validated.

## Tested environment

- Ubuntu 24.04.2 LTS test host, kernel `6.8.0-134-generic` x86_64 (KVM), 4 vCPU, 8 GB RAM, no GPU.
- `getconf PAGE_SIZE` = 4096.
- Docker Engine 28.4.0 + Compose v2.39.4.
- Base: `redroid/redroid:14.0.0-latest` (Android 14, x86_64).
- GApps: `MindTheGapps-14.0.0-x86_64-20250202_012724.zip` (197 MiB), MD5 `0c2eb49723c9e50ace8ab9f9c911af1e`.
  URL: `https://github.com/MustardChef/MindTheGapps-14.0.0-x86_64/releases/download/MindTheGapps-14.0.0-x86_64-20250202_012724/MindTheGapps-14.0.0-x86_64-20250202_012724.zip`
- Test container: `--privileged --memory=2g --cpus=2`, `androidboot.redroid_gpu_mode=guest`, ADB only on `127.0.0.1:15556:5555`.

## Host requirements

```bash
# Extra modules package for the kernel IN USE (binder_linux lives there on Ubuntu generic)
sudo apt-get install -y --no-install-recommends linux-modules-extra-$(uname -r)

# Load binder for redroid
sudo modprobe binder_linux devices="binder,hwbinder,vndbinder"

# Persist across reboot / kernel change
echo 'options binder_linux devices=binder,hwbinder,vndbinder' | sudo tee /etc/modprobe.d/redroid.conf
echo 'binder_linux' | sudo tee /etc/modules-load.d/redroid.conf
```

Note: after a kernel upgrade you must install `linux-modules-extra-<new-version>` before rebooting; if the active kernel is not the expected one, `binder_linux` does not appear. The test host had `6.8.0-155-generic` installed as the expected kernel while `6.8.0-134-generic` was running.

Redroid also requires `CONFIG_MEMFD_CREATE=y` (ashmem is not needed on this kernel) and 4 KB pages.

## Build the image with baked-in GApps

```bash
mkdir -p /tmp/idroid-gms && cd /tmp/idroid-gms

curl -fL -o gapps.zip \
  "https://github.com/MustardChef/MindTheGapps-14.0.0-x86_64/releases/download/MindTheGapps-14.0.0-x86_64-20250202_012724/MindTheGapps-14.0.0-x86_64-20250202_012724.zip"
# Verify MD5: 0c2eb49723c9e50ace8ab9f9c911af1e

cat > Dockerfile <<'EOF'
FROM alpine:3.20 AS builder
RUN apk add --no-cache unzip
ADD gapps.zip /tmp/gapps.zip
RUN mkdir -p /out && cd /tmp && unzip -q gapps.zip -d g && cp -a g/system /out/ && chown -R 0:0 /out

FROM redroid/redroid:14.0.0-latest
COPY --from=builder /out/ /
EOF

docker build -t idroid/redroid-gms-spike:14.0.0 .
```

The MindTheGapps zip contains `system/product/...` and `system/system_ext/...`; in the Redroid image `/product` and `/system_ext` are symlinks to `/system/product` and `/system/system_ext`, so copying `system/` is enough. Do not commit the zip (200 MiB, GApps licenses); the resulting image weighed ~2.59 GB and consumes ~1.0 GiB of RAM after boot.

## Start and validate packages

```bash
docker run -d --name idroid-gms --privileged --memory=2g --cpus=2 \
  -v /tmp/idroid-gms-data:/data -p 127.0.0.1:15556:5555 \
  idroid/redroid-gms-spike:14.0.0 androidboot.redroid_gpu_mode=guest

# wait for sys.boot_completed=1
docker exec idroid-gms sh -c 'getprop sys.boot_completed'

# expected GMS packages
docker exec idroid-gms sh -c 'pm path com.google.android.gms; pm path com.android.vending; pm path com.google.android.gsf'
# package:/system/product/priv-app/GmsCore/GmsCore.apk
# package:/system/product/priv-app/Phonesky/Phonesky.apk
# package:/system/system_ext/priv-app/GoogleServicesFramework/GoogleServicesFramework.apk

# observed versions: GMS 22.21.16 (140800-454906765), Play Store 30.4.17-21
```

The GMS SetupWizard takes focus on first boot. To be able to open Play Store in the test:

```bash
docker exec idroid-gms sh -c '
  settings put global device_provisioned 1
  settings put secure user_setup_complete 1
  pm disable-user --user 0 com.google.android.setupwizard
  am force-stop com.google.android.setupwizard
  svc power stayon true
  input keyevent KEYCODE_WAKEUP
  wm dismiss-keyguard
  am start -W -a android.intent.action.MAIN -c android.intent.category.LAUNCHER -p com.android.vending
'
```

Observed result: Play Store opened `com.android.vending/com.google.android.finsky.unauthenticated.activity.UnauthenticatedMainActivity` and rendered the **"Google Play — Sign in"** screen with the **Sign in** button, without crashes from `com.android.vending`.

## Not validated / risks

- Google account login on the device (requires credentials) and downloading/installing apps from Play Store.
- Play Protect / device fingerprint certification: Redroid is not a certified device; after login the uncertified-device warning may appear and some apps may be unavailable.
- Apps with Play Integrity, DRM (widevine), `FLAG_SECURE` or root/emulator detection will not work reliably.
- Behavior after Play Store/GMS updates over `/data` (the image is baked, but Play Store self-updates).

## Cleanup

```bash
docker rm -f idroid-gms
sudo rm -rf /tmp/idroid-gms-data
docker rmi idroid/redroid-gms-spike:14.0.0 redroid/redroid:14.0.0-latest
rm -rf /tmp/idroid-gms
```
