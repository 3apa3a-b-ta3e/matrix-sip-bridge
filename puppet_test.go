package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"maunium.net/go/mautrix/appservice"
)

// With double puppeting, the first call from a new number rings: the user is in the room before it does.
func TestFirstCallRings(t *testing.T) {
	order := func(mx *fakeMatrix) string {
		mx.mu.Lock()
		defer mx.mu.Unlock()
		var got []string
		for _, l := range mx.log {
			for _, what := range []string{"create", "accept", "ring"} {
				if strings.HasPrefix(l, what+" ") {
					got = append(got, what)
				}
			}
		}
		return strings.Join(got, " ")
	}
	t.Run("a new number", func(t *testing.T) {
		b, mx, _, a := newInboundBridge(t)
		mx.puppet = true
		callIn(b, "ch1", "102", "4343")
		ringingRoom(t, b, mx, a, "ch1")
		if got := order(mx); got != "create accept ring" {
			t.Errorf("order: %s", got)
		}
		if !mx.has("accept !new:k @u:k") || !mx.has("notice !new:k Calls with 4343 happen here (not end-to-end encrypted). During a call") {
			t.Errorf("log %v", mx.log)
		}
	})
	t.Run("an invitation nobody accepted", func(t *testing.T) {
		b, mx, _, a := newInboundBridge(t)
		mx.puppet = true
		_ = b.rooms.Set("!new:k", PhoneRoom{Ghost: "@sip_4343:k", User: "@u:k"})
		mx.members = map[string]string{"!new:k": "invite"}
		callIn(b, "ch1", "102", "4343")
		ringingRoom(t, b, mx, a, "ch1")
		if got := order(mx); got != "accept ring" {
			t.Errorf("order: %s", got)
		}
	})
	t.Run("a room the user is in", func(t *testing.T) {
		b, mx, _, a := newInboundBridge(t)
		mx.puppet = true
		_ = b.rooms.Set("!new:k", PhoneRoom{Ghost: "@sip_4343:k", User: "@u:k"})
		callIn(b, "ch1", "102", "4343")
		ringingRoom(t, b, mx, a, "ch1")
		if got := order(mx); got != "ring" {
			t.Errorf("order: %s", got)
		}
	})
	for name, set := range map[string]func(*fakeMatrix){
		"off":       func(*fakeMatrix) {},
		"it failed": func(mx *fakeMatrix) { mx.puppet, mx.acceptErr = true, errors.New("no") },
	} {
		t.Run(name, func(t *testing.T) { // as before: an invitation, and the text says so
			b, mx, _, a := newInboundBridge(t)
			set(mx)
			callIn(b, "ch1", "102", "4343")
			ringingRoom(t, b, mx, a, "ch1")
			if !mx.has("notice !new:k Calls with 4343 happen here (not end-to-end encrypted). Accept this invitation") {
				t.Errorf("log %v", mx.log)
			}
		})
	}
}

func TestPhoneRoomsWithDoublePuppeting(t *testing.T) {
	ctx := context.Background()
	b, mx, _ := newTestBridge(t)
	mx.puppet = true
	if got := b.CallTo(ctx, "@u:k", "102"); !strings.Contains(got, "Here is your room for 102") || strings.Contains(got, "accept") {
		t.Errorf("call-to: %q", got)
	}
	b, mx, _ = newTestBridge(t)
	mx.puppet = true
	mx.encrypted = map[string]bool{"!enc:k": true}
	b.OnInvite(ctx, "!enc:k", "@sip_102:k", "@u:k")
	if !mx.has("notice !enc:k Phone calls can't be end-to-end encrypted, so calls to 102 happen in a separate, unencrypted room: it's among your chats now.\nhttps://matrix.to/#/!new:k") {
		t.Errorf("log %v", mx.log)
	}
}

