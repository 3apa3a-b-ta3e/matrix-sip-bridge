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
- **0.6.0, field-tested:** `bot_encryption` (the bot in end-to-end encrypted DMs: own device via
  MSC4190, transactions via MSC2409/MSC3202, SQLite store, self-signed), and SIP over TLS
  (`transport: tls`, `;transport=tls` in the bot) to a PBX reached publicly by name with a Let's
  Encrypt certificate, calls both ways.
- **0.7.0, field-tested:** SRTP (SDES) between the PBX and livekit-sip, over TLS only
  (REGISTRATION.md, "SRTP"); calls out and in, `srtp: true` in the log. Needs livekit-sip's trunk
  to the bridge with `media_encryption: SIP_MEDIA_ENCRYPT_ALLOW`, and on Asterisk
  `media_encryption=sdes` + `media_encryption_optimistic=yes` on the extension.
- **0.7.1:** a phone room the user has left is forgotten (the ghost leaves too), and a call in then
  rings in a new room with an invitation; before, it rang in the old room and reached nobody.
- **0.7.2:** a call out hung up from Element right as it was answered reaches the PBX: livekit-sip's
  BYE can be read before its ACK (sipgo reads each request in its own goroutine), and the bridge
  took that for an answer livekit-sip refused, so the PBX kept the call. Also the flaky
  TestSIPCallOut ("the PBX got no BYE").
- **0.8.0:** calls out: early media (a 183 with SDP answers livekit-sip's leg, so ringback and
  announcements are heard; a failure after it hangs up, a hang-up cancels the PBX), and a retry as
  RTP/SAVP after a 488 to the optional SRTP offer (REGISTRATION.md, "Calls out").
- **0.9.0:** DTMF: digits typed in the phone room during a call go to the PBX as SIP INFO
  (REGISTRATION.md, "DTMF").
  Also two crashes found under stress: a REGISTER whose transaction ended without a response (sipgo
  returns neither), and a panic inside sipgo's CANCEL (nil response, v1.7.4, the latest); the SIP
  handlers now recover, so such a fault loses one call, not the bridge.
- **0.10.0** (not field-tested yet): the bot's `call-to <number>`, and LiveKit's room name as
  lk-jwt-service 0.10 derives it (`m.call#room`). With 0.9.0 of the bridge and 0.10 of
  lk-jwt-service every call failed: "update room failed: not found". **Needs lk-jwt-service 0.10+.**

- **0.11.0** (not field-tested yet; tried on a test bench with Synapse 1.165, LiveKit 1.13, livekit-sip
  1.28 and Asterisk 20, over TLS with SRTP: calls both ways with audio, busy, early media, DTMF,
  hang-ups at many moments of the setup, stopping and killing the bridge during a call, Asterisk's
  session timer, upgrading from 0.10.0 with its files):
  - a membership Element publishes again after the phone hung up doesn't redial;
  - hang-ups at any moment of a call's setup end it on both sides, calls nobody is in end after a
    minute, calls end when the bridge stops, leftovers are cleaned up at start;
  - a failed `login` keeps the earlier one; late passwords are deleted too;
  - re-INVITE and UPDATE (REGISTRATION.md, "Changes during a call");
  - `dialling` and `limits`; livekit-sip's INVITEs only for calls the bridge asked for; ARI's password
    in a header.

  **When upgrading:** the limits have defaults (2 calls at a time and 60 calls out an hour per user,
  4 hours a call), and a `trunk_from` entry that isn't an address or a network now stops the bridge.
- **0.12.0** (not field-tested yet; tried on the same bench):
  - a call goes on while another device of the user that joined it is still in it; a device left over
    from an earlier call no longer ends it;
  - digits: those of an edited message aren't sent again, the ghost doesn't repeat them,
    `redact_digits` deletes them, and with two calls at a time they go to the right one; digits with
    no call are left alone;
  - encryption turned on in a phone room moves its calls to a new room;
  - registrations: again at once when the connection to the PBX was closed, or when it stops or starts
    answering; the addresses last known when the name server fails; 423; short lifetimes; the user
    hears of a failure after a minute, also of one from the start; the keepalive goes on meanwhile, and
    comes from the account, so that Asterisk doesn't log it as a stranger's (fail2ban);
  - `rooms.json` and `logins.json` are synced to the disk and keep a backup, which is used if the file
    is damaged; files that can't be saved are logged; all are readable by the bridge's user only.

  **When upgrading:** the address in `appservice.listen` is used now (before, only its port was): if
  it is `127.0.0.1`, or a name, the homeserver has to reach the bridge there. A wrong value or a port
  that is taken stops the bridge.
- **0.13.0** (not field-tested yet; tried on the same bench):
  - ghosts and the bot decline invitations from strangers instead of joining (README, "Who can reach the
    phone numbers");
  - the config is checked as a whole, with `-check-config` to do only that;
  - SRV records and several addresses per server, `sip.calls_from` (REGISTRATION.md, "The server");
  - the caller's number from P-Asserted-Identity and Remote-Party-ID, privacy respected
    (REGISTRATION.md, "The caller's number"), and `number_rules` (README);
  - a call that ends leaves Element at once, also when LiveKit or the PBX is slow to answer;
  - readiness, a `HEALTHCHECK`, metrics, an arm64 image, `-version`;
  - staticcheck, govulncheck and Dependabot; `golang.org/x/net` and `github.com/gobwas/ws` updated for
    known vulnerabilities; tests of the whole bridge over HTTP.

  **When upgrading:** options the bridge doesn't know and values that make no sense now stop it: check
  the config with `-check-config` first. An account whose server is a name without a port now follows
  its SRV records, if there are any; give the port to go on as before.
- **0.14.0** (not field-tested yet; tried on the same bench, except what is marked *):
  - the ghost's call membership lasts an hour and is renewed during the call: a call of more than 4
    hours no longer loses the phone in Element*, and a crash leaves it there for an hour at most;
  - two first calls from a number at once share one phone room, of several rooms the newest is used, and
    a second ghost in a phone room declines;
  - SDP: late offers, answers with all of the offer's lines, offers with and without SRTP, calls
    without usable audio refused before they ring; several digest challenges* (REGISTRATION.md);
  - why a call out failed is taken from the SIP status that LiveKit gives, and the phone room no longer
    gets internal error texts;
  - missed calls notify the user.
- **0.15.0** (not field-tested yet; tried on the same bench):
  - with the token of a double puppeting appservice (`SIPBRIDGE_DOUBLE_PUPPET_TOKEN`), the bridge accepts
    its invitations for the users, so the first call from a new number rings (README, "Ringing for the
    first call"). Without it, nothing changes.
- **0.15.1** (tried on the same bench): Go 1.27, Alpine 3.25 and newer libraries; Go 1.27 is needed to
  build it. Nothing to change when upgrading.
- **0.15.2:** the log says what each TLS server agrees on, to find those that still need P-256 or have no
  post-quantum key exchange (REGISTRATION.md, "TLS"). Nothing to change when upgrading.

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
- **Release:** bump `ARG VERSION` in the Dockerfile, merge, wait for the image workflow on `main`.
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
