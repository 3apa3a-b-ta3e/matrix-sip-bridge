# Security

## Reporting a vulnerability

Please report it privately: on GitHub, open the
[Security tab](https://github.com/3apa3a-b-ta3e/matrix-sip-bridge/security) of this repository and choose
**Report a vulnerability**. Only the maintainer sees the report, and we can talk about it and prepare the fix
there. If that button isn't there, open an issue that only says that you have found a security problem, without
any details, and you'll get a private way to send them.

Helpful to know:

- the bridge's version (`sip-bridge -version`) and the mode (`register` or `ari`);
- what an attacker needs (a Matrix account on this server or on another one, access to the SIP side, …) and
  what they gain;
- how to reproduce it. Leave out passwords, tokens, phone numbers and real addresses, in logs too.

There's no promised response time and no bounty. A fix comes as a new
release, with the problem described in the [changelog](CHANGELOG.md), and with your name if you like.

Problems in Synapse, LiveKit, livekit-sip, lk-jwt-service, Element or Asterisk belong to those projects. If you
aren't sure, report them here.

## Supported versions

Only the [newest release](https://github.com/3apa3a-b-ta3e/matrix-sip-bridge/releases/latest) gets fixes.

## What has to stay secret

| What | Whoever has it can |
|---|---|
| `SIPBRIDGE_LIVEKIT_SECRET` | join, hear and end every call on the LiveKit server, and in ARI mode place calls over its trunk to the PBX |
| `SIPBRIDGE_DOUBLE_PUPPET_TOKEN` | act as any user that its registration names, usually everyone on the homeserver |
| `as_token` and `hs_token` in the registration | act as the bot and the phone numbers, and send the bridge forged events |
| `SIPBRIDGE_CREDENTIALS_KEY` **and** the files in `/data` | use the SIP accounts of the users who logged in through the bot, and read the bot's encrypted chats |
| `SIPBRIDGE_ARI_PASSWORD` | control the PBX's calls through ARI, as far as that user may |
| `SIPBRIDGE_SIP_PASSWORD_…` | use that SIP account, and make calls that cost money |

Backups of these are as sensitive as the originals. `/data` also has the phone numbers that were called and that
called (`rooms.json`).

## What to expect

- **Calls aren't end-to-end encrypted.** LiveKit, livekit-sip and the PBX can hear them, and the phone rooms are
  unencrypted. The way from the bridge and livekit-sip to the PBX is only encrypted with TLS and SRTP
  ([docs/REGISTRATION.md](docs/REGISTRATION.md#tls)).
- **Logs** name users and phone numbers. Passwords, tokens and keys aren't meant to get into them: if you see
  one, please report it.
- Calls cost money: limit what may be dialled, here ([README](README.md#what-may-be-dialled)) and above all in
  the PBX.
