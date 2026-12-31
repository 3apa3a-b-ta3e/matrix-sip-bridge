//go:build !goolm

package main

// The bot's encryption uses mautrix's pure-Go olm (the image is built without cgo): build and test
// with -tags goolm (GOFLAGS=-tags=goolm, as the Dockerfile and CI do).
var _ = build_with_tags_goolm
