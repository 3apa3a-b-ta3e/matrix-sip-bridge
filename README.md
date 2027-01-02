# matrix-sip-bridge

A bridge for the Matrix server that allows voice calls between SIP/RTP and Matrix accounts.

Phone calls in Element (Element Call / MatrixRTC) through a FreePBX/Asterisk PBX, with
[livekit-sip](https://github.com/livekit/sip) as the media gateway. Phone numbers are ghost users
(`@sip_<number>`), and a call is an ordinary Element call in a DM with that ghost:

- **Calls out:** start a DM with `@sip_<number>` (`@sip_star43` dials `*43`) and start a voice call
  there; in registration mode, `call-to <number>` to the bot makes that DM for you. The bridge has LiveKit dial the number through the PBX as the ghost, and Element Call plays
  the phone as a normal call member. The PBX sees the Matrix user's office extension as the caller. If
  nobody answers, the DM says why in plain words (busy, no answer, number not found); the details are in
  the bridge's log.
- **Calls in:** the PBX holds a call for a Matrix user's extension in an Asterisk Stasis app
  (ARI). The bridge rings the user in Element from the DM with the caller's number. When the user
  joins, LiveKit calls back into the PBX as the caller's ghost, and the bridge connects the two legs
  in Asterisk. Declined, unanswered or abandoned calls go back to the PBX's dialplan, and the DM
  gets "Missed call from …", which notifies the user.

Two ways to reach the PBX: **ARI** (Asterisk holds calls in and the bridge drives it; FreePBX/Asterisk
only, see below) and **registration** (the bridge registers each user's SIP account like a softphone
and joins calls itself; any PBX or SIP provider: [docs/REGISTRATION.md](docs/REGISTRATION.md)). In
registration mode, users can log in with their own SIP account by talking to the bridge bot
(`@sipbot:<domain>`, the registration's `sender_localpart`: `login`, then the server, username and password), if the administrator allows it.

Calls happen in unencrypted rooms only. livekit-sip can't take part in Element Call's end-to-end
encryption, so the bridge moves calls out of encrypted DMs into an unencrypted one.

**To try it:** [example/](example/README.md) is a quick start with a `docker-compose.yml` for everything: a
homeserver, Element, Element Call's servers and the bridge, which then logs in to your SIP account.

The design, what was tested and how, and what's still open: [docs/DESIGN.md](docs/DESIGN.md).
The code's layout, building, releases and what's next: [docs/DEVELOPMENT.md](docs/DEVELOPMENT.md).
What has changed: [CHANGELOG.md](CHANGELOG.md). Security problems: please report them privately, as
[SECURITY.md](SECURITY.md) says.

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
  listen: 0.0.0.0:29350             # address and port for the homeserver's events
  registration: /config/registration.yaml
livekit:
  url: http://livekit:7880          # LiveKit's API
  api_key: matrixrtc                # the secret: SIPBRIDGE_LIVEKIT_SECRET
  service_url: https://rtc.example.com/livekit/jwt   # lk-jwt-service, exactly as Synapse advertises it
  outbound_trunk: freepbx           # livekit-sip outbound trunk name
  ring_seconds: 45                  # how long calls out and calls in ring
ari:                                # optional; without it, calls out only
  url: http://pbx:8088              # https if anything but the bridge can see this traffic
  user: sip-bridge                  # the password: SIPBRIDGE_ARI_PASSWORD
  app: sip-bridge                   # Stasis app (default sip-bridge)
  pickup_prefix: "*7718"            # (default)
users:                              # who may call, as which extension; calls in to it ring them
  "@alice:example.com": { extension: "201", outside: false }   # outside: may call >6-digit numbers
dialling:                           # optional, see "What may be dialled"
  deny: [ "^00", "^1900" ]
limits:                             # optional; these are the defaults
  max_concurrent: 2                 # calls at the same time, per user
  max_per_hour: 60                  # calls out started in an hour, per user
  max_total: 0                      # calls at the same time, all users (0: no limit)
  max_minutes: 240                  # the length of a call, both ways
redact_digits: false                # true: delete digits typed during a call once they are sent
number_rules: []                    # optional, see "How numbers are written"
metrics:                            # optional, see "Monitoring"
  listen: 127.0.0.1:9350
state_path: /data/rooms.json        # the phone rooms (keep /data on a volume)
```

Environment: `SIPBRIDGE_LIVEKIT_SECRET` (required), `SIPBRIDGE_ARI_PASSWORD` (for calls in; if
it's empty, the bridge still runs and logs that calls in are off), `SIPBRIDGE_DOUBLE_PUPPET_TOKEN` (optional,
see "Ringing for the first call").

Registration mode (`pbx.mode: register`) replaces `ari` with a `sip` section and, for logins
through the bot, `logins_allowed`, `servers_allowed` and `SIPBRIDGE_CREDENTIALS_KEY`:
[docs/REGISTRATION.md](docs/REGISTRATION.md#config).

**Checking a config:** `sip-bridge -check-config -config config.yaml` lists everything that's wrong
with the file and exits with 1; secrets missing in the environment are only mentioned. The bridge
checks the same at start, and stops at an option it doesn't know (a typo) or a value that makes no
sense:

```bash
docker run --rm -v "$PWD/config.yaml:/config/config.yaml:ro" ghcr.io/3apa3a-b-ta3e/matrix-sip-bridge:<version> -check-config
```

### What may be dialled

The PBX's own routes and permissions are the real limit. These settings are there so that a
compromised Matrix account, or a client gone wrong, can't use all of them:

- **`outside: true`** (per user) allows numbers longer than 6 digits. Everyone else can call
  extensions and feature codes only.
- **`dialling.allow` and `dialling.deny`**, for everyone, and **`allow` and `deny`** in a user's entry
  under `users`: regular expressions over the number as it is dialled (digits, a leading `*` for
  feature codes, no `+`). An `allow` pattern has to match the whole number. A `deny` pattern matches
  anywhere in it, so anchor it with `^` for a prefix.
  1. A number that any `deny` matches, the global ones or the user's, is refused.
  2. A user with an `allow` list of their own may call what it matches and nothing else, whatever
     `outside` and the global `allow` say.
  3. For the others, the number has to match the global `allow`, if there is one, and outside
     numbers need `outside: true`.
- **`limits`** end what gets through anyway. `0` means no limit; leaving one out means the default.
  A call longer than `max_minutes` is hung up.

```yaml
dialling:
  deny: [ "^\\*7", "^00" ]                    # call forwarding codes, international numbers
users:
  "@alice:example.com": { extension: "201", outside: true }
  "@lobby:example.com": { extension: "202", allow: [ "2\\d\\d", "\\*43" ] }   # extensions 2xx and the echo test
```

A pattern that isn't a valid regular expression, or a `deny` that matches everything, stops the
bridge at start. A refused call gets a notice in the phone room.

### How numbers are written

The same phone can arrive as `+49 30 1234567`, `0301234567` or `0049301234567`, depending on the PBX or
provider. Each would get a phone room of its own, and some can't be called back as they are.
`number_rules` rewrites callers' numbers, and those given to the bot's `call-to`, before the room is
looked up. `from` is a regular expression that has to match the whole number (without spaces, dashes and
brackets; a leading `+` is kept), `to` is the result, with `$1` for the first group. The first rule that
matches is used.

```yaml
number_rules:
  - { from: "\\+49(\\d+)", to: "0$1" }       # +49 30 … is 030 …
  - { from: "\\+(\\d+)", to: "00$1" }        # other countries
```

Rooms made before a rule was added stay as they are.

### Ringing for the first call

Element only rings in rooms that the user has joined. A call from a new number needs a new room, so by
default the user gets an invitation, and only the next call from that number rings.

With **double puppeting**, the bridge accepts its own invitation for the user and marks the room as their
direct chat, and the first call rings like any other. It needs the token of a second appservice, which may
act as the users of the homeserver. If you have one for the mautrix bridges
([their guide](https://docs.mau.fi/bridges/general/double-puppeting.html)), use its `as_token`. Otherwise,
register one:

```yaml
id: doublepuppet
url: null                           # the homeserver sends it nothing
as_token: <random>                  # SIPBRIDGE_DOUBLE_PUPPET_TOKEN
hs_token: <random>
sender_localpart: <random>
rate_limited: false
namespaces:
  users:
  - exclusive: false
    regex: '@.*:example\.com'
```

**Whoever has this token can act as any user of the homeserver,** so keep it as safe as an
administrator's password. The bridge uses it to join phone rooms and to change `m.direct`, and for nothing
else. To allow less, name only the users with phone calls in the `regex`. Don't add the users to the
bridge's own registration: the homeserver would then send it the events of all their rooms.

If accepting fails, the user gets the invitation as before, and the log says why.

### Who can reach the phone numbers

Any Matrix user who can reach your homeserver, over federation too, can invite a ghost. A ghost only
joins rooms of users who may call: those under `users`, and those whom `logins_allowed` lets log in.
It declines every other invitation, and the bot does the same.

### Monitoring

- **Health:** `GET /_matrix/mau/ready` on `appservice.listen` answers 200 when the bot is set up and the
  homeserver and LiveKit answer (asked every 30 seconds), and else 503 with the reason. The image has a
  `HEALTHCHECK` that asks it with `sip-bridge -healthcheck`; it reads the config at the default path, so
  with another `-config`, set the health check's too. SIP accounts that aren't registered don't make the
  bridge unhealthy: their users are told by the bot, and the metrics count them.
- **Metrics** for Prometheus: `GET /metrics` on `metrics.listen`, which has no password, so don't
  publish that port. No label names a user or a number.

| Metric | What |
|---|---|
| `sipbridge_calls_total{direction,result}` | ended calls: `answered`, `no_answer`, `busy`, `cancelled`, `declined`, `refused`, `not_found`, `failed` |
| `sipbridge_calls_active` | calls going on, ringing ones included |
| `sipbridge_call_seconds_total{direction}` | how long answered calls lasted |
| `sipbridge_answer_seconds{direction}` | how long it took until calls were answered (histogram) |
| `sipbridge_accounts`, `sipbridge_accounts_registered` | SIP accounts, and those registered now |
| `sipbridge_info{version}` | the version |

### Restarts

Calls end when the bridge stops: nobody could hang them up otherwise. Ending them and
unregistering takes up to about 9 seconds, so don't set the container's stop timeout below Docker's
default of 10 s. After a crash, what was left behind is cleaned up at the next start: phones still in LiveKit's rooms, ghosts
still shown in calls, and (ARI) channels no call knows. In registration mode, the PBX's side of a call
that was up during a crash can't be ended by the bridge any more: the PBX ends it when its RTP timeout
runs out (Asterisk: `rtp_timeout` on the endpoint), so set one.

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

`ghcr.io/3apa3a-b-ta3e/matrix-sip-bridge:<version>` (amd64 and arm64). Every version is also a
[release](https://github.com/3apa3a-b-ta3e/matrix-sip-bridge/releases), which says what's new and what to do when
upgrading.

`.github/workflows/image.yml` builds the image on every PR, and on `main` pushes it and makes the release, once
per version: to release, bump `ARG VERSION` in the `Dockerfile` and add the version to `CHANGELOG.md`. A merge
that doesn't bump it pushes nothing, so a deployed tag never changes. The build runs `go vet` and the tests;
`.github/workflows/ci.yml` also runs staticcheck, and the tests with the race detector, and
`vulnerabilities.yml` looks for known vulnerabilities every week.

Use a version tag rather than `latest` where you deploy it.

## Development

```bash
go test -tags goolm -race ./...
```

The tests drive the call logic (`calls.go`, `inbound.go`) through fakes of Matrix, LiveKit and
the PBX, registration mode with real SIP on loopback, and the whole bridge (`main.go`, `matrix.go`,
`livekit.go`, `ari.go`) against servers that speak their HTTP APIs.

## Acknowledgements

Claude Code was very helpful making this.

## License

AGPL-3.0-or-later. See [LICENSE](LICENSE).
