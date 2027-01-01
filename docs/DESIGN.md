# Design

How matrix-sip-bridge puts phone calls into Element calls, why it works this way, what has been
tested, and what's still open. Items marked **(to verify)** are assumptions from reading code that
no test has shown yet.

## Goal

People on a Matrix server make and take phone calls through their PBX in Element, as ordinary
Element calls:

- **Out:** call a phone number or an extension from Element; the other side sees the caller's own
  extension.
- **In:** a call to someone's extension rings them in Element; if they don't answer, the PBX goes
  on as it would without the bridge (voicemail, another phone, a message).

Not in the first versions: encrypted calls, transfers, conference calls with several phones, SMS,
presence (busy lamps), video.

## What makes it possible

Element Call (MatrixRTC) runs calls on LiveKit, and livekit-sip connects LiveKit rooms to SIP. The
missing piece is identity:

- Element Call plays a LiveKit participant **only if a valid MatrixRTC membership matches it**: an
  `org.matrix.msc3401.call.member` state event whose `<sender>:<device_id>` is the participant's
  LiveKit identity, not expired, its sender joined to the room. It doesn't check who issued the
  participant's LiveKit token. A participant without a matching membership is connected but
  neither shown nor heard.
- So a bridge that **publishes a membership for a ghost user**, and gives the phone's LiveKit
  participant that ghost's identity, makes the phone an ordinary call member: Element shows it,
  plays it, and sends audio to it.
- **Outbound SIP legs can carry any identity** (`CreateSIPParticipant.participant_identity`).
  **Inbound legs can't**: livekit-sip always names them `sip_<number>`, which no membership can
  match (a membership identity starts with `@`). So calls in also become outbound legs from
  LiveKit's point of view (see "Calls in").
- The call's LiveKit room is the one lk-jwt-service derives for the Matrix room:
  `base64nopad(sha256(json(["<room ID>", "m.call#room"])))` since lk-jwt-service 0.10 (0.9:
  `m.call#ROOM`, which clients still send and events still carry). It exists while a Matrix user is in
  the call; the bridge never creates Element's rooms itself.
- **Encrypted rooms are one-way.** Element plays the phone's unencrypted audio (marked "not
  encrypted") but encrypts its own, and livekit-sip has no keys, so the phone hears noise. Phone
  calls happen in unencrypted rooms.

These were tested before the bridge was written: a test tone and a real phone (the PBX's echo
test) published under a hand-made membership were seen and heard in Element Web and Element X; the
same participant without the membership stayed invisible and silent.

## Parts

```
 Element (Web / X / Desktop)        Synapse ── appservice API ──► matrix-sip-bridge ◄── ARI (HTTP + WebSocket) ── Asterisk
        │  MatrixRTC (LiveKit)                                         │                                         ▲
        ▼                                                              └─ LiveKit API: SIP calls, rooms          │
     LiveKit ◄─────────────────── livekit-sip ◄══════════════ SIP (trunk) ═══════════════════════════════════════┘
```

| Part | Role |
|---|---|
| **matrix-sip-bridge** | Matrix appservice: ghosts, phone rooms, call memberships, ringing; drives LiveKit SIP calls; controls calls in through Asterisk's ARI |
| LiveKit, lk-jwt-service | the SFU and Element's LiveKit tokens (Element Call's usual backend) |
| livekit-sip | media gateway: SIP/RTP ↔ LiveKit, Opus ↔ G.711/G.722 |
| Asterisk (FreePBX) | the PBX: extensions, trunks, routes; ARI for the bridge |

**Go**, with mautrix-go's `appservice` package and LiveKit's `server-sdk-go`. Not bridgev2: that
framework is for message bridges; this one carries calls and a few notices.

## Matrix side

### Ghosts

- One ghost per phone number: `@sip_<number>:<domain>`, `<number>` in E.164 without `+` for
  outside numbers (`@sip_4930123456`) and as is for extensions (`@sip_201`). Matrix IDs can't hold
  `*`, so `@sip_star<digits>` stands for `*<digits>` (feature codes: `@sip_star43` is FreePBX's echo
  test). Callers without a number: `@sip_anonymous`. Display name: `<number> (phone)`.
- Namespace `@sip_.*` (exclusive) in the registration. Synapse's user query makes a DM with any
  `@sip_<number>` possible from any client.
- Each ghost has one fixed device ID, `SIPBRIDGE`, so its LiveKit identity is always
  `@sip_<number>:<domain>:SIPBRIDGE`.

### Phone rooms

- One DM per (Matrix user, number), reused for every call with that number; the room is the call
  log too ("Call with … ended after 0:30", "Missed call from …"). If there are several, the newest is
  used. Missed calls are messages that mention the user, so that clients notify; the rest are notices.
