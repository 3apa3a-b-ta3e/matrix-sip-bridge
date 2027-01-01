# FreePBX / Asterisk side (example)

What the bridge expects from the PBX, as set up and tested on FreePBX 14 / Asterisk 14 with
chan_pjsip. Addresses and names are examples; adapt them.

## The trunk to livekit-sip

A PJSIP trunk to livekit-sip (TCP is safer than UDP: INVITEs with SDP can exceed one UDP packet),
matched by livekit-sip's address only, `direct_media=no`, codecs `g722,alaw,ulaw`, and its own
context, `from-livekit`. livekit-sip needs an outbound trunk to the PBX with that name in the
bridge's config (`livekit.outbound_trunk`), and its `nat_1_to_1_ip` must be an address the PBX can
reach. Put livekit-sip's address in the PBX's local networks so it isn't NATed.

## Dialplan (`extensions_custom.conf`)

```
[from-livekit]
; LiveKit's leg of a call in that a Matrix user answered: to the bridge (more specific than the
; next pattern, so it matches first)
exten => _*7718XXXXXX,1,NoOp(SIP bridge: pickup ${EXTEN:5})
 same => n,Stasis(sip-bridge,pickup,${EXTEN:5})
 same => n,Hangup()
; Calls out: the Matrix user's extension becomes the caller ID (and FreePBX's AMPUSER)
exten => _[*+0-9].,1,Set(MXEXT=${PJSIP_HEADER(read,X-Matrix-Extension)})
 same => n,GotoIf($[${REGEX("^[0-9]{2,6}$" ${MXEXT})}]?ext:go)
 same => n(ext),Set(CALLERID(num)=${MXEXT})
 same => n,Set(AMPUSER=${MXEXT})
 same => n(go),Goto(from-internal,${EXTEN},1)

[from-internal-custom]
; Internal calls to a Matrix user's extension go to the bridge (FreePBX searches this context
; before ext-local)
exten => 201,1,Goto(sip-bridge-in,${EXTEN},1)

[sip-bridge-in]
; Held while Element rings; back here when nobody answered, the user declined, or the bridge isn't
; connected (STASISSTATUS FAILED)
exten => _X.,1,Stasis(sip-bridge,in,${EXTEN})
 same => n,Answer()
 same => n,Playback(vm-nobodyavail)
 same => n,Hangup()
```

Instead of the `Playback`, the call can go to voicemail or another phone. Calls from outside
reach the bridge when their inbound route (or a custom destination) goes to `sip-bridge-in,<ext>,1`.

## ARI

Turn on ARI (FreePBX: Advanced Settings, "Enable the Asterisk REST Interface"; Asterisk's HTTP
server on 8088), and give the bridge a user of its own in `ari_additional_custom.conf`:

```
[sip-bridge]
type=user
read_only=no
password_format=plain
password=<random>
```

Let only the bridge's address reach port 8088 (the PBX's firewall). Unless the network between them is
private, use Asterisk's HTTPS port (`https://pbx:8089`, `tlsenable` in `http.conf`): over plain HTTP the
password can be read on the way. The bridge's config names
the URL and user; the password is `SIPBRIDGE_ARI_PASSWORD`.

## Testing without a desk phone

A call file that calls the extension as an internal caller would, and connects whoever answers to
the echo test:

```
[sip-bridge-test-caller]
exten => _X.,1,Set(CALLERID(all)="Echo test" <4343>)
 same => n,Goto(from-internal,${EXTEN},1)
```

```
Channel: Local/201@sip-bridge-test-caller
CallerID: "Echo test" <4343>
WaitTime: 75
Context: from-internal
Extension: *43
Priority: 1
```

Write it to a temporary file and move it into `/var/spool/asterisk/outgoing/` (owned by the
asterisk user). The first call from a number makes the DM and invites the user; the second rings. With
double puppeting, the first one does too (README, "Ringing for the first call").
