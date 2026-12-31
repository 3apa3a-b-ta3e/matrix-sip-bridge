package main

import (
	"errors"
	"testing"
)

func TestNoSIPServer(t *testing.T) {
	if !noSIPServer(errors.New("twirp error unavailable: no response from servers")) {
		t.Error("LiveKit's no-server error not recognised")
	}
	if noSIPServer(errors.New("twirp error deadline_exceeded: 486 Busy Here")) {
		t.Error("a SIP failure taken for no server: it would dial twice")
	}
}