- A room belongs to one number: another ghost invited into it declines and says so.
- **Unencrypted, and kept that way:** the ghost creates it (`private_chat`, `is_direct`); power
  levels give the user 50 and `m.room.encryption` 100. If the user starts a DM with a ghost that is
  encrypted, the ghost makes an unencrypted room instead (or uses the one they have already), invites
  the user, and leaves. The same
  happens if encryption is turned on later in a room the user made.
- Call membership events (`org.matrix.msc3401.call.member`, `org.matrix.msc4143.rtc.member`) at
  power 0, so the user can always start a call.
- **DMs matter for ringing:** Element X shows its full-screen incoming call only in direct rooms
  (in a group room it shows only the in-chat call banner).

### Call membership

The ghost's membership is the legacy state event Element Call uses (state key
`_<ghost>_SIPBRIDGE_m.call`, `foci_preferred` = the LiveKit service URL exactly as the homeserver
advertises it), published while its phone leg is up or ringing and cleared (`{}`) on hang-up. A
membership left behind by a crash is cleared at the next start, or expires within an hour: it lasts an
hour and is published again every 30 minutes, with `created_ts` and a longer `expires`, like
matrix-js-sdk does. Delayed leave events (MSC4140) aren't used: they would only help if the bridge
crashed and didn't come back, for a request every few seconds in each call.

## Users and extensions

The config maps Matrix users to extensions:

```yaml
users:
  "@alice:example.com": { extension: "201", outside: false }
```

