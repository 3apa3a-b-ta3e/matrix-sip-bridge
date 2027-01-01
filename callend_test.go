package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Calls that must not start, and calls that must end (cleanup.go, watch).

// lastMembership is the state the ghost's membership was left in.
func (f *fakeMatrix) lastMembership() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	last := ""
	for _, l := range f.log {
		if strings.HasPrefix(l, "membership ") {
			last = strings.Fields(l)[1]
		}
	}
	return last
}

func (b *Bridge) up(room string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[room] != nil && b.calls[room].state == connected
}

func (b *Bridge) busy() int { b.mu.Lock(); defer b.mu.Unlock(); return len(b.calls) }

// slowMatrix holds up making rooms, or publishing memberships, until its gate opens.
type slowMatrix struct {
	*fakeMatrix
	createGate, memberGate chan struct{}
}

func (s *slowMatrix) CreatePhoneRoom(ctx context.Context, g, u string) (string, error) {
	if s.createGate != nil {
		<-s.createGate
	}
	return s.fakeMatrix.CreatePhoneRoom(ctx, g, u)
}

func (s *slowMatrix) SetMembership(ctx context.Context, g, r string, c map[string]any) (string, error) {
	if s.memberGate != nil && len(c) > 0 {
		<-s.memberGate
	}
	return s.fakeMatrix.SetMembership(ctx, g, r, c)
}

// callOut has @u:k call 102 in !r:k, answered.
func callOut(t *testing.T, b *Bridge, lk *fakeLiveKit) {
	t.Helper()
	ctx := context.Background()
	b.OnInvite(ctx, "!r:k", "@sip_102:k", "@u:k")
	b.OnCallMember(ctx, "!r:k", "@u:k", joined)
	lk.answer <- nil
	eventually(t, "connected", func() bool { return b.up("!r:k") })
}

func TestRepeatedMembershipDoesNotRedial(t *testing.T) {
	b, mx, lk := newTestBridge(t)
	ctx := context.Background()
	callOut(t, b, lk)
	lk.mu.Lock()
	lk.present = false // the phone hangs up; the user stays in the call
	lk.mu.Unlock()
	eventually(t, "end", func() bool { return mx.has("notice !r:k Call with 102 ended") })
	b.OnCallMember(ctx, "!r:k", "@u:k", joined) // their client extends its membership
	time.Sleep(30 * time.Millisecond)
	if n := lk.count(); n != 1 {
		t.Fatalf("dialled %d times", n)
	}
	if !mx.has("notice !r:k Not calling 102 again: you're still in the earlier call here.") {
		t.Fatalf("not told: %v", mx.log)
	}
	b.OnCallMember(ctx, "!r:k", "@u:k", left)
	b.OnCallMember(ctx, "!r:k", "@u:k", joined)
	eventually(t, "a new call", func() bool { return lk.count() == 2 })
}

// After a restart the bridge doesn't know who was in a call: the event itself has to tell.
func TestOldMembershipDoesNotDial(t *testing.T) {
	const now = int64(1_700_000_000_000)
	member := func(created int64, age time.Duration, extra map[string]any) CallMember {
		m := CallMember{StateKey: "_DEV", Timestamp: now, Age: age,
			Content: map[string]any{"device_id": "DEV", "focus_active": map[string]any{}, "expires": float64(4 * time.Hour / time.Millisecond)}}
		if created != 0 {
			m.Content["created_ts"] = float64(created)
		}
		for k, v := range extra {
			m.Content[k] = v
		}
		return m
	}
	for name, tc := range map[string]struct {
		m      CallMember
		dials  bool
		notice bool
	}{
		"a join":                       {member(0, 0, nil), true, false},
		"a join with its time":         {member(now-500, 0, nil), true, false},
		"a refresh of an old join":     {member(now-time.Hour.Milliseconds(), 0, nil), false, true},
		"a join delivered late":        {member(0, 10*time.Minute, nil), false, false},
		"an expired membership":        {member(now-5*time.Hour.Milliseconds(), 0, nil), false, false},
		"one that expired on its way":  {member(0, 2*time.Second, map[string]any{"expires": float64(1000)}), false, false},
		"no expiry, or not a number":   {member(0, 0, map[string]any{"expires": "soon"}), true, false},
		"a created_ts that isn't sane": {member(0, 0, map[string]any{"created_ts": "x"}), true, false},
	} {
		t.Run(name, func(t *testing.T) {
			b, mx, lk := newTestBridge(t)
			ctx := context.Background()
			b.OnInvite(ctx, "!r:k", "@sip_102:k", "@u:k")
			b.OnCallMember(ctx, "!r:k", "@u:k", tc.m)
			if tc.dials {
				eventually(t, "dial", func() bool { return lk.count() == 1 })
			} else {
				time.Sleep(20 * time.Millisecond)
				if lk.count() != 0 {
					t.Fatal("dialled")
				}
			}
			if got := mx.has("notice !r:k Not calling"); got != tc.notice {
				t.Fatalf("notice %v, want %v", got, tc.notice)
			}
			lk.answer <- nil
		})
	}
}