// What is asked of the homeserver as the user.
func TestPuppetRequests(t *testing.T) {
	const ghost, room, user = "@sip_201:example.com", "!r:example.com", "@ann:example.com"
	var (
		mu     sync.Mutex
		direct string // m.direct; empty: never set
		refuse string // the path that is refused
		log    []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer puppet-token" || r.URL.Query().Get("user_id") != user {
			t.Errorf("not as the user: %s, %s", r.URL, r.Header.Get("Authorization"))
		}
		log = append(log, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case refuse != "" && strings.Contains(r.URL.Path, refuse):
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"errcode":"M_FORBIDDEN","error":"no"}`)
		case strings.HasSuffix(r.URL.Path, "/join"):
			_, _ = io.WriteString(w, `{"room_id":"`+room+`"}`)
		case r.Method == http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			direct = string(body)
			_, _ = io.WriteString(w, `{}`)
		case direct == "":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"errcode":"M_NOT_FOUND","error":"none"}`)
		default:
			_, _ = io.WriteString(w, direct)
		}
	}))
	defer srv.Close()
	as, err := appservice.CreateFull(appservice.CreateOpts{HomeserverDomain: "example.com", HomeserverURL: srv.URL,
		Registration: &appservice.Registration{ID: "x", AppToken: "as-token", ServerToken: "hs-token", SenderLocalpart: "sipbot"}})
	if err != nil {
		t.Fatal(err)
	}
	m, ctx := asMatrix{as: as, puppet: &puppet{as: as, token: "puppet-token", domain: "example.com"}}, context.Background()

	for _, c := range []struct{ name, before, refuse, after, err string }{
		{name: "never set", after: `{"` + ghost + `":["` + room + `"]}`},
		{name: "null", before: `null`, after: `{"` + ghost + `":["` + room + `"]}`},
		{name: "others stay", before: `{"@bob:example.com":["!b:example.com"],"odd":{"x":1}}`,
			after: `{"@bob:example.com":["!b:example.com"],"odd":{"x":1},"` + ghost + `":["` + room + `"]}`},
		{name: "an older room stays", before: `{"` + ghost + `":["!old:example.com"]}`, after: `{"` + ghost + `":["!old:example.com","` + room + `"]}`},
		{name: "marked already", before: `{"` + ghost + `":["` + room + `"]}`, after: `{"` + ghost + `":["` + room + `"]}`},
		{name: "unreadable: left alone", before: `{"` + ghost + `":"?"}`, after: `{"` + ghost + `":"?"}`, err: "direct chat"},
		{name: "can't be read: left alone", before: `{"a":["b"]}`, refuse: "account_data", after: `{"a":["b"]}`, err: "direct chat"},
		{name: "may not join", refuse: "/join", err: "joining as the user"},
	} {
		t.Run(c.name, func(t *testing.T) {
			mu.Lock()
			direct, refuse, log = c.before, c.refuse, nil
			mu.Unlock()
			ok, err := m.Accept(ctx, ghost, room, user)
			if joined := c.refuse != "/join"; ok != joined {
				t.Errorf("joined %v, want %v", ok, joined)
			}
			if (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
				t.Errorf("error %v, want %q", err, c.err)
			}
			mu.Lock()
			defer mu.Unlock()
			var got, want any
			_ = json.Unmarshal([]byte(direct), &got)
			_ = json.Unmarshal([]byte(c.after), &want)
			g, _ := json.Marshal(got)
			if w, _ := json.Marshal(want); string(g) != string(w) {
				t.Errorf("m.direct %s, want %s", g, w)
			}
			if len(log) == 0 || log[0] != "POST /_matrix/client/v3/rooms/"+room+"/join" {
				t.Errorf("requests %v", log)
			}
		})
	}

	// Nothing is asked for users of other servers, or without a token
	log = nil
	if ok, err := m.Accept(ctx, ghost, room, "@ann:elsewhere.com"); ok || err != nil {
		t.Errorf("another server's user: %v %v", ok, err)
	}
	if ok, err := (asMatrix{as: as}).Accept(ctx, ghost, room, user); ok || err != nil {
		t.Errorf("without a token: %v %v", ok, err)
	}
	if len(log) != 0 {
		t.Errorf("requests %v", log)
	}
}
