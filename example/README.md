# Quick start

A Matrix server that can make and take phone calls, on one machine: Synapse, Element Web, Element Call's
servers (LiveKit), livekit-sip and the bridge. The bridge logs in to your PBX or SIP provider with your SIP
account, as a phone would, so nothing changes there.

If you have a homeserver with Element Call already, see [below](#if-you-have-some-of-it-already).

## What you need

- A Linux machine with a public IPv4 address and [Docker](https://docs.docker.com/engine/install/), with
  Compose 2.23.1 or later (`docker compose version`).
- Two names that point to it: `example.com` and `element.example.com`, with a domain of your own. The
  first is the Matrix server's name (`@alice:example.com`) and **can't be changed later**.
- A SIP account: server, username and password.
- These ports open to the internet:

| Port | For |
|---|---|
| 80/tcp, 443/tcp, 443/udp | HTTPS, and getting the certificates |
| 7881/tcp, 7882/udp | the calls' audio, from Element |
| 10000-10099/udp | the calls' audio, from the PBX (only its address needs to get in) |

## Start it

1. Get the files:

   ```bash
   git clone https://github.com/3apa3a-b-ta3e/matrix-sip-bridge && cd matrix-sip-bridge/example
   ```

2. Make `.env`, which gets random secrets, then set `DOMAIN`, `PUBLIC_IP` and `PBX` in it:

   ```bash
   ./setup.sh
   ```

3. Once: tell LiveKit to send the calls to the bridge.

   ```bash
   docker compose run --rm create-trunk
   ```

4. Start everything:

   ```bash
   docker compose up -d
   ```

5. Make a user. It asks for a name and a password:

   ```bash
   docker compose exec synapse register_new_matrix_user -c /config/homeserver.yaml http://localhost:8008
   ```

## Call

1. Log in at `https://element.example.com`, or in Element X with the server `example.com`.
2. Start a chat with `@sipbot:example.com` and send `login`. The bot asks for the SIP server, username and
   password, and says when the account is registered. Add `;transport=tls` to the server if your PBX can do
   TLS: then the signalling is encrypted, and the audio too if it offers SRTP.
3. Send `call-to` and a number, for example `call-to *43` (the echo test of Asterisk and FreePBX). Open the
   room that the bot makes, and start a voice call.
4. Calls to the SIP account ring in Element.

Everyone with an account on this server can log in like this, but only to the server in `PBX`. They can then
call every number that the PBX allows that account. To allow less, add
[`dialling` and `limits`](../README.md#what-may-be-dialled) to the bridge's config.

## Good to know

- **Settings** are at the end of `docker-compose.yml`. Compose doesn't notice changes there, so name the
  service whose settings you have changed:

  ```bash
  docker compose up -d --force-recreate sip-bridge
  ```

- **The PBX runs on the same machine,** outside this Compose project: its calls come from Docker's own
  address then. Add `calls_from: [172.29.5.1]` under `sip` in the bridge's config, or log in with
  `;transport=tcp`, which needs nothing.
- **An office PBX over a VPN:** set `SIP_MEDIA_IP` in `.env` to this machine's address in the VPN. Otherwise
  the PBX sends the audio to `PUBLIC_IP`.
- **Updating:** change the versions in `docker-compose.yml`, and read the bridge's
  [changelog](../CHANGELOG.md). Then `docker compose pull && docker compose up -d`.
- **Backups:** `.env` and the volumes, above all `synapse` (the server's signing key), `postgres` and
  `sip-bridge`. Without `CREDENTIALS_KEY`, users have to log in to their SIP accounts again.
- Treat `.env` like an administrator's password: with it, anyone can act as every user of the server.

## When something doesn't work

`docker compose ps` shows what runs, and `docker compose logs sip-bridge` what the bridge says.

| What you see | Look at |
|---|---|
| The browser warns about the certificate | `docker compose logs caddy`: both names have to point here, and port 80 has to be open |
| `no outbound trunk named "bridge"` | step 3 is missing |
| The bot says that the registration failed | the server, its port and transport; `PBX` has to be the name or address that you gave the bot |
| The call is answered, but silent | `PUBLIC_IP`, `SIP_MEDIA_IP`, and the UDP ports above |
| `INVITE for an account from an address that isn't its server's` | the provider calls from other addresses: add them as `calls_from` under `sip` |
| `Address family not supported` from `element` | Element's image needs IPv6 to be there, even if you don't use it: don't switch it off in the kernel |

## If you have some of it already

Take `sip-bridge`, `livekit-sip` and `create-trunk` with their configs, and put in your own addresses and
LiveKit key. What the rest has to have:

- **LiveKit:** `redis` in its config, and the same Redis with the same `db` for livekit-sip.
- **lk-jwt-service** 0.10 or later. `livekit.service_url` in the bridge's config is its address exactly as
  Synapse has it in `matrix_rtc`.
- **Synapse:** `sip-bridge-registration` in `app_service_config_files`, and the three
  `experimental_features` for the bot in encrypted chats. If you have a double puppeting appservice for
  other bridges, use its token.
- **Element Web:** `element_call.use_exclusively`.
- **The network:** `trunk_from` is livekit-sip's address as the bridge sees it, so it has to be a fixed one.

An Asterisk that the bridge controls itself, without SIP accounts, is the other way to connect a PBX: see
the [README](../README.md#what-it-needs).