// A refreshed membership still answers a call in that is ringing: the user is there.
func TestRefreshedMembershipAnswers(t *testing.T) {
	b, mx, lk, a := newInboundBridge(t)
	b.mu.Lock()
	b.joined["!new:k"] = map[string]bool{"_DEV": true}
	b.mu.Unlock()
	callIn(b, "ch1", "102", "201")
	room := ringingRoom(t, b, mx, a, "ch1")
	b.OnCallMember(context.Background(), room, "@u:k", joined)
	eventually(t, "pickup dialled", func() bool { return lk.count() == 1 })
}

func TestCallerGoneDuringSetup(t *testing.T) {
	b, mx, _, a := newInboundBridge(t)
	sm := &slowMatrix{fakeMatrix: mx, createGate: make(chan struct{})}
	b.mx = sm
	callIn(b, "ch1", "102", "201")
	eventually(t, "ringback", func() bool { return a.has("ring ch1") })
	stasisEnd(b, "ch1")
	eventually(t, "the hang-up noted", func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.channels["ch1"] == nil })
	close(sm.createGate)
	eventually(t, "missed call", func() bool { return mx.has("tell !new:k @u:k Missed call from 201 (they hung up).") })
	if mx.has("ring ") || mx.has("membership set") || b.busy() != 0 || a.has("continue ch1") {
		t.Fatalf("rang for a dead call: %v %v", mx.log, a.log)
	}
}

func TestEndedWhilePublishing(t *testing.T) {
	t.Run("in", func(t *testing.T) {
		b, mx, _, _ := newInboundBridge(t)
		sm := &slowMatrix{fakeMatrix: mx, memberGate: make(chan struct{})}
		b.mx = sm
		callIn(b, "ch1", "102", "201")
		eventually(t, "the call", func() bool { return b.busy() == 1 })
		time.Sleep(10 * time.Millisecond)
		stasisEnd(b, "ch1")
		eventually(t, "the call's end", func() bool { return b.busy() == 0 })
		close(sm.memberGate)
		eventually(t, "missed call", func() bool { return mx.has("tell !new:k @u:k Missed call from 201") })
		time.Sleep(20 * time.Millisecond)
		if mx.lastMembership() != "clear" || mx.has("ring ") {
			t.Fatalf("log %v", mx.log)
		}
	})
	t.Run("out", func(t *testing.T) {
		b, mx, lk := newTestBridge(t)
		sm := &slowMatrix{fakeMatrix: mx, memberGate: make(chan struct{})}
		b.mx = sm
		callOut(t, b, lk)
		go b.OnCallMember(context.Background(), "!r:k", "@u:k", left)
		eventually(t, "the call's end", func() bool { return b.busy() == 0 })
		close(sm.memberGate)
		eventually(t, "the end notice", func() bool { return mx.has("notice !r:k Call with 102 ended") })
		time.Sleep(20 * time.Millisecond)
		if got := mx.lastMembership(); got == "set" {
			t.Fatalf("the phone stayed in the call: %v", mx.log)
		}
	})
}

