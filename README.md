# mihome-go

```go
package main

import (
  "log"
  "os"

  "github.com/lsongdev/mihome-go/mihome"
)

func main() {
  client := mihome.NewClient(
    os.Getenv("MI_USERNAME"),
    os.Getenv("MI_PASSWORD"),
  )
  // Optional: keep the device id and tokens between runs.
  client.TokenPath = "/path/to/.mi.token"
```

#### Web panel and HTTP API

`cmd` serves the web panel at `/` and the JSON API at `/api/`. It needs Node.js
once, to install the browser dependencies that Go embeds in the binary.

```sh
make deps
go run ./cmd              # data directory: the current directory
go run ./cmd -d /var/lib/mihome
```

The data directory holds everything the service keeps:

| File | Content |
| --- | --- |
| `config.yaml` | Configuration, required. [`config.yaml`](./config.yaml) is a sample |
| `.env` | Optional environment variables, such as the secrets below |
| `mihome.db` | SQLite cache. It can be deleted at any time |
| `mi.token` | Login state: device id and tokens. Deleting it means a new login, which may ask for a security verification |

[`deploy/mihome.service`](./deploy/mihome.service) runs it as a system service.

#### Management panel sign-in

Set `MI_API_TOKEN` (or `api.token`) to enable the panel's sign-in page.
Enter the existing API token on the page. The browser uses a same-site session
cookie for the panel, API and SSE. Token sign-in also accepts same-origin HTTP for loopback, private addresses, and local domains such as `.lan`, `.local`, and `.home.arpa`. HTTP does not encrypt tokens or sessions: use it only on trusted networks. Other hosts and OIDC sign-in require HTTPS. Scripts can continue to use `Authorization: Bearer <token>` or
HTTP Basic with any username and the token as the password. Without a token or
an adapter, the listener and requests are restricted to loopback.

To use an OIDC identity provider with S256 PKCE, configure the adapter:

```yaml
api:
  listen: 127.0.0.1:8080
  auth:
    adapter: oidc
    public_url: https://mihome.example.com
    issuer: https://identity.example.com
    client_id: mihome-panel
    client_secret_env: MI_OIDC_CLIENT_SECRET
    allowed_subjects: ["<OIDC sub>"]
```

Register a confidential client with a callback of `public_url` plus
`/auth/callback`. Supply the client secret in the named environment variable
and list the exact `sub` values the provider issues to this client. The HTTPS
reverse proxy must preserve the browser's `Host` and omit callback query
strings from access logs. Invalid configuration or discovery fails startup.
If the provider rejects sign-in, the panel shows an error.

OIDC mode requires a panel session for API and SSE access and disables the
existing Basic/Bearer token credentials. Unauthenticated API and SSE requests
return JSON `401`. Only browser page navigation redirects to sign-in. The
logout button revokes the local session and closes its active SSE streams.
Sessions end at restart or after at most eight hours. OIDC sessions also end
when their ID token expires. Signing in again uses the identity provider's
existing session. `/healthz` remains public.

#### Xiaomi account sign-in

Set `MI_USERNAME` and `MI_PASSWORD` in `.env` or the environment for Xiaomi
cloud access. If Xiaomi asks for a security verification, the panel links to
the page that does it. The **账号登录** page (`/#/login`) can explicitly log in
again and save fresh Xiaomi account tokens. Leave the password blank to use the
configured password, or enter a new password kept in memory only. Complete any
security verification and retry on this page. A failed login leaves the
previous token file intact. The displayed saved state does not guarantee that
Xiaomi still accepts the token.

`GET /api/login` returns the configured account and whether credentials are saved;
`POST /api/login` accepts `{"password":"..."}` (or `{}` for the configured password),
logs in again and atomically saves `mi.token` with owner-only permissions. These
routes require the same panel authentication as every other API route and never
return tokens. This login is separate from the OAuth login for realtime events.

Device pages generate their controls from the MIoT specification named by the
device's `spec_type`. `spec.language` selects the translation language (default
`zh_cn`); `MI_SPEC_LANGUAGE` overrides it. Set `spec.language_env` to another
variable name, or `""` to disable the environment override. Use keys from the
MIoT translation JSON, such as `zh_cn`, `zh_tw` or `en`. Missing translations or
a failed translation request leave the original specification descriptions in
place. Restart after changing the configuration. The database caches the original
specification and complete translation JSON separately, shared by all languages;
the UI builds display names from them without changing either document. Writing to locks and
heating appliances, and running any action, asks for confirmation first.

Speaker pages use the same specification-based controls for volume, playback and
text-to-speech when available. Only declared actions are shown, and properties
that only support notifications are not polled. Speakers without these MIoT
capabilities retain the MiNA controls.

Homes, devices and speakers are cached for `cache.devices_ttl` (1 minute), and
specifications for `cache.spec_ttl` (30 days). Add `?refresh=1` to bypass the cache
of `/api/homes`, `/api/speakers`, `/api/devices/{did}` and
`/api/devices/{did}/spec`. Property values, player
status and conversations are always live.

#### Camera video

