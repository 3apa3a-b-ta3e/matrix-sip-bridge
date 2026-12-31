package main

import "testing"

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
	c := MembershipContent("!r:k", "@sip_102:k", "SIPBRIDGE", "https://rtc.example/livekit/jwt", 1000)
	if c["membershipID"] != "@sip_102:k:SIPBRIDGE" || c["call_id"] != "" || !IsActiveMembership(c) {
		t.Errorf("content %v", c)
	}
	if IsActiveMembership(map[string]any{}) {
		t.Error("{} is active")
	}
}