// An ended call that is slow to clean up doesn't take down the next call's membership.
func TestMembershipBelongsToOneCall(t *testing.T) {
	b, mx, _ := newTestBridge(t)
	first, second := &call{room: "!r:k", ghost: "@g:k"}, &call{room: "!r:k", ghost: "@g:k"}
	b.calls["!r:k"] = first
	if _, ok, _ := b.publish(first); !ok {
		t.Fatal("not published")
	}
	b.calls["!r:k"] = second
	if _, ok, _ := b.publish(second); !ok {
		t.Fatal("not published")
	}
	b.unpublish(first)
	if mx.lastMembership() != "set" {
		t.Fatal("the second call's membership was cleared")
	}
	if _, ok, _ := b.publish(first); ok {
		t.Fatal("published for a call that is over")
	}
	b.unpublish(second)
	if mx.lastMembership() != "clear" {
		t.Fatal("not cleared")
	}
}

func TestUserGoneWithoutLeaving(t *testing.T) {
	b, mx, lk := newTestBridge(t)
	b.aloneFor = 50 * time.Millisecond
	callOut(t, b, lk)
	lk.mu.Lock()
	lk.alone = true // their client crashed; the phone is still there
	lk.mu.Unlock()
	eventually(t, "the end", func() bool {
		return mx.has("notice !r:k Call with 102 ended after 0:00 (your connection to the call was lost).")
	})
	lk.mu.Lock()
	removed := len(lk.removed)
	lk.alone = false
	lk.mu.Unlock()
	if removed == 0 {
		t.Fatal("the phone wasn't hung up")
	}
	// Back again, without ever having left: that's a new call
	b.OnCallMember(context.Background(), "!r:k", "@u:k", joined)
	eventually(t, "a new call", func() bool { return lk.count() == 2 })
}

func TestInboundConnectionLost(t *testing.T) {
	b, mx, lk, a := newInboundBridge(t)
	b.phoneGrace = 30 * time.Millisecond
	callIn(b, "ch1", "102", "201")
	room := ringingRoom(t, b, mx, a, "ch1")
	b.OnCallMember(context.Background(), room, "@u:k", joined)
	eventually(t, "pickup dialled", func() bool { return lk.count() == 1 })
	lk.mu.Lock()
	id := lk.dialled[0].To[5:]
	lk.mu.Unlock()
	ev := stasis("pickup", id)
	ev.Channel.ID = "lk1"
	b.OnARI(ev)
	lk.answer <- nil
	eventually(t, "connected", func() bool { return b.up(room) })
	lk.mu.Lock()
	lk.present = false
	lk.mu.Unlock()
	eventually(t, "the end", func() bool {
		return mx.has("notice " + room + " Call with 201 ended after 0:00 (the connection to the phone was lost).")
	})
	if !a.has("hangup ch1") {
		t.Fatalf("the caller wasn't hung up: %v", a.log)
	}
}

func TestLongestCall(t *testing.T) {
	b, mx, lk := newTestBridge(t)
	one := 1
	b.cfg.Limits.MaxMinutes = &one
	callOut(t, b, lk)
	if got := lk.dialled[0].MaxLength; got != time.Minute {
		t.Fatalf("LiveKit was told %v", got)
	}
	// LiveKit should have ended it at 1:00, and didn't
	b2 := &call{room: "!r:k", ghost: "@sip_102:k", user: "@u:k", dial: "102", state: connected, started: time.Now().Add(-3 * time.Minute), cancel: func() {}}
	b.mu.Lock()
	b.calls["!r:k"] = b2
	b.mu.Unlock()
	go b.watch(b2)
	eventually(t, "the end", func() bool {
		return mx.has("notice !r:k Call with 102 ended after 3:00 (the longest a call may last was reached).")
	})
}

func TestUserLeavesTheRoomDuringACall(t *testing.T) {
	b, mx, lk := newTestBridge(t)
	callOut(t, b, lk)
	b.OnUserLeft(context.Background(), "!r:k", "@u:k")
	if b.busy() != 0 || !mx.has("notice !r:k Call with 102 ended") || !mx.has("leave !r:k") || len(lk.removed) == 0 {
		t.Fatalf("log %v", mx.log)
	}
	b2, mx2, _, a := newInboundBridge(t)
	callIn(b2, "ch1", "102", "201")
	room := ringingRoom(t, b2, mx2, a, "ch1")
	b2.OnUserLeft(context.Background(), room, "@u:k")
	if b2.busy() != 0 || !a.has("continue ch1") {
		t.Fatalf("ringing went on: %v", a.log)
	}
}

