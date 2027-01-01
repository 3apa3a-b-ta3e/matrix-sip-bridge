package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"maunium.net/go/mautrix/appservice"
)

// What the bridge asks the homeserver for, through mautrix's client.
func TestMatrixRequests(t *testing.T) {
	hs := &fakeHomeserver{t: t, state: map[string]map[string]any{}}
	srv := httptest.NewServer(hs)
	defer srv.Close()
	as, err := appservice.CreateFull(appservice.CreateOpts{HomeserverDomain: "example.com", HomeserverURL: srv.URL,
		Registration: &appservice.Registration{ID: "x", AppToken: "as-token", ServerToken: "hs-token", SenderLocalpart: "sipbot"}})
	if err != nil {
		t.Fatal(err)
	}
	m, ctx := asMatrix{as: as}, context.Background()
	const ghost, room, user = "@sip_201:example.com", "!r:example.com", "@ann:example.com"
	must := func(what string, err error, parts ...string) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
		if len(parts) > 0 && !hs.saw(parts...)() {
			t.Errorf("%s: no request with %q", what, parts)
		}
	}

	must("join", m.Join(ctx, ghost, room), ghost+" POST", "join")
	must("decline", m.Decline(ctx, ghost, "!other:example.com", "not for you"), ghost, "!other:example.com/leave", "not for you")
	must("leave", m.Leave(ctx, ghost, room), ghost, room+"/leave")
	must("notice", m.Notice(ctx, ghost, room, "hello"), ghost, "send/m.room.message", `"m.notice"`, "hello")
	must("redact", m.Redact(ctx, ghost, room, "$digits"), ghost, "redact/$digits")
	must("ghost", m.EnsureGhost(ctx, ghost, "201 (phone)"), ghost, "displayname", "201 (phone)")

	// Nothing set yet: no errors
	if enc, err := m.Encrypted(ctx, ghost, room); enc || err != nil {
		t.Errorf("encrypted: %v %v", enc, err)
	}
	if in, err := m.InCall(ctx, ghost, room); in || err != nil {
		t.Errorf("in a call: %v %v", in, err)
	}
	if ms, err := m.Membership(ctx, ghost, room, user); ms != "" || err != nil {
		t.Errorf("membership: %q %v", ms, err)
	}
	hs.set(func() {
		hs.state[room+" m.room.encryption "] = map[string]any{"algorithm": "m.megolm.v1.aes-sha2"}
		hs.state[room+" m.room.member "+user] = map[string]any{"membership": "join"}
	})
	if enc, err := m.Encrypted(ctx, ghost, room); !enc || err != nil {
		t.Errorf("encrypted: %v %v", enc, err)
	}
	if ms, err := m.Membership(ctx, ghost, room, user); ms != "join" || err != nil {
		t.Errorf("membership: %q %v", ms, err)
	}

	id, err := m.SetMembership(ctx, ghost, room, MembershipContent(room, ghost, ghostDevice, "https://rtc", time.Hour, time.Time{}))
	must("call membership", err, ghost, "state/"+callMemberType+"/"+MembershipStateKey(ghost, ghostDevice))
	if in, err := m.InCall(ctx, ghost, room); !in || err != nil {
		t.Errorf("in a call: %v %v", in, err)
	}
	must("missed call", m.Tell(ctx, ghost, room, user, "Missed"), ghost, "send/m.room.message", `"m.text"`, `"m.mentions":{"user_ids":["`+user)
	_, err = m.Notify(ctx, ghost, room, user, id, 30*time.Second)
	must("ring", err, ghost, "send/org.matrix.msc4075.rtc.notification", `"ring"`, `"lifetime":30000`, id, user)

	// The phone room: the user can't turn encryption on, and the creator isn't in the power levels
	if r, err := m.CreatePhoneRoom(ctx, ghost, user); err != nil || r != "!new:example.com" {
		t.Errorf("phone room: %q %v", r, err)
	}
	if _, err := m.CreateDM(ctx, "@sipbot:example.com", user, "the bot", true, true); err != nil {
		t.Error(err)
	}
	hs.mu.Lock()
	defer hs.mu.Unlock()
	var made []map[string]any
	for _, l := range hs.log {
		if _, body, ok := strings.Cut(l, " POST createRoom "); ok {
			var c map[string]any
			if err := json.Unmarshal([]byte(body), &c); err != nil {
				t.Fatal(err)
			}
			made = append(made, c)
		}
	}
	if len(made) != 2 {
		t.Fatalf("%d rooms made", len(made))
	}
	levels := made[0]["power_level_content_override"].(map[string]any)
	users, events := levels["users"].(map[string]any), levels["events"].(map[string]any)
	if users[user] != 50.0 || len(users) != 1 || events["m.room.encryption"] != 100.0 || events[callMemberType] != 0.0 || made[0]["initial_state"] != nil {
		t.Errorf("phone room: %v", made[0])
	}
	if levels := made[1]["power_level_content_override"].(map[string]any); levels["invite"] != 100.0 || made[1]["initial_state"] == nil {
		t.Errorf("bot's room: %v", made[1])
	}
}
