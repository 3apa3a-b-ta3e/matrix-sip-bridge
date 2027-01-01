#!/bin/sh
# Makes .env from .env.example, with random secrets. What .env has already stays as it is.
set -eu
umask 077
cd "$(dirname "$0")"
[ -f .env ] || cp .env.example .env
chmod 600 .env
for name in $(sed -n 's/^\([A-Z_]*\)=$/\1/p' .env | grep -v '^SIP_MEDIA_IP$'); do
	value=$(openssl rand -hex 32)
	sed -i.old "s/^$name=\$/$name=$value/" .env
	rm -f .env.old
	echo "$name: made"
done
echo "Now set DOMAIN, PUBLIC_IP and PBX in $(pwd)/.env"