func TestShutdown(t *testing.T) {
	b, mx, lk, a := newInboundBridge(t)
	callOut(t, b, lk)
	callIn(b, "ch1", "102", "201")
	room := ringingRoom(t, b, mx, a, "ch1")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b.Shutdown(ctx)
	if ctx.Err() != nil || b.busy() != 0 {
		t.Fatalf("calls left: %d", b.busy())
	}
	if !mx.has("notice !r:k Call with 102 ended after 0:00 (the bridge is restarting).") ||
		!mx.has("tell "+room+" @u:k Missed call from 201 (the bridge is restarting).") || !a.has("continue ch1") || len(lk.removed) == 0 {
		t.Fatalf("log %v, %v", mx.log, a.log)
	}
	// Nothing new starts
	b.OnCallMember(ctx, "!r:k", "@u:k", left)
	b.OnCallMember(ctx, "!r:k", "@u:k", joined)
	if !mx.has("notice !r:k Not calling 102: the bridge is restarting") || lk.count() != 1 {
		t.Fatalf("log %v", mx.log)
	}
	callIn(b, "ch2", "102", "201")
	eventually(t, "handed back", func() bool { return a.has("continue ch2") })
}

func TestCleanUpAfterACrash(t *testing.T) {
	b, mx, lk := newTestBridge(t)
	ctx := context.Background()
	_ = b.rooms.Set("!up:k", PhoneRoom{Ghost: "@sip_102:k", User: "@u:k"})
	_ = b.rooms.Set("!idle:k", PhoneRoom{Ghost: "@sip_103:k", User: "@u:k"})
	_ = b.rooms.Set("!now:k", PhoneRoom{Ghost: "@sip_104:k", User: "@u:k"})
	lk.present, lk.rooms = true, map[string]bool{LiveKitRoom("!up:k"): true}
	mx.inCall = map[string]bool{"!up:k": true, "!now:k": true}
	b.CleanUpLiveKit(ctx)
	if strings.Join(lk.removed, " ") != "@sip_102:k:SIPBRIDGE" {
		t.Fatalf("removed %v", lk.removed)
	}
	c := &call{room: "!now:k", ghost: "@sip_104:k"} // a call of this run
	b.calls["!now:k"] = c
	_, _, _ = b.publish(c)
	b.CleanUpMemberships(ctx)
	if !mx.has("membership clear !up:k") || mx.has("membership clear !idle:k") || mx.has("membership clear !now:k") {
		t.Fatalf("log %v", mx.log)
	}
}

type fakeChannels struct{ lists []map[string]bool }

func (f *fakeChannels) Channels(context.Context) (map[string]bool, error) {
	l := f.lists[0]
	if len(f.lists) > 1 {
		f.lists = f.lists[1:]
	}
	return l, nil
}

func TestSyncChannels(t *testing.T) {
	old := strayAfter
	strayAfter = 10 * time.Millisecond
	defer func() { strayAfter = old }()
	b, mx, _, a := newInboundBridge(t)
	callIn(b, "ch1", "102", "201")
	room := ringingRoom(t, b, mx, a, "ch1")
	// ch1 went while the connection was down; "stray" is from an earlier run; "brief" is a new
	// call whose event is still on its way
	b.SyncChannels(context.Background(), &fakeChannels{lists: []map[string]bool{{"stray": true, "brief": true}, {"stray": true}}})
	eventually(t, "missed", func() bool { return mx.has("tell " + room + " @u:k Missed call from 201 (they hung up).") })
	if !a.has("hangup stray") || a.has("hangup brief") || a.has("hangup ch1") {
		t.Fatalf("log %v", a.log)
	}
}

func TestQueuesKeepOrder(t *testing.T) {
	q := newQueues(newTestLogger())
	done, blocked := make(chan struct{}), make(chan struct{})
	var got []int
	q.add("a", func() { <-blocked })
	q.add("a", func() { panic("a handler failing") })
	for i := range 100 {
		q.add("a", func() { got = append(got, i) })
	}
	other := make(chan struct{})
	q.add("b", func() { close(other) })
	<-other // another room's isn't held up
	close(blocked)
	q.add("a", func() { close(done) })
	<-done
	for i := range 100 {
		if got[i] != i {
			t.Fatalf("order %v", got)
		}
	}
}
