package main

import (
	"context"
	"strings"
	"sync"
	"testing"
)

type fakeARI struct {
	mu  sync.Mutex
	log []string
}

func (f *fakeARI) add(s string) { f.mu.Lock(); f.log = append(f.log, s); f.mu.Unlock() }
func (f *fakeARI) has(s string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range f.log {
		if l == s {
			return true
		}
	}
	return false
}
func (f *fakeARI) Ring(_ context.Context, ch string) error     { f.add("ring " + ch); return nil }
func (f *fakeARI) Answer(_ context.Context, ch string) error   { f.add("answer " + ch); return nil }
func (f *fakeARI) Hangup(_ context.Context, ch string) error   { f.add("hangup " + ch); return nil }
func (f *fakeARI) Continue(_ context.Context, ch string) error { f.add("continue " + ch); return nil }
func (f *fakeARI) Bridge(_ context.Context, chs ...string) (string, error) {
	f.add("bridge " + strings.Join(chs, ","))
	return "br1", nil
}
func (f *fakeARI) DestroyBridge(_ context.Context, id string) error {
	f.add("destroy " + id)
	return nil
}

func newInboundBridge(t *testing.T) (*Bridge, *fakeMatrix, *fakeLiveKit, *fakeARI) {
	b, mx, lk := newTestBridge(t)
	b.cfg.Homeserver.Domain = "k"
	b.cfg.ARI.PickupPrefix = "*7718"
	a := &fakeARI{}
	b.pbx = a
	return b, mx, lk, a
}

func stasis(args ...string) ARIEvent {
	var ev ARIEvent
	ev.Type = "StasisStart"
	ev.Args = args
	return ev
}

func callIn(b *Bridge, ch, ext, number string) {
	ev := stasis("in", ext)
	ev.Channel.ID = ch
	ev.Channel.Caller.Number = number
	b.OnARI(ev)
}

func stasisEnd(b *Bridge, ch string) {
	var ev ARIEvent
	ev.Type = "StasisEnd"
	ev.Channel.ID = ch
	b.OnARI(ev)
}

// ringingRoom waits for the ring and returns the phone room.
func ringingRoom(t *testing.T, b *Bridge, mx *fakeMatrix, a *fakeARI, ch string) string {
	t.Helper()
	eventually(t, "ringback", func() bool { return a.has("ring " + ch) })
	eventually(t, "the ring in Element", func() bool { return mx.has("ring !new:k @u:k $member") })
	b.mu.Lock()
	defer b.mu.Unlock()
	if c := b.calls["!new:k"]; c == nil || c.state != ringing || c.notification != "$ring" {
		t.Fatalf("call not ringing: %+v", c)
	}
	return "!new:k"
}

func TestInboundAnswered(t *testing.T) {
	b, mx, lk, a := newInboundBridge(t)
	callIn(b, "ch1", "102", "+3725551234")
	room := ringingRoom(t, b, mx, a, "ch1")
	if !mx.has("ghost @sip_3725551234:k 3725551234 (phone)") || !mx.has("create @u:k") {
		t.Fatalf("ghost and room: %v", mx.log)
	}
	if pr, ok := b.rooms.Get(room); !ok || pr.Ghost != "@sip_3725551234:k" || pr.User != "@u:k" {
		t.Fatalf("room not recorded: %+v", pr)
	}

	// The user joins the call: LiveKit dials the pickup number as the ghost
	b.OnCallMember(context.Background(), room, "@u:k", map[string]any{"device_id": "D", "focus_active": map[string]any{}})
	var pickup string
	eventually(t, "LiveKit dialling the pickup", func() bool {
		lk.mu.Lock()
		defer lk.mu.Unlock()
		if len(lk.dialled) == 1 {
			pickup = lk.dialled[0].To
		}
		return pickup != ""
	})
	lk.mu.Lock()
	req := lk.dialled[0]
	lk.mu.Unlock()
	if !strings.HasPrefix(pickup, "*7718") || len(pickup) != 11 || req.Identity != "@sip_3725551234:k:SIPBRIDGE" ||
		req.Room != LiveKitRoom(room) || req.Extension != "" {
		t.Fatalf("pickup dial: %+v", req)
	}

	// FreePBX hands LiveKit's leg to Stasis: answered and bridged
	ev := stasis("pickup", pickup[5:])
	ev.Channel.ID = "lk1"
	b.OnARI(ev)
	lk.answer <- nil
	eventually(t, "bridged", func() bool { return a.has("bridge ch1,lk1") })
	if !a.has("answer ch1") || !a.has("answer lk1") {
		t.Fatalf("not answered: %v", a.log)
	}
	eventually(t, "connected", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.calls[room] != nil && b.calls[room].state == connected
	})

	// The caller hangs up: LiveKit's leg goes too, the membership is cleared
	stasisEnd(b, "ch1")
	eventually(t, "the end", func() bool { return mx.has("notice " + room + " Call with 3725551234 ended") })
	if !a.has("hangup lk1") || !a.has("destroy br1") || a.has("hangup ch1") || !mx.has("membership clear "+room) {
		t.Fatalf("cleanup: ari %v matrix %v", a.log, mx.log)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.calls)+len(b.channels)+len(b.pickups) != 0 {
		t.Fatalf("left over: %v %v %v", b.calls, b.channels, b.pickups)
	}
}

