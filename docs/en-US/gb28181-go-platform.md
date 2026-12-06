# Platform (UAS): the SIP server side

`platform/sip` is a GB/T 28181 platform: devices register to **you**.
Built on [gosip], it handles the REGISTER/keepalive/catalog/INVITE
lifecycle; you inject persistence and consume events.


## Platform Exchange

The typical message flow of a device lifecycle as seen from the platform side (the device drives registration and keep-alive timing; the platform answers):

```mermaid
sequenceDiagram
    participant D as Device (UAC)
    participant P as platform/sip
    D->>P: REGISTER (digest auth)
    P-->>D: 401 (challenge) / 200 OK
    loop keep-alive period
        D->>P: MESSAGE Keepalive
        P-->>D: 200 OK
    end
    P->>D: MESSAGE Catalog / DeviceInfo query
    D-->>P: MESSAGE response (persistence-backed)
    P->>D: INVITE (live / playback)
    D-->>P: 200 OK (SDP answer)
    P->>D: BYE
    D-->>P: 200 OK
```

## Install

```bash
go get github.com/mickeyzzc/gb28181-go@v0.16.2
```

## Config

```go
cfg := sip.Config{
    Enabled:               true,
    SIPListen:             ":5060",
    ServerID:              "34020000002000000001",
    Realm:                 "3402000000",
    Password:              "secret",
    UserAgent:             "",                  // "" = "gb28181-go"
    InviteResponseTimeout: "32s",               // Go duration string
    PortRange:             "30000-30050",       // RTP media port pool
    AllowedDeviceIDs:      nil,                 // nil = allow any
}
```

`UserAgent` is the neutrality override — the default carries no
product brand; set it if your upstream fingerprint expects one.
`InviteResponseTimeout` bounds how long `InviteChannel` waits for a
device's INVITE answer.

## Persistence: DeviceStore

You own the database; the server calls:

```go
type DeviceStore interface {
    UpsertGB28181Device(ctx, GB28181Device) error
    UpsertGB28181Channel(ctx, GB28181Channel) error
    ListGB28181Devices(ctx) ([]GB28181Device, error)
    ListGB28181Channels(ctx, deviceID string) ([]GB28181Channel, error)
    MarkDeviceOffline(ctx, id) error
    BindChannelCamera(ctx, channelID, cameraID) error
    GetGB28181Device(ctx, id) (*GB28181Device, error)
    DeleteGB28181Device(ctx, id) error
    DeleteGB28181Channel(ctx, channelID) error
}
```

An in-memory implementation ships for tests and the
`gb28181 platform-uas` subcommand (the runnable integration sample in `cmd/gb28181/`).

## Events: EventBus

```go
bus := sip.NewEventBus(64) // lossy: slow consumers drop, never block
// subscribe to device online/offline, alarm, registration events
```

The bus is deliberately lossy — events are notifications, not a queue.

## Sessions and liveness

- Registration is challenged with digest auth (`qop=auth`); keepalive
  MESSAGEs drive liveness — silence past the timeout marks the device
  offline via `MarkDeviceOffline`.
- INVITE/BYE sessions flow through the `SessionManager` with
  `platform.FrameHub` fan-out to multiple viewers.
- The receive path: RTP reassembly (UDP and TCP-passive), jitter
  buffer, SSRC latch, MPEG-PS demux back to NAL units.

## Catalog changes and channel retirement

The catalog is the device's authoritative channel list. When one MESSAGE
carries the **complete** list, channels the device no longer reports are
retired (#177): their media sessions are stopped, the persisted rows are
deleted, and the host is asked to archive the bound camera through the
optional `CameraRetirer` interface
(`RetireGB28181Camera(deviceID, channelID)`), asserted from the wired
`CameraEnroller` value — existing enroller implementations keep compiling
unchanged.

Retirement destroys host-side data, so it only runs when the list is provably
complete:

- `SumNum` must be present and match the item count — a paged catalog (one
  page per MESSAGE, `SumNum` = total across pages) keeps merging additively,
  and messages without `SumNum` never retire;
- the list must name at least one real (non-`Parental`) channel — an empty or
  org-tree-only anomaly never clears a device;
- the device-self pseudo-channel has its own lifecycle (#352/#105) and never
  takes this path.

Rows persisted by a previous host run are not in the in-memory registry after
a restart; the first complete catalog prunes those too, so a channel deleted
while the host was down does not survive as a stored dead entry.

Auto-enrollment and retirement can race: `EnsureGB28181Camera` runs in a
background goroutine, so a complete catalog can retire a channel before the
host has bound its camera. The library tracks in-flight enrollments per
`(deviceID, channelID)` and, when a retirement lands mid-enroll, re-issues
`RetireGB28181Camera` / `ArchiveGB28181Camera` after `Ensure` returns so the
late camera is archived (#180). Hosts must therefore implement both callbacks
as **idempotent** operations — `Ensure` may run concurrently with them.

## PTZ control

`platform.NewPTZController(devices, sender)` builds the § A.3/A.4 senders for
PTZ, preset, cruise, FI lens and auxiliary-switch instructions. **The catalog
`PTZType` is advisory by default**: real pan/tilt cameras have been observed
reporting 0 (Hikvision DS-2CD2225Y, #174), so the controller sends the command
and lets the device answer — GB/T 28181 PTZ instructions are idempotent and
harmless on a fixed camera.

```go
ctrl := platform.NewPTZController(devices, sipServer) // default: no gate

// Strict mode (opt-in): restore catalog-driven rejection — PTZType 0 rejects
// every PTZ path (ErrPTZUnsupported), pan/tilt-only (1) rejects zoom
// (ErrZoomUnsupported).
strict := platform.NewPTZController(devices, sipServer, platform.WithPTZTypeGate())

// Per-channel override: carve out exceptions under strict mode. Keyed by
// channel ID and preserved across catalog refreshes (Channel rebuilds).
_ = strict.SetChannelPTZTypeOverride("34020000001320000001", 2)
strict.ClearChannelPTZTypeOverride("34020000001320000001")
```

## Firmware-quirk patches

The server carries patches learned from real devices: speculative ACK,
dialog reset, REGISTER source-port rotation, and a long-GOP IDR
watchdog. They activate on detected behavior, not config.

## Conformance

`conformance/` runs a real `device.Server` against a real platform
SIP server on localhost — REGISTER+digest → catalog → keepalive →
INVITE live → byte-exact RTP/PS round-trip → BYE — on every CI run,
including the SIPS (TLS) variant. If you change either role, this
suite arbitrates.

[gosip]: https://github.com/ghettovoice/gosip
