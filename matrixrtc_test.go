package main

import (
	"testing"
	"time"
)

func TestLiveKitRoom(t *testing.T) {
	// printf '["!abc:example.org","m.call#room"]' | openssl dgst -sha256 -binary | base64
	// (lk-jwt-service 0.10's formula), without the padding
	if got := LiveKitRoom("!abc:example.org"); got != "AMKs3bF7VX3BkbnaHH0uYnjK997i1lktlp9aSIHrgGQ" {
		t.Errorf("LiveKitRoom = %q", got)
	}
}

func TestMembership(t *testing.T) {
	if k := MembershipStateKey("@sip_102:example.com", "SIPBRIDGE"); k != "_@sip_102:example.com_SIPBRIDGE_m.call" {
		t.Errorf("state key %q", k)
	}
	c := MembershipContent("!r:k", "@sip_102:k", "SIPBRIDGE", "https://rtc.example/livekit/jwt", time.Second, time.Time{})
	if c["membershipID"] != "@sip_102:k:SIPBRIDGE" || c["call_id"] != "" || !IsActiveMembership(c) {
		t.Errorf("content %v", c)
	}
	if _, ok := c["created_ts"]; ok || c["expires"] != int64(1000) {
		t.Errorf("the first version: %v", c)
	}
	if c = MembershipContent("!r:k", "@sip_102:k", "SIPBRIDGE", "", time.Second, time.UnixMilli(5)); c["created_ts"] != int64(5) {
		t.Errorf("a later version: %v", c)
	}
	if IsActiveMembership(map[string]any{}) {
		t.Error("{} is active")
	}
}