Device pages of cameras can play live video, using the packages of
[go2rtc](https://github.com/AlexxIT/go2rtc) and the account's login, with nothing
else to install or configure. `GET /api/devices/{did}/stream` answers fragmented
MP4; viewers of a camera share one connection, which closes with the last of them.

Getting the keys for a connection needs the internet, but the video itself comes
over the LAN, so the service must be able to reach the camera. Many cameras send
H.265, which plays only in browsers that can decode it.

#### Realtime events

Device changes arrive through Xiaomi's cloud MQTT broker, the same one its Home
Assistant integration uses, so state updates on the panel without polling. To turn
them on, set `events.oauth_client_id` in `config.yaml` and log in once on the panel's
events page. This login is separate from the password: it uses OAuth tokens, kept in
`mi.token` and renewed automatically.

This is unofficial. Xiaomi licenses that integration and its cloud interfaces only for
non-commercial use with Home Assistant, not for other software, and may change or block
them at any time. Decide for yourself whether to use it; the rest of the panel does
not need it.

`GET /api/events` is a Server-Sent Events stream of
`{"seq","time","type","device_id","data"}`, the same shape as zigbee-go. It resumes with
`Last-Event-ID` or `?after=<seq>`, and only new events are sent without either. The last
1024 events are kept in memory.

| Type | Data |
| --- | --- |
| `device.property_changed` | `siid`, `piid`, `value` |
| `device.event` | `siid`, `eiid`, `arguments` |
| `device.availability_changed` | `online` |
| `stream.connected`, `stream.disconnected` | Changes during an outage are not delivered, so read state again after `stream.connected` |

| Route | Description |
| --- | --- |
| `GET /api/homes` | Homes, including shared ones, with their devices |
| `GET /api/devices/{did}` | One device and its home |
| `GET /api/devices/{did}/spec` | Original `{spec, translations, language}` documents and selected UI language, or `null` if no spec; `translations` is `null` when unavailable |
| `GET /api/devices/{did}/props?iid=2.1` | Read MIoT properties |
| `PUT /api/devices/{did}/props` | Write a property: `{"siid","piid","value"}` |
| `POST /api/devices/{did}/actions` | Run an action: `{"siid","aiid","in"}` |
| `GET /api/events` | Realtime events, as above |
| `GET /api/events/status` | Whether events are on, logged in and connected |
| `GET /api/oauth` | The login page for events |
| `POST /api/oauth` | Finish the login: `{"url":"<address redirected to>"}` |
| `GET /api/speakers` | Speakers |
| `GET /api/speakers/{id}` | One speaker |
| `GET /api/speakers/{id}/conversations?limit=50` | Conversation records |
| `GET /api/speakers/{id}/player` | Player status |
| `POST /api/speakers/{id}/player` | `{"action":"play"\|"pause"\|"stop"}` |
| `PUT /api/speakers/{id}/volume` | `{"volume":0-100}` |
| `POST /api/speakers/{id}/tts` | `{"text":"..."}` |

The API never returns the local control tokens of devices, nor their MAC or IP
addresses. Errors from the Xiaomi cloud are answered with status 502.

*[[repo]/mihome/miio.go](./mihome/miio.go)*

#### MiioRequest

+ HomeRequest
+ [HomeList](#homelist)
+ HomeDevices
+ [HomeDeviceList](#homedevicelist)
+ HomeGetProps
+ HomeSetProps

#### HomeList

Lists every home, including the ones shared with the account, and their devices.
`ListMinaDevices` only returns speakers, and `HomeDeviceList` only returns the
devices owned by the account.

```go
homes, err := client.HomeList()
if err != nil {
  log.Fatal(err)
}
for _, home := range homes {
  devices, err := client.HomeDevices(home)
  if err != nil {
    log.Fatal(err)
  }
  log.Println(home.Name, home.Shared, len(devices))
}
```

#### HomeDeviceList

```go
devices, err := client.HomeDeviceList(&mihome.DeviceListFilter{
  ShowVirtualModel: true,
  ShowHuamiDevices: 1,
})
if err != nil {
  log.Fatal(err)
}
for _, device := range devices {
  log.Println(device.Name, device.Model, device.Did, device.Token)
}
```

*[[repo]/mihome/miot.go](./mihome/miot.go)*

+ MiotGetProps
+ MiotSetProps
+ [MiotAction](#miotaction)

#### MiotAction

<https://miot-spec.org/miot-spec-v2/instances?status=all>

```go
func (c *Client) Speak(did, text string) (H, error) {
  return c.MiotAction(did, []int{5, 1}, []any{text})
}

func (c *Client) WakeUp(did string) (H, error) {
  return c.MiotAction(did, []int{5, 2}, []any{})
}

func (c *Client) PlayRadio(did string) (H, error) {
  return c.MiotAction(did, []int{5, 3}, []any{})
}

func (c *Client) PlayMusic(did string) (H, error) {
  return c.MiotAction(did, []int{5, 4}, []any{})
}
```

*[[repo]/mihome/mina.go](./mihome/mina.go)*

+ MinaRequest
+ [ListMinaDevices](#listminadevices)
+ [RemoteUbusCall](#remoteubuscall)

#### ListMinaDevices

```go
devices, _ := client.ListMinaDevices(1)
for _, device := range devices {
  log.Println(device.Name, device.DeviceID)
}
```

#### RemoteUbusCall

```go
func (c *Client) TextToSpeech(deviceId, text string) (out H, err error) {
  out = make(map[string]any)
  err = c.RemoteUbusCall(deviceId, "mibrain.text_to_speech", H{"text": text}, out)
  return
}
```

```go
did := "f1801b9f-0034-4153-bbf6-6b6453668c26"
client.PlayerSetVolume(did, 30)
resp, err := client.TextToSpeech(did, "你好，我是小爱")
if err != nil {
  log.Fatal(err)
}
log.Println(resp)
```