- **Calls out** carry the user's extension in a SIP header `X-Matrix-Extension`; the PBX's context
  for the trunk makes it the caller ID (and FreePBX's `AMPUSER`), so routes, caller ID rules and
  recording treat the call as that extension's.
- **Calls in** for that extension ring the user.
- Users not in the table can't call (a notice says so); numbers longer than 6 digits need
  `outside: true`. Patterns and limits: README, "What may be dialled".

## Calls out (Matrix → phone)

1. The user starts a call in a phone room. The bridge sees their membership arrive (the
   appservice receives the room's state events because the ghost is a member).
2. Checks: user in the table, the number allowed, limits, no call in this room already. The
   membership has to be a fresh join: Element publishes it again during a call (to extend it), and
   one that comes after the phone hung up must not dial the number again. The user leaves the call
   and joins again to redial.
3. `CreateSIPParticipant`: the outbound trunk, `sip_call_to` = the number, `room_name` = the
   call's LiveKit room, `participant_identity` = the ghost's, `wait_until_answered`, dial tone
   played into the call while it rings, header `X-Matrix-Extension`.
4. Answered: the ghost's membership is published; both sides talk. Not answered, busy, not found:
   a notice says which.
5. The phone hangs up: noticed by asking LiveKit every 3 s whether the ghost's participant is still
   there (no webhooks needed); the membership is cleared and a notice gives the duration. The user
   leaves: the bridge removes the SIP participant, and the PBX hangs up. The same check ends calls
   nobody is in any more (Element closed without leaving: after a minute) and those over
   `max_minutes`.

## Calls in (phone → Matrix)

**Asterisk holds the call, the bridge rings Element, and on answer LiveKit dials back into
Asterisk** with the ghost's identity; Asterisk joins the two legs. The control channel is ARI
(Asterisk REST Interface, Asterisk 14 and later).

1. The PBX routes the call for a user's extension to `Stasis(sip-bridge, in, <extension>)`. The
   bridge sends ringback (the caller hears ringing; nothing is answered yet).
2. The bridge finds or makes the phone room for the caller's number and that user, and **rings**:
   - the ghost publishes its call membership first (Element X shows an incoming call only for a
     room that already has an active call);
   - then sends `org.matrix.msc4075.rtc.notification`: `notification_type: "ring"`,
     `m.mentions.user_ids: [user]` (the mention is what the push rules notify on),
     `m.call.intent: "audio"`, `sender_ts`, `lifetime` (≤ 90 s), `m.relates_to`
     `{rel_type: m.reference, event_id: <the membership event>}`, `slot_id: "m.call#ROOM"`.
3. **Answer** = the user joins the call (Accept, then Join in Element Call's lobby: only joining
   publishes their membership). **Decline** = an `org.matrix.msc4310.rtc.decline` event relating to
   the notification.
4. On answer, `CreateSIPParticipant` to the PBX with `sip_call_to` = a pickup number carrying the
   call's ID (`*7718` + 6 digits by default; it starts with `*` so no outbound route takes it),
   identity = the ghost's. The PBX sends it to `Stasis(sip-bridge, pickup, <id>)`; the bridge
   answers both channels and puts them in one mixing bridge.
5. Declined, not answered in time, or the caller hung up: the bridge hands the channel back to the
   dialplan (ARI `continue`, to whatever follows `Stasis()`: voicemail, a message), clears the
   membership, and posts "Missed call from …". Later, either side hanging up ends both legs.

Why not the alternatives:
- Dispatching the inbound SIP call straight into the Element call's LiveKit room: its identity
  would be `sip_<number>`, which no membership can match.
- Parking the call and dialling the park slot: works without ARI, but parked callers hear music
  instead of ringing, and timeouts and "who answered" get guessed from park events. ARI keeps the
  bridge in control at every step.

## Tested

With FreePBX 14 / Asterisk 14, livekit-sip v1.24, LiveKit v1.13, Synapse, Element Web and
Element X (iOS):

- **The inbound mechanism without the bridge:** a call held in Stasis by a small ARI script,
  answered and bridged with LiveKit's leg to a pickup number; both directions heard; the unanswered
  path handed back to the dialplan with no channels left over.
- **Calls out:** a DM with `@sip_star43`: dial tone in the call, then "*43 (phone)" joined, the echo
  test's announcement and the caller's own voice; the end notice with the duration.
- **Ringing:** Element Web and Element X both showed the incoming call; in a DM, Element X rang
  full-screen and its Decline arrived as `rtc.decline`. Element Web's ring popup has Accept and a
  close button only, which sends nothing. A ring nobody answers ends after its lifetime.
- **Calls in through the bridge:** an internal call to the user's extension rang Element "like a
  regular phone call"; Accept, Join, the echo test heard; the user hung up and the room got "Call
  with … ended after 0:30". The first call from a new number rings only with double puppeting (see "Limits").
- Once, LiveKit answered the pickup dial with "twirp error unavailable: no response from servers"
  (livekit-sip subscribed but didn't claim the request) a few minutes after the whole stack had
  restarted; minutes later the same call worked. Probably livekit-sip declining while the host was
  busy; not seen again.

## Limits (now)

- **The first call from a new number rings only with double puppeting** (`puppet.go`; README, "Ringing
  for the first call"): the bridge creates the DM and invites the user, but Element rings only in rooms
  the user has joined. With the token, the bridge joins for them and adds the room to their `m.direct`
  before it rings. Without it, calls from that number ring once the user has accepted.
- **Busy:** a call in while the user's room with that number already has a call goes straight back
  to the dialplan.
- **Restarts:** calls in progress are ended, not resumed (README, "Restarts"). A lost ARI websocket
  doesn't end them: Asterisk keeps the channels in the Stasis application. Once it's back, the
  bridge compares its calls with the application's channels and ends those that hung up meanwhile.
- **State** is a JSON file of phone rooms (`state_path`), not a database.
- **Unencrypted rooms only** (see above).

## Clients

| Client | Calls | Notes |
|---|---|---|
| Element Web | yes | needs `element_call.use_exclusively: true` in its config |
| Element X (iOS) | yes | MatrixRTC only; finds LiveKit through the homeserver; no setup |
| Element Desktop | after config | no UI setting: `config.json` in its app data (macOS: `~/Library/Application Support/Element/config.json`) with `"element_call": { "use_exclusively": true }`, then restart. Without it, calls in two-person rooms are legacy 1:1 calls that never reach LiveKit |

## Security

- Outside calls cost money and invite fraud: only users with `outside: true` may dial them, patterns
  and limits narrow that down (README, "What may be dialled"), and the PBX's own routes still decide
  what's dialable.
- ARI: a user of its own, reachable only from where the bridge runs, used only for the bridge's
  Stasis application's channels. The password goes in a header, never in a URL. Over plain `http` to
  another host it can be read on the way (the bridge warns): use `https`, or a network of their own.
- The SIP trunk between livekit-sip and the PBX should accept only each other's address.
- Phone rooms are unencrypted, and the room topic says so.
- The bridge's LiveKit key needs to create SIP participants, list and remove participants; nothing
  else.

## Roadmap

| | What |
|---|---|
| M0 ✅ | the inbound mechanism with ARI, without the bridge |
| M1 ✅ | calls out: ghosts, DM a number, call it; caller ID |
| M2 ✅ | calls in: extension → Stasis → Element rings → answer / decline / miss |
| M3 | daily use: busy handling ✅, ringing for the first call from a new number ✅ (double puppeting), keeping calls across restarts, a database |
| M4 | clients and docs: Element Desktop config, user guide |

## Open questions

1. Calls from outside (DIDs): route them to the user's extension, or a `Stasis(sip-bridge, in, …)`
   per DID?
2. Desk phone and Element ringing together (the PBX rings both, the bridge's leg is one of them),
   or Element instead of the desk phone?
3. Encrypted rooms would need the bridge to receive each call's media keys (to-device
   `io.element.call.encryption_keys`) and process the audio itself, instead of livekit-sip passing
   it through. Out of scope until the unencrypted version is in daily use.
