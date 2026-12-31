# matrix-sip-bridge

A bridge for the Matrix server that allows voice calls between SIP/RTP and Matrix accounts.

Phone calls in Element (Element Call / MatrixRTC) through a FreePBX/Asterisk PBX, with
[livekit-sip](https://github.com/livekit/sip) as the media gateway. Phone numbers are ghost users
(`@sip_<number>`), and a call is an ordinary Element call in a DM with that ghost:

- **Calls out:** start a DM with `@sip_<number>` (`@sip_star43` dials `*43`) and start a voice call
  there; in registration mode, `call-to <number>` to the bot makes that DM for you. The bridge has LiveKit dial the number through the PBX as the ghost, and Element Call plays
  the phone as a normal call member. The PBX sees the Matrix user's office extension as the caller.
- **Calls in:** the PBX holds a call for a Matrix user's extension in an Asterisk Stasis app
  (ARI). The bridge rings the user in Element from the DM with the caller's number. When the user
  joins, LiveKit calls back into the PBX as the caller's ghost, and the bridge connects the two legs
  in Asterisk. Declined, unanswered or abandoned calls go back to the PBX's dialplan, and the DM
  gets "Missed call from …".

Two ways to reach the PBX: **ARI** (Asterisk holds calls in and the bridge drives it; FreePBX/Asterisk
only, see below) and **registration** (the bridge registers each user's SIP account like a softphone
and joins calls itself; any PBX or SIP provider: [docs/REGISTRATION.md](docs/REGISTRATION.md)). In
registration mode, users can log in with their own SIP account by talking to the bridge bot
(`@sipbot:<domain>`, the registration's `sender_localpart`: `login`, then the server, username and password), if the administrator allows it.

Calls happen in unencrypted rooms only. livekit-sip can't take part in Element Call's end-to-end
encryption, so the bridge moves calls out of encrypted DMs into an unencrypted one.

The design, what was tested and how, and what's still open: [docs/DESIGN.md](docs/DESIGN.md).
The code's layout, building, releases and what's next: [docs/DEVELOPMENT.md](docs/DEVELOPMENT.md).

## What it needs

- **Synapse** with this appservice registered (below), and Element Call on **LiveKit**
  (lk-jwt-service **0.10 or later**: 0.9 names LiveKit's rooms differently, and calls then fail
  with "update room failed: not found"). The bridge uses LiveKit's API key and secret to dial and to watch rooms.
- **livekit-sip** on the same LiveKit, with an **outbound trunk** to the PBX (named in the config).
- **The PBX (Asterisk, tested with FreePBX 14 / Asterisk 14):**
  - a trunk from livekit-sip whose context reads the `X-Matrix-Extension` header (the calling
    user's extension: make it the caller ID);
  - in that context, `PICKUP_PREFIX<n>` (default `*7718` + 6 digits) → `Stasis(<app>,pickup,<n>)`;
  - for each Matrix user's extension, a route to `Stasis(<app>,in,<extension>)`, followed by what
    should happen to calls nobody answered (voicemail, a message);
  - ARI on, with a user for the bridge, reachable from it.

  An example for FreePBX: [docs/FREEPBX.md](docs/FREEPBX.md).

## Configuration

`-config /config/config.yaml` (the image's default):

```yaml
homeserver:
  url: http://synapse:8008          # client-server API
  domain: example.com
appservice:
  listen: 0.0.0.0:29350
  registration: /config/registration.yaml
livekit:
  url: http://livekit:7880          # LiveKit's API
  api_key: matrixrtc                # the secret: SIPBRIDGE_LIVEKIT_SECRET
  service_url: https://rtc.example.com/livekit/jwt   # lk-jwt-service, exactly as Synapse advertises it
  outbound_trunk: freepbx           # livekit-sip outbound trunk name
  ring_seconds: 45                  # how long calls out and calls in ring
ari:                                # optional; without it, calls out only
  url: http://pbx:8088
  user: sip-bridge                  # the password: SIPBRIDGE_ARI_PASSWORD
  app: sip-bridge                   # Stasis app (default sip-bridge)
  pickup_prefix: "*7718"            # (default)
users:                              # who may call, as which extension; calls in to it ring them
  "@alice:example.com": { extension: "201", outside: false }   # outside: may call >6-digit numbers
state_path: /data/rooms.json        # the phone rooms (keep /data on a volume)
```

Environment: `SIPBRIDGE_LIVEKIT_SECRET` (required), `SIPBRIDGE_ARI_PASSWORD` (for calls in; if
it's empty, the bridge still runs and logs that calls in are off).

Registration mode (`pbx.mode: register`) replaces `ari` with a `sip` section and, for logins
through the bot, `logins_allowed`, `servers_allowed` and `SIPBRIDGE_CREDENTIALS_KEY`:
[docs/REGISTRATION.md](docs/REGISTRATION.md#config).

Appservice registration (Synapse's `app_service_config_files`; the same file is mounted for the
bridge):

```yaml
id: sip-bridge
url: http://matrix-sip-bridge:29350
as_token: <random>
hs_token: <random>
sender_localpart: sipbot            # the bot (logins in registration mode)
rate_limited: false
namespaces:
  users:
  - exclusive: true
    regex: '@sip_.*:example\.com'
```

Element Web needs `element_call.use_exclusively: true` (Element X works as is). Element Desktop
needs the same in its local `config.json`, or it starts legacy 1:1 calls that never reach LiveKit.

## Image and releases

`ghcr.io/<owner>/matrix-sip-bridge:<version>` (amd64). `.github/workflows/image.yml` builds
it on every PR and pushes from `main` once per version: to release, bump `ARG VERSION` in the
`Dockerfile`. A merge that doesn't bump it pushes nothing, so a deployed tag never changes. The
build runs `go vet` and the tests; `.github/workflows/ci.yml` also runs them with the race detector.

Use a version tag rather than `latest` where you deploy it.

## Development

```bash
go test -tags goolm -race ./...
```

The tests drive the call logic (`calls.go`, `inbound.go`) through fakes of Matrix, LiveKit and
ARI; `main.go`, `matrix.go`, `livekit.go` and `ari.go` are the thin real clients.

## Acknowledgements

Claude Code was very helpful making this.

## License

AGPL-3.0-or-later. See [LICENSE](LICENSE).