func TestInboundUserHangsUp(t *testing.T) {
	b, mx, lk, a := newInboundBridge(t)
	callIn(b, "ch1", "102", "201")
	room := ringingRoom(t, b, mx, a, "ch1")
	b.OnCallMember(context.Background(), room, "@u:k", map[string]any{"device_id": "D", "focus_active": map[string]any{}})
	eventually(t, "pickup dialled", func() bool { lk.mu.Lock(); defer lk.mu.Unlock(); return len(lk.dialled) == 1 })
	lk.mu.Lock()
	id := lk.dialled[0].To[5:]
	lk.mu.Unlock()
	ev := stasis("pickup", id)
	ev.Channel.ID = "lk1"
	b.OnARI(ev)
	lk.answer <- nil
	eventually(t, "bridged", func() bool { return a.has("bridge ch1,lk1") })

	b.OnCallMember(context.Background(), room, "@u:k", map[string]any{})
	eventually(t, "hung up", func() bool { return a.has("hangup ch1") && a.has("hangup lk1") })
	if !mx.has("notice " + room + " Call with 201 ended") {
		t.Fatalf("no end notice: %v", mx.log)
	}
}

func TestInboundDeclined(t *testing.T) {
	b, mx, _, a := newInboundBridge(t)
	callIn(b, "ch1", "102", "201")
	room := ringingRoom(t, b, mx, a, "ch1")
	b.OnDecline(room, "@someone:k", "$ring") // not the user: ignored
	b.OnDecline(room, "@u:k", "$other")      // another ring: ignored
	if a.has("continue ch1") {
		t.Fatal("handed back on someone else's decline")
	}
	b.OnDecline(room, "@u:k", "$ring")
	eventually(t, "handed back", func() bool { return a.has("continue ch1") })
	if !mx.has("membership clear "+room) || !mx.has("notice "+room+" Missed call from 201 (declined).") {
		t.Fatalf("matrix: %v", mx.log)
	}
}

func TestInboundNoAnswer(t *testing.T) {
	b, mx, _, a := newInboundBridge(t)
	b.cfg.LiveKit.RingSeconds = 1
	callIn(b, "ch1", "102", "201")
	room := ringingRoom(t, b, mx, a, "ch1")
	eventually(t, "handed back", func() bool { return a.has("continue ch1") })
	// the notice follows the hand-back
	eventually(t, "missed", func() bool { return mx.has("notice " + room + " Missed call from 201 (no answer).") })
}

func TestInboundCallerGivesUp(t *testing.T) {
	b, mx, _, a := newInboundBridge(t)
	callIn(b, "ch1", "102", "201")
	room := ringingRoom(t, b, mx, a, "ch1")
	b.OnCallMember(context.Background(), room, "@u:k", map[string]any{}) // the user isn't in the call: no effect
	stasisEnd(b, "ch1")
	eventually(t, "missed", func() bool { return mx.has("notice " + room + " Missed call from 201 (they hung up).") })
	if a.has("continue ch1") || a.has("hangup ch1") {
		t.Fatalf("touched a gone channel: %v", a.log)
	}
}

func TestInboundUnknownExtensionAndBusy(t *testing.T) {
	b, mx, _, a := newInboundBridge(t)
	callIn(b, "ch0", "999", "201")
	eventually(t, "unknown extension handed back", func() bool { return a.has("continue ch0") })

	callIn(b, "ch1", "102", "201")
	room := ringingRoom(t, b, mx, a, "ch1")
	callIn(b, "ch2", "102", "201") // same number again while ringing
	eventually(t, "busy handed back", func() bool { return a.has("continue ch2") })
	eventually(t, "missed", func() bool { return mx.has("notice " + room + " Missed call from 201 (you were in a call).") })
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.calls[room].channel != "ch1" {
		t.Fatal("the first call was replaced")
	}
}

func TestInboundStrayPickupAndAnonymous(t *testing.T) {
	b, mx, _, a := newInboundBridge(t)
	ev := stasis("pickup", "123456")
	ev.Channel.ID = "lkX"
	b.OnARI(ev)
	eventually(t, "stray pickup hung up", func() bool { return a.has("hangup lkX") })

	callIn(b, "ch1", "102", "")
	eventually(t, "ring", func() bool { return mx.has("ring !new:k @u:k") })
	if !mx.has("ghost @sip_anonymous:k Unknown number (phone)") {
		t.Fatalf("anonymous ghost: %v", mx.log)
	}
}

func TestInboundUserLeftTheRoom(t *testing.T) {
	b, mx, _, a := newInboundBridge(t)
	// A phone room for 4343 the user has left: the call rings in a new room, the old one is
	// forgotten and the ghost leaves it
	_ = b.rooms.Set("!old:k", PhoneRoom{Ghost: "@sip_4343:k", User: "@u:k"})
	mx.mu.Lock()
	mx.members = map[string]string{"!old:k": "leave"}
	mx.mu.Unlock()
	callIn(b, "ch1", "102", "4343")
	ringingRoom(t, b, mx, a, "ch1")
	if !mx.has("leave !old:k") || !mx.has("create @u:k") {
		t.Fatalf("matrix log %v", mx.log)
	}
	if _, ok := b.rooms.Get("!old:k"); ok {
		t.Fatal("the old room is still a phone room")
	}
}

func TestOnUserLeft(t *testing.T) {
	b, mx, _, _ := newInboundBridge(t)
	_ = b.rooms.Set("!r:k", PhoneRoom{Ghost: "@sip_4343:k", User: "@u:k"})
	b.OnUserLeft(context.Background(), "!r:k", "@sip_4343:k") // the ghost itself: nothing
	b.OnUserLeft(context.Background(), "!x:k", "@u:k")        // not a phone room: nothing
	if _, ok := b.rooms.Get("!r:k"); !ok || mx.has("leave") {
		t.Fatal("forgot the room for someone else's leave")
	}
	b.OnUserLeft(context.Background(), "!r:k", "@u:k")
	if _, ok := b.rooms.Get("!r:k"); ok || !mx.has("leave !r:k") {
		t.Fatalf("the user left: room kept, or the ghost stayed (%v)", mx.log)
	}
}
