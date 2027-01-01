# Registration mode (design)

The bridge's second way to reach a PBX: it **registers to the PBX as the user's extension**, like
a softphone, instead of driving Asterisk through ARI. It works with any PBX or SIP provider that has
SIP accounts, and the PBX needs no dialplan or API changes. Users connect their own account by
talking to the bridge bot, as with the mautrix bridges.

Status: step 1 (below) built (0.3.0) and tested against a real PBX (see "Field test"). The ARI mode
([DESIGN.md](DESIGN.md)) stays as is and is still the default.

## Why the bridge has to speak SIP

Element plays only LiveKit participants whose identity matches a MatrixRTC membership
(`<ghost>:SIPBRIDGE`). livekit-sip:

- names every call that **arrives** at it `sip_<number>`, which no membership can match, so a
  PBX calling livekit-sip directly is never heard in Element;
- takes any identity for calls it **places** (`CreateSIPParticipant`), but can't register, so a PBX
  has nowhere to send calls for an extension.

So calls in must reach Element as calls *placed by* LiveKit, and something must hold the
registration. In the ARI mode, Asterisk holds the call and LiveKit dials a pickup number on it.
In registration mode the bridge does both itself.

## Shape

```
            REGISTER (as the user's extension), INVITE, BYE            INVITE / BYE
   PBX  ◄──────────────────────────────────────────────►  bridge  ◄──────────────────►  livekit-sip ── LiveKit ── Element
    ▲                     (signalling only)               (B2BUA)    (an outbound trunk                      ▲
    │                                                                 pointing at the bridge)                 │
    └──────────────────────────────── RTP (audio), directly ─────────────────────────────────────────────────┘
```

