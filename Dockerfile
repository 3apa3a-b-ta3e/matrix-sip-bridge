# matrix-sip-bridge: phone calls in Element through a FreePBX/Asterisk PBX (docs/DESIGN.md). The
# image tag is VERSION below (.github/workflows/image.yml pushes each version once); deployments
# name the tag. The build runs vet and the tests.
ARG VERSION=0.11.0
FROM golang:1.26.11-alpine3.24 AS build
WORKDIR /src
# The bot's encryption: mautrix's pure-Go olm (no cgo)
ENV GOFLAGS=-tags=goolm
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN go vet ./... && go test ./... && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /sip-bridge .

FROM alpine:3.24.4
RUN apk add --no-cache ca-certificates && adduser -D -H -u 10001 sipbridge && install -d -o sipbridge /data
COPY --from=build /sip-bridge /usr/local/bin/sip-bridge
USER sipbridge
EXPOSE 29350 5070/udp 5070/tcp
ENTRYPOINT ["/usr/local/bin/sip-bridge"]
CMD ["-config", "/config/config.yaml"]
