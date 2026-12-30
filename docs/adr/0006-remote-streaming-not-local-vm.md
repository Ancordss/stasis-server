# Remote streaming client, not a local Android VM

The product is a remote Android App streaming client and does not attempt to run local Android on iOS: Apple removed Andarium from the App Store in November 2026 citing guidelines 2.5.2 and 1.1 for replicating Android OS on iOS, and sideloading prevents the StoreKit freemium model. The Android runtime lives on a Linux Host (self-hosted or Managed) and the iOS app only presents video/audio/input and App management; its UX can be learned from without integrating Andarium's runtime.