The bridge is a **signalling-only back-to-back user agent**: two SIP dialogs per call, one with the
PBX and one with livekit-sip, joined by the bridge. It rewrites SDP so the audio flows directly
between the PBX and livekit-sip; no media passes through the bridge. SIP library:
[sipgo](https://github.com/emiago/sipgo), which livekit-sip is built on too.

livekit-sip gets one outbound trunk that points at the bridge (instead of at the PBX). Every call
LiveKit places goes there, and the bridge decides from the dialled number what it is:

- `pickup-<id>`: the LiveKit leg of an answered call in (below);
- anything else: a call out for the Matrix user named in a header.

## Calls in

1. The PBX sends an INVITE (offer **O1**) to the bridge's registered contact for the user's
   account. The bridge answers `100 Trying`, then `180 Ringing`: the caller hears ringback.
2. As in the ARI mode: the phone room of the caller's number, the ghost's membership, the ring
   (`rtc.notification`), and wait for Join, Decline or the timeout.
3. **Join:** `CreateSIPParticipant` to the bridge's trunk with `sip_call_to = pickup-<id>` and the
   ghost's identity. livekit-sip's INVITE (offer **O2**) arrives at the bridge.
4. **Joining the two offers** (both sides offered, nobody answered yet): the bridge picks one codec
   both offered, then answers each side with the other side's media address:
   - to the PBX (`200 OK` on O1): O2's address and port, the chosen codec with O1's payload number;
   - to livekit-sip (`200 OK` on O2): O1's address and port, the same codec with O2's payload number.
   `telephone-event` (DTMF) goes along when both offered it. Each side then sends RTP straight to
   the other.
5. ACKs on both sides; the call is up; the ghost's membership stays.
6. **Decline, timeout:** `486 Busy Here` (declined) or `480 Temporarily Unavailable` (no answer) to
   the PBX, which then does what it does for a busy or unanswered phone (voicemail, next in a ring
   group). **The caller hangs up while ringing:** the PBX sends CANCEL; the bridge stops the ring.
   The room gets "Missed call from …" in all three cases.
7. **Hang-up:** a BYE from either side ends the other dialog with a BYE; LiveKit's participant
   goes, the membership is cleared, the room gets the duration.

Codecs: livekit-sip offers G.722, PCMU and PCMA (and telephone-event); most PBXs offer at least
PCMU or PCMA. If there's no common codec, the bridge answers `488 Not Acceptable Here` to both. A call
in that has no audio at all, or only audio with SRTP (RTP/SAVP) over a connection without TLS, gets the
488 before it rings.

An answer has as many `m=` lines as its offer, in the same order (RFC 3264): video and everything else
that isn't used gets port 0. Of an offer with audio both as RTP/SAVP and RTP/AVP, the bridge takes the
first line it can use.

**Late offer** (an INVITE without SDP, which some PBXs and providers send): the phone rings as usual.
When the user joins, the PBX gets livekit-sip's offer in the `200 OK`, and its answer comes in the ACK;
livekit-sip is then answered with that. If the ACK has no answer, both legs are hung up.

## Calls out

1. The user starts a call in a phone room. `CreateSIPParticipant` to the bridge's trunk with
   `sip_call_to = <number>`, the ghost's identity, and a header `X-Matrix-Call`: a random name the
   bridge made up for this one call.
2. livekit-sip's INVITE (offer O2) arrives at the bridge, which takes it only from
   `sip.trunk_from`, only with the name of a call it has just asked for, once, and only for that
   call's number (else 403). The user, and so the account, come from the bridge's own request, not
   from a header: reaching the bridge's SIP port, or LiveKit, isn't enough to place calls as
   somebody. It sends a new INVITE to the PBX for
   `<number>@<pbx>`, **from the user's account**, with O2 as the offer, and answers the PBX's
   digest challenge with the account's credentials.
3. Ringing goes back to livekit-sip as 180 (LiveKit plays its own dial tone in the call); the
   PBX's `200 OK` (answer A2) is passed on as livekit-sip's answer; a failure (busy, not found) as
   its status code. Hang-ups and cancels as above; if livekit-sip doesn't end its leg within a few
   seconds of being told to, the bridge hangs up both.
4. **Early media** (0.8.0): a `183` with SDP (the carrier's ringback, "the number is busy",
   "out of coverage") answers livekit-sip's leg at once with that SDP, because livekit-sip plays
   nothing it receives before a 200. In Element the call shows as connected from then on, and the
   user hears the PBX. The PBX's leg stays unanswered until its own final response: a 200 is ACKed
   (if its media is somewhere else than the 183's, livekit-sip is told with a re-INVITE), a failure hangs livekit-sip's leg up, and hanging up
   in Element cancels the PBX's INVITE.
5. **SRTP required** (0.8.0): over TLS the offer carries livekit-sip's keys as optional SRTP
   (RTP/AVP); a PBX that takes only RTP/SAVP answers 488, and the bridge places the call once more
   with livekit-sip's offer as is (RTP/SAVP).

The PBX sees an ordinary call from the user's extension: its caller ID, routes, recording and
permissions apply as for a desk phone. No custom header or context on the PBX side.

## Changes during a call

Either side may send a re-INVITE or an UPDATE during a call. The audio flows directly between the
PBX and livekit-sip, so what matters is whether the other side has to know:

- **Session timers and other refreshes** (the same media as before, or an UPDATE without SDP): the
  bridge answers `200 OK` itself, with the media the other side has.
- **Hold and resume** (`sendonly`, `inactive`, or the address `0.0.0.0`): answered the same way, with
  the direction mirrored. livekit-sip isn't told; it doesn't do hold. The PBX plays its music on
  hold into the call if it's set to.
- **A new address or port** (the PBX moves the audio, Asterisk's `direct_media`): the bridge sends a
  re-INVITE with it to the other side first, and answers with the result.
- **Another codec, other SRTP keys, or SRTP in a call without it:** `488 Not Acceptable Here`, and the
  call goes on as it was (RFC 3261, 14.2). livekit-sip can't switch these during a call.

One change at a time: while one is being negotiated, another gets `491 Request Pending`. If the `200`
is never ACKed, the call is ended on both sides. A challenge (401/407) to the bridge's own
re-INVITE, BYE or INFO is answered with the account's credentials.

## Registration

- REGISTER with digest auth (MD5; SHA-256 where the server asks for it; of several challenges, the first
  one the account's credentials fit, RFC 8760), `Expires` 300 s by
  default; re-register at 80% of what the server granted; on failure, retry with backoff (5 s up to
  5 min) and tell the user if it stays down for more than a minute. Registered again at once: when
  the TCP or TLS connection was closed, and when the server stops or starts answering the keepalive
  (OPTIONS from the account every 25 s, also while the registration is failing). `423` is answered
  with the lifetime the server wants (up to a day). If the name server fails, the addresses last
  known are used.
- One registration per account, with a contact the PBX can reach (below). Several devices on one
  extension work if the PBX allows several contacts (FreePBX/Asterisk: `max_contacts`): then the
  desk phone and Element ring together and the first to answer takes the call.
- Keepalive: an OPTIONS to the server every 25 s from the same socket (UDP) or over the same
  connection (TCP), which holds NAT mappings and the connection open (see "Network").
- Transports: UDP, TCP, TLS. `host:port;transport=tcp` in the login.

## The server

- **With a port, or an address:** that one is used (`pbx.example.com:5080`, `192.168.1.10`).
- **A host name without a port:** its SRV records, as providers publish them: `_sip._udp`, `_sip._tcp` or
  `_sips._tcp` before the name, depending on the transport. Without records, the name itself and the
  transport's usual port (5060; TLS 5061).
- **Several addresses or targets** are tried in the records' order (priority, then weight). If one
  doesn't answer or says `503`, the next is tried at once, and the one that took the registration is
  used for the calls too, until it fails. Addresses are looked up again after 10 minutes.
- **Over TLS**, a record counts only if its target is in the same domain as the name given
  (`sip.example.com` for `example.com`). DNS answers can be forged, and the certificate is checked
  against the target's name; otherwise a forged record could lead to a server with a valid certificate
  of its own. If a provider's records point to another domain, give the target's name as the server.
- **`servers_allowed`** is checked against all addresses found this way; one that isn't allowed refuses
  the login.

**Where calls in are taken from:** the addresses of the account's server (all of its targets), and the
connection that the account registered over (TCP, TLS). A provider that sends calls from other
addresses needs them in `sip.calls_from` (addresses or networks). A call from anywhere else gets the
same `404` as one for an account that doesn't exist, and the first time the bot tells the user of a
login, with the address, so that the administrator can add it.

## The caller's number

It is taken from `P-Asserted-Identity` if there is one with a number, else from `Remote-Party-ID`
(the calling party's), else from `From`. If the caller asked for privacy (`Privacy: id`, `user` or
`header`, or `privacy=full` in `Remote-Party-ID`), the call comes from "Unknown number", whatever the
other headers say. Only headers of calls from the account's own server are looked at. `number_rules`
(README, "How numbers are written") then rewrites it.

## Logging in through the bot

In a DM with the bridge bot (the registration's `sender_localpart`, e.g. `@sipbot:<domain>`):

```
you:  login
bot:  SIP server? For example: pbx.example.com (port 5060, UDP), pbx.example.com:5080,
      pbx.example.com;transport=tcp (TCP), pbx.example.com;transport=tls (TLS, port 5061).
you:  pbx.example.com:5060
bot:  Username (extension)?
you:  201
bot:  Password? (your message is deleted as soon as I've read it)
you:  ••••••
bot:  ✅ Registered as 201@pbx.example.com:5060 over UDP. Calls to it ring here; …
```

- The bot talks only in a **room with just the user**, which it remembers as that user's bot
  room. With `bot_encryption` (below) that can be an end-to-end encrypted DM, as Element makes
  them; without it, the bot can't read encrypted messages, so when invited to an encrypted room it
  makes its own unencrypted DM and leaves. Invited to a room with others in it, it makes its own DM
  (nobody else can be invited to it; encrypted when it can be). Messages anywhere else are
  ignored. `cancel` stops a login half-way; one left half-way is forgotten after 10 minutes.
- A user whose account is in the config can't add a login; at most one login per user. A new
  `login` is tried next to the old one and replaces it only once it works: after a typo in the
  password, the earlier login goes on as it was. Both are registered for a moment, so on a PBX that
  allows one contact per account and doesn't replace it (Asterisk: `max_contacts=1` with
  `remove_existing=no`), logging in to the *same* account another way (UDP to TLS, say) needs a
  `logout` first.
- `sips:host` or `;transport=tls`: TLS, port 5061 unless given (see "TLS" below).

- `call-to <number>` (or `call`): finds or makes the user's phone room for that number, invites
  them, and replies with a link to it; the user starts the voice call there. The number may be
  written with `+`, spaces, dashes and brackets; it is dialled as its digits (no `+`), like a DM
  with `@sip_<number>`.
- `status`: registered or not, server, since when, last error. `logout`: unregister, forget the
  credentials. `relogin`: register again with what's stored.
- Failures in plain words: wrong username or password (401/403 after the challenge), server
  doesn't answer (timeout), host not found (DNS), TLS failed, not allowed (below).
- The login registers right away and reports the real result; nothing is stored unless it worked.
- If a working registration fails later (password changed, server down), the bot says so.

## Credentials

- The bot **redacts the password message** as soon as it has read it, before doing anything with it.
  That includes one that comes too late: after the login has expired, after a restart of the bridge in
  between (that a password was asked for, and where, is stored), or as a second try after a failed
  login. A message there that isn't a command is taken for the password. In an unencrypted room, a
  redacted event's text can stay in the homeserver's database for its redaction retention period
  (Synapse: 7 days by default), so this is good, not perfect. With `bot_encryption`, the DM is
  end-to-end encrypted and the homeserver never sees the password at all.
- The bridge stores **HA1** (`MD5(username:realm:password)`, or its SHA-256 counterpart), which
  is enough for digest auth and isn't the password itself. The realm is learned from the server's
  first challenge, which is why the login registers immediately. HA1 is still a credential for that
  account: it's encrypted at rest with a key from the environment (`SIPBRIDGE_CREDENTIALS_KEY`).

## Who may do what (admin config)

- **Who may log in:** Matrix users or whole servers (`*:example.com`), like mautrix's permissions.
- **Which SIP servers:** an allowlist of hosts and networks. Without one, any user could make the
  bridge connect to any host and port, including internal services next to it. Private addresses
  are refused unless listed.
- **Calls out:** the PBX's own permissions for the account decide what may be dialled; `dialling` and
  `limits` (README, "What may be dialled") apply on top, also to users who logged in through the bot.

## Network

- **Bridge → PBX: only the PBX's own SIP port** (5060/5061), outwards. Nothing has to reach the
  bridge from the PBX's side: like a softphone behind NAT, the bridge registers from its listening
  socket (UDP) or over a connection it keeps open (TCP), with `rport`, and the PBX sends calls back
  the way the REGISTER came. That needs the PBX's usual NAT handling for the account (Asterisk /
  FreePBX: `rewrite_contact`, `force_rport`, on by default for FreePBX's PJSIP extensions); the
  keepalives hold the NAT mapping or the connection. `sip.advertise` (the Contact) only matters for
  a PBX without NAT handling that can reach the bridge directly.
- **livekit-sip → bridge:** the pickup leg's signalling, normally on the same host or network
  (livekit-sip's trunk points at the bridge's listener).
- **livekit-sip ↔ PBX:** the audio. livekit-sip's RTP ports must be reachable from the PBX, and
  the PBX's from livekit-sip: a public address with its RTP range open for PBXs on the internet, or
  a private path (VPN) to an office PBX. SRTP where the PBX supports it.

## Encryption (the bot's DM)

`bot_encryption: true` gives the bot end-to-end encryption, like mautrix bridges in appservice
mode (mautrix-go's crypto, pure-Go olm): its own device, created with MSC4190; to-device messages,
device list changes and one-time key counts in the appservice transactions (MSC2409, MSC3202); its
keys and the rooms' state in an SQLite database (`crypto_path`, default next to `state_path`),
pickled with a key derived from `SIPBRIDGE_CREDENTIALS_KEY`. The device cross-signs itself, so
Element shows the bot as verified; the recovery key is kept next to the database
(`crypto.db.recovery-key`). It needs logins on, and the appservice registration's options:

```yaml
receive_ephemeral: true
de.sorunome.msc2409.push_ephemeral: true
org.matrix.msc3202: true
io.element.msc4190: true
```

and Synapse's `experimental_features`: `msc2409_to_device_messages_enabled`,
`msc3202_transaction_extensions`, `msc4190_enabled`. Calls are unaffected: phone rooms stay
unencrypted (livekit-sip can't take part in Element Call's encryption).

## TLS

`transport: tls` (config) or `;transport=tls` (bot): SIP over TLS to the PBX, port 5061 by
default. The PBX's certificate is checked against the host name the account names (or its address,
for an address), with the system's CAs and those in `sip.tls_ca` (a PEM file: a private CA, or a
self-signed PBX's own certificate); `sip.tls_insecure: true` encrypts without checking (anyone in
between can listen). A TLS account's requests go to its host name rather than to the address
checked against `servers_allowed`, since a name pointed elsewhere later fails the certificate check
anyway (with `tls_insecure`, they go to the checked address). Calls in come back over the same
connection, so nothing needs to reach the bridge. TLS protects the signalling, including the SDP;
the audio is protected by SRTP (below).

**Post-quantum and P-256:** the bridge offers post-quantum key exchange (ML-KEM together with an
elliptic curve) first. P-384, P-521, X25519 and, last, P-256 alone are only for servers without it.
SRTP's keys are in the SDP, so whoever records a call and later breaks the TLS key exchange can listen
to it. The log says once for each server what was agreed on (`"message":"TLS connection"`):

- `key_exchange` and `post_quantum`: `X25519MLKEM768` and `true` is what you want. Asterisk needs
  `method=tlsv1_3` in its TLS transport and OpenSSL 3.5 or newer for it; with an older OpenSSL,
  `tlsv1_3` gives `CurveP384`.
- With TLS 1.2 (`method=tlsv1_2`), `key_exchange` is `unknown`, and never post-quantum. The PBX doesn't
  need P-256 if `openssl s_client -connect pbx.example.com:5061 -groups P-384:X25519` gets a connection
  (`New, TLSv1.2, Cipher is …`, not `(NONE)`).
- `certificate_keys`: the server's key, then those of its CAs. For one without `P-256`, give the PBX a
  P-384 or RSA key.

The bridge refuses none of them. It has no elliptic-curve keys of its own for SIP; those of its Matrix
encryption (Curve25519, Ed25519) are laid down by Matrix.

## DTMF

Element has no keypad in calls. During a call, a message in the phone room from its user that is
only digits (`0-9 * # A-D`, spaces ignored, a comma pausing half a second; at most 32) is sent to
the PBX as DTMF: one SIP INFO (`application/dtmf-relay`, `Signal=<digit>`, `Duration=250`) per
digit in the call's dialog, each confirmed before the next. Asterisk takes them on any PJSIP
endpoint (whatever its `dtmf_mode`) and plays them on as DTMF, so menus, voicemail PINs and IVRs
work. The ghost answers "Sent 5 tones.", or why not (the call is over or not answered yet, the PBX
refused it), and never repeats the digits. With `redact_digits: true` it also deletes the message
with them, as it may be a PIN and the room isn't encrypted; in a room the user made, the ghost may
not be allowed to, and says so. Other messages, edits, and digits while there is no call are left
alone. The audio never passes the bridge, so RFC 4733
events in the RTP aren't possible from here. Calls out during early media can't take digits yet
(the PBX's dialog isn't answered); ARI mode doesn't send them.

## SRTP

The audio flows between the PBX and livekit-sip directly; the bridge only passes keys along in
the SDP (SDES, RFC 4568), so it is encrypted between them end to end, and only when the PBX's
signalling is over TLS (keys in plain SIP would be readable by anyone on the path).

- **livekit-sip** offers SRTP when its trunk to the bridge has `media_encryption:
  SIP_MEDIA_ENCRYPT_ALLOW` (RTP/SAVP with a=crypto; it takes plain RTP when the answer has no key).
- **Calls out:** to a TLS account, livekit-sip's offer goes on with its keys as *optional* SRTP:
  RTP/AVP with a=crypto. A PBX that does SRTP answers with its own key (Asterisk: an endpoint with
  `media_encryption=sdes` and `media_encryption_optimistic=yes`), one that doesn't ignores them.
  To any other account the keys are left out. The PBX's answer goes back as is.
- **Calls in:** the PBX's offer and livekit-sip's both arrive at the bridge. Over TLS, if both
  offered a crypto suite in common (in the PBX's order), each answer carries the other side's key
  under the tag of the offer it answers, in that offer's profile. Otherwise both answers are plain
  RTP; a PBX that requires SRTP (RTP/SAVP) then gets 488.
- The log says `srtp: true` for each call joined or answered with keys.
- A PBX whose endpoint requires SRTP (`media_encryption=sdes` without optimistic) refuses the
  optional offer of a call out (RTP/AVP) with 488; the call is then placed again as RTP/SAVP.

## Config

As built in step 1 (accounts from the config):

```yaml
pbx:
  mode: register                 # default: ari
sip:
  listen: 0.0.0.0:5070           # the bridge's SIP listener, UDP and TCP
  advertise: 203.0.113.10:5070   # in Contact and Via: an address the PBX and livekit-sip reach
  trunk_from: [ "127.0.0.1" ]    # where livekit-sip's INVITEs come from: addresses or networks (10.0.5.0/24)
  pickup_prefix: "pickup-"       # (default)
  expires: 300                   # registration lifetime asked for (default)
  calls_from: [ "203.0.113.0/24" ]   # optional: more addresses that calls in come from ("The server")
livekit:
  outbound_trunk: bridge         # calls out: to the bridge, which places them from the user's account
  pickup_trunk: bridge           # (default: outbound_trunk) an outbound trunk at sip.advertise
users:
  "@alice:example.com":
    extension: "201"
    register: { server: "pbx.example.com:5060", transport: udp }   # udp, tcp or tls; username: default the extension
```

Environment: `SIPBRIDGE_SIP_PASSWORD_<extension>` for each registering user from the config.

Logins through the bot (step 3), with or without users in the config:

```yaml
logins_allowed: [ "*:example.com" ]   # user IDs, "*:<server>" or "*"; none: nobody
servers_allowed:                      # where to: none means nowhere
  - pbx.example.com                   # a host name, whatever it resolves to
  - 192.168.1.10                      # an address, or a network: 192.168.1.0/24
  - public                            # any host whose addresses are all public
logins_path: /data/logins.json        # (default: next to state_path)
redact_digits: false                  # true: digits typed during a call are deleted once sent ("DTMF")
bot_encryption: true                  # the bot's DM end-to-end encrypted (see "Encryption")
sip:
  tls_ca: /config/pbx-ca.pem          # TLS: CAs to trust besides the system's (optional)
  tls_insecure: false                 # TLS without checking certificates (not recommended)
```

Environment: `SIPBRIDGE_CREDENTIALS_KEY`, a long random string (at least 16 characters; e.g.
`openssl rand -hex 32`). Without it, logins are off. Changing it makes the stored logins
unreadable: users then log in again. Each address a login's server resolves to is checked against
`servers_allowed` again whenever it's resolved (every registration), and requests go to the checked
address, so a name can't be pointed elsewhere later. A login of a user who is no longer in
`logins_allowed` isn't restored at startup.

**`trunk_from`** should name livekit-sip and nothing else. Give its own address, not a whole network or
an address others share: in Docker with a published port, connections from outside can arrive with
the bridge network's gateway address, and listing that lets everyone in. Host names aren't taken;
an entry that isn't an address or a network stops the bridge at start.

What is checked: an INVITE for an account is taken only from its server (see "The server"; from
elsewhere it gets the same 404 as an account that doesn't exist), one from
livekit-sip only from `trunk_from` and only for a call the bridge has asked for ("Calls out").

## Steps

1. **Registration and calls in** (built, 0.3.0), for accounts from the config: the SIP listener, REGISTER with
   digest auth and refresh, an INVITE from the PBX held and ringing, the ring in Element, the pickup
   INVITE from livekit-sip, the SDP join, CANCEL, BYE. Tests: the SDP join, and SIP flows against a
   fake PBX and a fake livekit-sip on loopback.
2. **Calls out** through the registration (built, 0.4.0): livekit-sip's INVITE (with
   `X-Matrix-Extension`) placed on the PBX from that user's account, the PBX's digest challenge
   answered, the SDP passed through both ways; ringing, the answer and the PBX's failure codes go
   back to livekit-sip; livekit-sip's CANCEL cancels the PBX's call; BYE either way. With it,
   `livekit.outbound_trunk` is the trunk to the bridge too, and the PBX needs no trunk for
   livekit-sip at all. Tests: answered, busy (486 passed on), cancelled while ringing, no account
   for the extension (403), either side hanging up.
3. **The bot** (built, 0.5.0): `login`, `status`, `logout`, `relogin`, `cancel`; the allowlists;
   credentials stored as encrypted HA1; notices when a registration fails, and when it works again.
   Tests: the bot's dialogue against fakes (wrong password, a server not allowed, the password
   redacted and never echoed, stored and restored as HA1, logout), and a login against the fake
   PBX.
   0.6.0: the bot in end-to-end encrypted rooms (`bot_encryption`), and SIP over TLS. Tests: TLS
   registration, a call in and a call out over TLS against a fake PBX with its own CA, a
   certificate for another name refused; the crypto database and the bot in an encrypted DM.
   Field-tested: TLS to FreePBX reached publicly (by name, Let's Encrypt certificate), through NAT
   on both sides, calls both ways.
4. **SRTP** (0.7.0): SDES keys passed between the PBX and livekit-sip over TLS (above). Tests: the
   key exchange (suites, tags, profiles), plain RTP without TLS or without SRTP on one side, a PBX
   requiring SRTP refused when it can't have it; a call in over TLS marked for SRTP; a call out
   with its keys offered over TLS and left out over UDP. Field-tested: both ways against FreePBX 14
   over the internet, keys exchanged (`srtp: true`).
5. **Reachability** for PBXs outside a private network: livekit-sip's public RTP, NAT handling.

## Field test (step 1)

FreePBX 14 / Asterisk 14 (chan_pjsip), the bridge in Docker behind NAT, reaching the PBX through
a VPN; a PJSIP extension with FreePBX's NAT handling (`rewrite_contact`, `force_rport`,
`rtp_symmetric`); Element Web and Element X (iOS).

- **Registration** over UDP from the listening socket: the PBX recorded the contact as the NAT's
  address and port, and sent calls (and NOTIFYs) back that way. Nothing was forwarded towards the
  bridge.
- **A PBX trunk matched by the same source address takes the REGISTERs.** Asterisk identifies
  requests by IP before username, so with a trunk for livekit-sip whose `identify` matched the
  address the bridge also came from, the REGISTER was attributed to the trunk: `404 Not Found`. With
  that trunk disabled, the extension registered at once. Registration mode doesn't need a trunk for
  livekit-sip on the PBX (only the audio flows between them); calls out still did until step 2.
- **A call in:** the PBX rang the registered contact, Element rang (Element X on a locked iPhone:
  the system's incoming-call screen; accepting it goes straight into the call, without the lobby),
  the pickup leg came from livekit-sip, both legs were answered with each other's media address,
  the echo test was heard both ways; the hang-up ended both legs ("Call with … ended after 0:31").
- **LiveKit "no response from servers":** the first pickup after LiveKit had restarted failed this
  way (as once in the ARI mode): no livekit-sip claimed the request (its claim logic always accepts
  with this config, so the request apparently never reached it). The next one worked. The bridge
  now retries this error (0.3.1).

## Open questions

- "Changes during a call" is tested against fakes only. With a real PBX: a call longer than the
  session timer (Asterisk: 1800 s), hold and resume from a desk phone, a transfer.
- Codec changes during a call are refused, because livekit-sip can't follow them. A PBX that insists
  would have to be given one codec only.
- One bridge instance per SIP listener: running several needs the PBX to reach the right one.
