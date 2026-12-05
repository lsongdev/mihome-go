# WoT HTTP adapter

Enable automatic export in the gateway configuration:

```yaml
wot:
  enabled: true
  gateway_id: mihome
  listen: 192.168.1.101:8444
  origin: https://192.168.1.101:8444
  tls_cert: certs/mi.pem
  tls_key: certs/mi-key.pem
  expose_all: true
  # Optional, deny selected DIDs:
  exclude_devices: []
```

All owned devices with a supported MIoT specification are eligible, including
devices added later. Shared-home devices are excluded. Alternatively, omit
`expose_all` and specify only allowed device IDs:

```yaml
  devices:
    - did: "12345679"
```

Choose exactly one mode. Exclusions are only available in all-device mode.
No manual type, property mapping or HomeKit profile is required. The former
`plugs`, `type` and `properties` settings have been removed.

The gateway's existing API token is required on every WoT request over TLS.
Choose a stable gateway ID and configure the public HTTPS origin explicitly.
The certificate must match that origin. Do not expose this port to the public
Internet: the token grants access to the selected devices.

Authenticated GET /things returns a JSON-LD TD array with a self link per
Thing. The management panel can synchronize this collection with one trusted
gateway configuration. The adapter derives stable opaque IDs and
s<siid>-p<piid> properties, s<siid>-e<eiid> events, native semantic URNs,
types, units, ranges, enums and access flags from MIoT specifications.
Readable notifying properties expose SSE. Writes to readable properties wait
for matching readback; write-only writes report API acceptance.

The native owned-device inventory is checked on access and every 30 seconds
while running, using the existing native cache. Removed or no longer owned
devices are withdrawn; active requests and streams are canceled. An
unavailable inventory fails closed. Unknown formats and unsupported
affordances are not invented. Temporary spec failures produce an
X-WoT-Skipped header; an unsupported device with no convertible affordances
is omitted. Actions and observation-only properties remain pending.
