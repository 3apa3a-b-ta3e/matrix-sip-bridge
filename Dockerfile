# matrix-sip-bridge: phone calls in Element through a FreePBX/Asterisk PBX (docs/DESIGN.md). The
# image tag is VERSION below (.github/workflows/image.yml pushes each version once); deployments
# name the tag. The build runs vet and the tests, once, on the machine that builds; the binary is pure
# Go and made there for each platform. Dependabot keeps the base images' digests up to date.
ARG VERSION=0.13.0
FROM --platform=$BUILDPLATFORM golang:1.26.11-alpine3.24@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS build
WORKDIR /src
# The bot's encryption: mautrix's pure-Go olm (no cgo)
ENV GOFLAGS=-tags=goolm CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY . ./
RUN go vet ./... && go test ./...
ARG VERSION TARGETOS TARGETARCH
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o /out/sip-bridge . && mkdir /out/data

# No RUN below: it would need an emulator for the other platforms. alpine comes with the CA
# certificates, and the bridge's user needs no name.
FROM alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
COPY --from=build --chown=10001:10001 /out/data /data
COPY --from=build /out/sip-bridge /usr/local/bin/sip-bridge
USER 10001:10001
EXPOSE 29350 5070/udp 5070/tcp
# Ready: the bot is set up, and the homeserver and LiveKit answer (README.md, "Monitoring"). It reads
# the config at the default path for the port to ask
HEALTHCHECK --interval=30s --timeout=10s --start-period=3m CMD ["/usr/local/bin/sip-bridge", "-healthcheck"]
ENTRYPOINT ["/usr/local/bin/sip-bridge"]
CMD ["-config", "/config/config.yaml"]
