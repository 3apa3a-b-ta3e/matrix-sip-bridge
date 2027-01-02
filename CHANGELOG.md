# Changelog

The newest version is at the top. Each version is a
[release](https://github.com/3apa3a-b-ta3e/matrix-sip-bridge/releases) and an image,
`ghcr.io/3apa3a-b-ta3e/matrix-sip-bridge:<version>`. When you skip versions, read **When upgrading** of all of
them.

Most of this was tried on a test bench with real servers (Synapse, LiveKit, livekit-sip and Asterisk 20).
"In the field" means a FreePBX 14 in an office, with Element Web and Element X on iOS.

## 0.15.2 (2027-01-01)

- The log says what each TLS server agrees on, to find those that still need P-256 or have no post-quantum
  key exchange ([docs/REGISTRATION.md](docs/REGISTRATION.md#tls)).

## 0.15.1 (2027-01-01)

- Go 1.27, Alpine 3.25 and newer libraries. Go 1.27 is needed to build the bridge.

## 0.15.0 (2027-01-01)

- The first call from a new number can ring. With the token of a double puppeting appservice
  (`SIPBRIDGE_DOUBLE_PUPPET_TOKEN`), the bridge accepts its own invitations for the users
  ([README](README.md#ringing-for-the-first-call)). Without it, nothing changes.

## 0.14.0 (2027-01-01)

- Calls of more than 4 hours no longer lose the phone in Element, and after a crash it's shown there for an
  hour at most. Not tried with a call that long.
- Two first calls from a number at once share one phone room. Of several rooms, the newest is used, and a
  second ghost in a phone room declines.
- SDP: late offers, answers with all of the offer's lines, and offers with and without SRTP. Calls without
  usable audio are refused before they ring. Several digest challenges are understood (not tried with a
  real server).
- Why a call out failed is taken from the SIP status that LiveKit gives, and the phone room no longer gets
  internal error texts.
- Missed calls notify the user.

## 0.13.0 (2027-01-01)

**When upgrading:** options the bridge doesn't know and values that make no sense now stop it. Check the config
with `-check-config` first. An account whose server is a name without a port now follows its SRV records, if
there are any; give the port to go on as before.

- Ghosts and the bot decline invitations from strangers instead of joining
  ([README](README.md#who-can-reach-the-phone-numbers)).
- The config is checked as a whole, with `-check-config` to do only that.
- SRV records and several addresses per server, and `sip.calls_from`
  ([docs/REGISTRATION.md](docs/REGISTRATION.md#the-server)).
- The caller's number from P-Asserted-Identity and Remote-Party-ID, with privacy respected, and
  `number_rules` ([README](README.md#how-numbers-are-written)).
- A call that ends leaves Element at once, also when LiveKit or the PBX is slow to answer.
- Readiness, a `HEALTHCHECK`, metrics, an arm64 image and `-version`.
- `golang.org/x/net` and `github.com/gobwas/ws` updated for known vulnerabilities.

## 0.12.0 (2027-01-01)

**When upgrading:** the address in `appservice.listen` is used now; before, only its port was. If it's
`127.0.0.1`, or a name, the homeserver has to reach the bridge there. A wrong value or a port that is taken
stops the bridge.

- A call goes on while another device of the user that joined it is still in it. A device left over from an
  earlier call no longer ends it.
- Digits: those of an edited message aren't sent again, the ghost doesn't repeat them, `redact_digits`
  deletes them, and with two calls at a time they go to the right one.
- Encryption turned on in a phone room moves its calls to a new room.
- Registrations are renewed at once when the connection to the PBX was closed, or when it stops or starts
  answering. The last known addresses are used when the name server fails. The user hears of a failure
  after a minute. The keepalive comes from the account, so that Asterisk doesn't log it as a stranger's.
- `rooms.json` and `logins.json` are synced to the disk and keep a backup, which is used if the file is
  damaged. All files are readable by the bridge's user only.

## 0.11.0 (2027-01-01)

**When upgrading:** the limits have defaults (2 calls at a time and 60 calls out an hour per user, 4 hours a
call), and a `trunk_from` entry that isn't an address or a network now stops the bridge.

- A membership that Element publishes again after the phone hung up doesn't redial.
- Hang-ups at any moment of a call's setup end it on both sides, calls that nobody is in end after a minute,
  calls end when the bridge stops, and leftovers are cleaned up at the start.
- A failed `login` keeps the earlier one, and late passwords are deleted too.
- Changes during a call: re-INVITE and UPDATE
  ([docs/REGISTRATION.md](docs/REGISTRATION.md#changes-during-a-call)).
- `dialling` and `limits` ([README](README.md#what-may-be-dialled)).
- livekit-sip's INVITEs are taken only for calls that the bridge asked for. ARI's password goes in a header.

## 0.10.0

**When upgrading:** lk-jwt-service 0.10 or later is needed. With an older one, every call fails with "update
room failed: not found", and so it does with an older bridge and lk-jwt-service 0.10.

- LiveKit's rooms are named as lk-jwt-service 0.10 does it.
- The bot's `call-to <number>`.

## 0.9.0

- DTMF: digits typed in the phone room during a call go to the PBX as SIP INFO
  ([docs/REGISTRATION.md](docs/REGISTRATION.md#dtmf)).
- Two crashes found under stress: a REGISTER whose transaction ended without a response, and a panic inside
  sipgo's CANCEL. Such a fault now costs one call, and not the bridge.

## 0.8.0

- Calls out: early media, so ringback and announcements are heard.
- A retry as RTP/SAVP when the PBX refuses the optional SRTP offer with 488
  ([docs/REGISTRATION.md](docs/REGISTRATION.md#calls-out)).

## 0.7.2

- A call out that is hung up in Element just as it's answered reaches the PBX. Before, the PBX kept the call.

## 0.7.1

- When the user has left a phone room, the next call from that number rings in a new one. Before, it rang in
  the old room and reached nobody.

## 0.7.0

Tried in the field.

- SRTP (SDES) between the PBX and livekit-sip, over TLS only
  ([docs/REGISTRATION.md](docs/REGISTRATION.md#srtp)). It needs livekit-sip's trunk to the bridge with
  `media_encryption: SIP_MEDIA_ENCRYPT_ALLOW`, and on Asterisk `media_encryption=sdes` and
  `media_encryption_optimistic=yes` on the extension.

## 0.6.0

Tried in the field.

- `bot_encryption`: the bot in end-to-end encrypted chats
  ([docs/REGISTRATION.md](docs/REGISTRATION.md#encryption-the-bots-dm)).
- SIP over TLS (`transport: tls`, `;transport=tls` in the bot).
