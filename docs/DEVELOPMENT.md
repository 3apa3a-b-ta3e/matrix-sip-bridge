# Development

How the code is laid out, how to build, test and release it, what has been field-tested, and what's
next. The design is in [DESIGN.md](DESIGN.md) (ARI mode, the ringing, what was tested) and
[REGISTRATION.md](REGISTRATION.md) (registration mode, the bot, TLS, encryption).

## What works (field-tested against FreePBX 14 / Asterisk 14, Element Web and Element X iOS)

- **Calls out:** a DM with `@sip_<number>` (`@sip_star43` dials `*43`), a voice call there; the
  phone is an Element Call member. Encrypted DMs are moved to an unencrypted phone room.
- **Calls in:** Element rings (full-screen on a locked iPhone in a DM), decline, missed-call
  notices; answering joins the call to LiveKit.
- **Two PBX modes:**
  - `ari` (FreePBX/Asterisk only): Stasis holds calls in; LiveKit dials through a PBX trunk.
  - `register` (any PBX): the bridge registers users' SIP accounts like a softphone behind NAT,
    joins calls in itself (B2BUA, SDP join, G.722 preferred) and places calls out from the
    account (digest answered by the bridge). The PBX needs no trunk for livekit-sip.
- **The bot** (`sender_localpart`, e.g. `@sipbot`): `login` (server, username, password; the
  password message redacted), `status`, `logout`, `relogin`, `cancel`. HA1 stored AES-GCM
  encrypted (`SIPBRIDGE_CREDENTIALS_KEY`); `logins_allowed` / `servers_allowed`; notices when a
  registration fails and recovers. Verified live: login over UDP, then calls both ways.
- **Since 0.6.0:** the bot in encrypted DMs, SIP over TLS to a PBX reached publicly by name with a Let's Encrypt
  certificate, and SRTP over it, with calls both ways (`srtp: true` in the log).

What each version brought, and how far it was tried, is in [CHANGELOG.md](../CHANGELOG.md).

## Code map

| File | What |
|---|---|
| `main.go` | wiring: config, appservice, LiveKit, the PBX mode, the bot, event handlers |
| `config.go` | the YAML config and its checks; env secrets |
| `calls.go`, `inbound.go` | the call logic (Bridge): calls out, calls in, ringing, decline, hang-ups |
| `matrix.go`, `matrixrtc.go` | Matrix side (asMatrix, botMX with encryption), MatrixRTC membership |
| `puppet.go` | double puppeting: accepting the ghosts' invitations for the users |
| `livekit.go` | LiveKit: dial (with the X-Matrix-* headers), presence, removal |
| `ari.go` | ARI mode: Asterisk's REST + websocket |
| `sippbx.go` | registration mode: listener, accounts, REGISTER/keepalive, calls in, the pickup leg |
| `sipserver.go` | registration mode: where a server is (SRV, failover), where calls in are taken from |
| `callerid.go` | the caller's number and name, `number_rules` |
| `sipout.go` | registration mode: calls out (B2BUA towards the PBX) |
| `sdpjoin.go` | the SDP join for calls in, SRTP keys (both directions) |
| `reinvite.go` | registration mode: changes during a call (re-INVITE, UPDATE), requests in a dialog |
| `cleanup.go` | ending calls at stop, clearing leftovers at start, catching up after a lost ARI connection |
| `dialrules.go` | what may be dialled, limits |
| `health.go`, `metrics.go` | readiness and the image's health check, numbers for Prometheus |
| `queue.go` | Matrix events in order, one queue per room |
| `dtmf.go` | DTMF: digits typed in a phone room during a call, sent as SIP INFO |
| `sipcred.go`, `siplogin.go`, `siptls.go` | digest (password or HA1), logins at runtime, TLS config |
| `bot.go`, `logins.go`, `allow.go` | the bot's dialogue, the encrypted login store, allowlists |
| `botcrypto.go` | the bot's end-to-end encryption |
| `state.go`, `statefile.go`, `number.go` | phone rooms (rooms.json), how state files are written, number ↔ ghost |

Tests run everything against fakes: fake Matrix and LiveKit for the call logic, and real SIP on
loopback (a fake PBX with digest auth, a fake livekit-sip; UDP, TCP, TLS with a test CA) for
registration mode. `main_test.go` runs the whole bridge against a homeserver and a LiveKit that speak
HTTP.

## Build, test, release

- **Always `-tags goolm`** (mautrix's pure-Go olm; the image is built without cgo):
  `GOFLAGS=-tags=goolm go test -race ./...`. The Dockerfile and CI set it.
- CI (`ci.yml`): gofmt, vet, staticcheck, `go test -race`. `vulnerabilities.yml`: govulncheck every week
  and when the dependencies change (where vuln.go.dev isn't reachable:
  `govulncheck -db https://storage.googleapis.com/go-vulndb ./...`). `image.yml` builds on every PR and pushes
  `ghcr.io/<owner>/matrix-sip-bridge:<VERSION>` from `main` once per version.
- **Release:** bump `ARG VERSION` in the Dockerfile, add a section for it to `CHANGELOG.md` (CI insists on it),
  and merge. On `main`, `image.yml` then pushes the image and makes the GitHub release `v<VERSION>` with that
  section as its text.
- The **quick start** (`example/`) is checked by `TestExample`: the bridge takes its config, and the addresses
  that depend on each other match. Try it for real after larger changes there.
- The workflows name **GitHub actions by commit**, as a tag can be moved to other code. Dependabot updates
  the commit and the version behind it.
- Merge only when the PR's own checks pass (if a timing test fails, look before
  re-running).

## Lessons from the field (also in REGISTRATION.md)

- Asterisk identifies by source IP before username: a trunk whose `identify` matches the bridge's
  address swallows its REGISTERs (404). Registration mode needs no such trunk.
- Rooms v12: the creator must not appear in the power levels' `users` (createRoom 400).
- The homeserver may restart with the bridge: the bot's registration and crypto setup retry
  every 30 s.
- livekit-sip's first request after a LiveKit restart can fail ("no response from servers"):
  the dial is retried.
- An empty `users` is valid when bot logins are on (0.5.3).

## Lessons from the field: TLS to Asterisk 14

- FreePBX's TLS method "default" is TLS 1.0 only on Asterisk 14; the bridge (Go) needs TLS 1.2:
  method `sslv23` negotiates it.
- Asterisk sends the chain its `cert_file` holds: key + certificate alone leaves out the
  intermediate, which Go doesn't fetch, so the certificate check fails.

## Next (rough order)

The open issues on GitHub are the full list. To try with real devices first:

1. **Changes during a call:** a call longer than the PBX's session timer (Asterisk: 1800 s by default
   if timers are on), and hold/resume from a desk phone.
2. **Field-test 0.8.0's early media** with a carrier announcement (an unreachable mobile number).
3. **Field-test DTMF** (0.9.0) with a menu (voicemail `*97`, an IVR).
4. **Several logins**: more than one user, and one user on two PBXs (today: one login per user).
5. ARI mode and registration mode side by side (not needed so far).
