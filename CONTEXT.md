# Stasis

**Your space never moves.**

iOS/iPadOS client for private streaming of self-hosted Android apps, with low latency and full user control.

## Language

**Host**:
Linux machine where the Server runs and where Instances live.
_Avoid_: Server (for the machine), node, cloud.

**Server**:
Single service running on a Host; controls Instances, manages installed Apps and exposes them as App Sessions to iOS/iPadOS clients.
_Avoid_: Backend, API Gateway, Agent, Control Plane.

**Instance**:
Own persistent Android environment on which Apps are installed. It is the substrate that retains data and state; the user interacts with Apps, not with the Instance.
_Avoid_: Container, virtual phone, virtual machine, emulator, server.

**App**:
Android application installed in an Instance that the iOS/iPadOS client presents as an individual app; its screen, audio and input are streamed without exposing the rest of Android.
_Avoid_: APK, mini-app, channel, application.

**App Session**:
Active connection between an iOS/iPadOS client and an App through which its video, audio and input flow.
_Avoid_: Stream Session, session, connection, stream.

### Instance states

**Running**:
State of an Instance that is awake and ready to host App Sessions.
_Avoid_: Active, online, up.

**Paused**:
State of a frozen Instance that retains its RAM and app state; resuming is fast.
_Avoid_: Sleep, asleep, suspended.

**Stopped**:
State of a powered-off Instance that releases its RAM and retains `/data`; starting implies a cold boot.
_Avoid_: Off, halted, powered down (colloquial).

**Wake**:
Automatic action that brings a Paused or Stopped Instance to Running when a client opens an App.
_Avoid_: Sleep, waking the Host.

**Control Plane**:
Central multi-Host layer that operates the Managed plan. It does not exist in self-hosted mode.
_Avoid_: Using this term for the Server or for Pro.

**Free**:
Base self-hosted plan with the free streaming features and their limits.
_Avoid_: Free tier, gratis plan.

**Pro**:
Feature license applied to a Host you own; it does not include Hosting.
_Avoid_: Pro hosted, subscription with server.

**Managed**:
Plan with Hosts and Control Plane operated by us, separate from Pro; it has its own pricing, quotas and SLA.
_Avoid_: Pro hosted, SaaS (ambiguous), cloud.

## Example dialogue

**Dev:** Does the user open an Instance or an App?

**Expert:** They open an App. The Instance is the persistent Android substrate where the Apps are installed; the client only shows the App being streamed in that App Session.

**Dev:** And the Control Plane?

**Expert:** It only exists when there is multi-Host SaaS. In self-hosted mode there is no Control Plane.
