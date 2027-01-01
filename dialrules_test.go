package main

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func newTestLogger() zerolog.Logger { return zerolog.New(io.Discard) }

func TestDialRules(t *testing.T) {
	c, err := loadTestConfig(t, `
ari: { pickup_prefix: "*7718" }
dialling:
  deny: ["^7900", "^\\*98"]
users:
  "@plain:k": { extension: "101" }
  "@out:k": { extension: "102", outside: true }
  "@some:k": { extension: "103", allow: ["2\\d\\d", "1555\\d{7}"] }
  "@less:k": { extension: "104", outside: true, deny: ["^1555"] }
`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		user, dial string
		ok         bool
	}{
		{"@plain:k", "201", true}, {"@plain:k", "15551234567", false}, {"@plain:k", "*43", true},
		{"@out:k", "15551234567", true}, {"@out:k", "79001234567", false}, {"@out:k", "*981", false},
		{"@out:k", "*7718000001", false}, // a call in's pickup number
		{"@some:k", "201", true}, {"@some:k", "15551234567", true}, {"@some:k", "301", false},
		{"@some:k", "2015", false}, // the whole number has to match
		{"@less:k", "15551234567", false}, {"@less:k", "4412345678", true},
	} {
		if why := c.refusal(c.Users[tc.user], tc.dial); (why == "") != tc.ok {
			t.Errorf("%s dialling %s: %q, want allowed %v", tc.user, tc.dial, why, tc.ok)
		}
	}
	// An allow list for everyone narrows what outside gives
	c, err = loadTestConfig(t, `
dialling: { allow: ["\\d{3}", "1\\d+"] }
users: { "@out:k": { extension: "102", outside: true }, "@plain:k": { extension: "101" } }
`)
	if err != nil {
		t.Fatal(err)
	}
	for dial, want := range map[string][2]bool{"201": {true, true}, "15551234567": {true, false}, "4412345678": {false, false}} {
		if got := [2]bool{c.refusal(c.Users["@out:k"], dial) == "", c.refusal(c.Users["@plain:k"], dial) == ""}; got != want {
			t.Errorf("%s: %v, want %v", dial, got, want)
		}
	}
}

func TestDialConfigErrors(t *testing.T) {
	for extra, want := range map[string]string{
		`dialling: { allow: ["(1"] }`:                          "dialling.allow",
		`dialling: { deny: ["9*"] }`:                           "matches every number",
		`users: { "@a:k": { extension: "101", deny: ["["] } }`: "users.@a:k.deny",
		`limits: { max_concurrent: -1 }`:                       "limits.max_concurrent",
	} {
		if _, err := loadTestConfig(t, extra+"\n"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error about %s", extra, err, want)
		}
	}
	c, err := loadTestConfig(t, "limits: { max_minutes: 0 }\n")
	if err != nil {
		t.Fatal(err)
	}
	if l := c.Limits; l.concurrent() != 2 || l.perHour() != 60 || l.total() != 0 || l.callLength() != 0 {
		t.Fatalf("limits %d %d %d %v", l.concurrent(), l.perHour(), l.total(), l.callLength())
	}
}

func TestCallLimits(t *testing.T) {
	b, mx, lk := newTestBridge(t)
	now := time.Now()
	b.now = func() time.Time { return now }
	three := 3
	b.cfg.Limits.MaxPerHour = &three
	ctx := context.Background()
	dial := func(room string) {
		b.OnInvite(ctx, room, "@sip_102:k", "@u:k")
		b.OnCallMember(ctx, room, "@u:k", left)
		b.OnCallMember(ctx, room, "@u:k", joined)
	}
	dial("!1:k")
	dial("!2:k")
	dial("!3:k")
	if !mx.has("notice !3:k Not calling 102: you have 2 calls already") {
		t.Fatalf("log %v", mx.log)
	}
	b.OnCallMember(ctx, "!1:k", "@u:k", left)
	b.OnCallMember(ctx, "!2:k", "@u:k", left)
	dial("!3:k")
	b.OnCallMember(ctx, "!3:k", "@u:k", left)
	dial("!4:k")
	if !mx.has("notice !4:k Not calling 102: you have made 3 calls in the last hour") {
		t.Fatalf("log %v", mx.log)
	}
	now = now.Add(61 * time.Minute)
	dial("!4:k")
	eventually(t, "the calls that were allowed", func() bool { return lk.count() == 4 })
	one := 1
	b.cfg.Limits.MaxTotal = &one
	b.OnInvite(ctx, "!5:k", "@sip_102:k", "@boss:k")
	b.OnCallMember(ctx, "!5:k", "@boss:k", joined)
	if !mx.has("notice !5:k Not calling 102: all lines are in use") {
		t.Fatalf("log %v", mx.log)
	}
}
