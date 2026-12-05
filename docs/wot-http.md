# MIoT WoT HTTP exporter

The exporter starts disabled. It supports explicitly allowed outlets from
owned homes. The device specification must identify the configured service
and property as a standard outlet with a boolean `on` property that supports
read, write and notify. Shared devices and other properties stay outside
the exporter.

Add a WoT section to the gateway YAML and configure the existing OAuth
event stream using `events.oauth_client_id`. Complete that authorization
through the native gateway before using live observations.

```yaml
wot:
  enabled: true
  gateway_id: mi-home
  listen: 127.0.0.1:8444
  origin: https://127.0.0.1:8444
  tls_cert: certs/mi.pem
  tls_key: certs/mi-key.pem
  plugs:
    - did: "12345678"
      siid: 2
      piid: 1
```

Use a stable gateway ID. Replace the example DID, SIID and PIID with values
from the device and its specification. Resolve certificate and key paths
from the data directory, and use a client-trusted certificate valid for the
advertised origin. Send the existing gateway API token as
`Authorization: Bearer …` for all WoT requests.

Consume the Thing Description at `/things/12345678`. The TD ID combines the
gateway ID hash and device ID. The TD supplies the forms for reading,
writing and observing the boolean `on` property. Writes succeed after a
matching property readback. A failed readback may follow a successful
device write. SSE forwards the matching device's realtime MIoT property
reports. On stream reconnect, read the property again to recover changes
made during the gap.

The simulated MIoT test uses loopback TLS and the native event pipeline:

```sh
go test -race ./wot -run '^TestMIoTWoTConsumer$' -count=10
```

The WoT adapter uses the public SDK tag `v0.1.0`.

## Explicit capability profile

New device entries identify one owned device and explicitly allow each
property by its native MIoT service and property numbers.

```yaml
wot:
  # Retain the existing TLS and listener settings.
  devices:
    - did: "12345679"
      type: light
      properties:
        on: {siid: 2, piid: 1}
        brightness: {siid: 2, piid: 2}
    - did: "12345680"
      type: sensor
      properties:
        temperature: {siid: 3, piid: 1}
        humidity: {siid: 3, piid: 2}
```

The exporter checks the current device specification, service, property,
format, access and units. A missing or incompatible configured property
keeps the entry unavailable. A compatible property with no valid readback
returns an error. The shared profile uses percent for brightness and
relative humidity, degrees Celsius for temperature, and true for a closed
contact. Sensor properties are read-only.

- Control types are `light`, `switch` and `outlet` with a matching device
  and service type and a readable, writable, notifying boolean `on`.
- Light brightness must use percentage with a one-percent step and native
  range 0–100 or 1–100. A native minimum of 1 rejects a requested zero.
  Writes verify the normalized whole percent against device readback.
- The environment service must declare Celsius temperature or percentage
  relative humidity with read and notify access.
- Contact supports a door state or contact state enum on a door/window or
  contact sensor service when the specification labels 0 as Closed (or
  Close) and 1 as Open. Reversed or unlabelled enums, event-only sensors,
  and vendor-specific formats are outside this profile.

New entries advertise an explicit type such as `urn:wot-homekit:light`.
Compute the opaque URL key as SHA-256 hex of
`<gateway-id-sha256-hex>:<did>` and use it under `/things/`. The TD ID is
derived from the same inputs. The TD and its forms for new entries omit
DID, SIID, and PIID. Existing `plugs` retain their original URLs and IDs.
Leave existing paired entries in that section to retain their identities.

## Automatic native description (recommended)

For an owned device, authorize its DID only:

```yaml
wot:
  # Retain the TLS, gateway ID and listener settings above.
  devices:
    - did: "12345679"
```

Omit `type` and `properties`. The adapter lazily derives the TD from the
current MIoT specification when the device is requested, using the existing
opaque URL key. The TD uses native MIoT URNs and stable `s<siid>-p<piid>`
property names, native types, units, range, enum and access flags. Readable
notifying properties expose SSE; native events use `s<siid>-e<eiid>` and
retain raw arguments. Device eligibility is checked using the native cache;
a changed spec replaces the Thing, canceling active streams. Readable writes
verify readback; write-only writes report API acceptance only. Unsupported
formats, notify-only properties and nonrepresentable write step constraints
are skipped or read-only. Actions and directory registration remain pending.
Existing explicit profiles remain opt-in for already paired devices; do not
mix them with automatic entries for the same DID.

Authenticated `GET /things` returns a TD array with a `rel: self` link for
each eligible Thing. The `X-WoT-Skipped` response header counts configured
entries that could not be described; do not treat an incomplete list as
proof of removal. This is a read-only gateway collection, not a writable TDD.
