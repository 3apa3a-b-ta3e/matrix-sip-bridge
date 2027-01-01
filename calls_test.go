package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/rs/zerolog"
	"github.com/twitchtv/twirp"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type fakeMatrix struct {
	mu        sync.Mutex
	log       []string
	encrypted map[string]bool
	members   map[string]string // room -> the user's membership (default join)
	inCall    map[string]bool   // room -> the ghost's call membership is active
	redactErr error
	published []map[string]any // the memberships
	creating  chan struct{}    // CreatePhoneRoom answers when it is closed
	puppet    bool             // the bridge may act as the users
	acceptErr error
}

func (f *fakeMatrix) add(s string) { f.mu.Lock(); f.log = append(f.log, s); f.mu.Unlock() }
func (f *fakeMatrix) has(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range f.log {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}
func (f *fakeMatrix) Join(_ context.Context, g, r string) error  { f.add("join " + r); return nil }
func (f *fakeMatrix) Leave(_ context.Context, g, r string) error { f.add("leave " + r); return nil }
func (f *fakeMatrix) Decline(_ context.Context, g, r, why string) error {
	f.add("decline " + r + " " + why)
	return nil
}
func (f *fakeMatrix) Encrypted(_ context.Context, g, r string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.encrypted[r], nil
}
func (f *fakeMatrix) Redact(_ context.Context, g, r, eventID string) error {
	f.add("redact " + r + " " + eventID)
	return f.redactErr
}
func (f *fakeMatrix) Membership(_ context.Context, g, r, u string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.members[r]; ok {
		return m, nil
	}
	return "join", nil
}
func (f *fakeMatrix) CreatePhoneRoom(_ context.Context, g, u string) (string, error) {
	f.add("create " + u)
	if f.creating != nil {
		<-f.creating
	}
	return "!new:k", nil
}
func (f *fakeMatrix) Accept(_ context.Context, g, r, u string) (bool, error) {
	if !f.puppet || f.acceptErr != nil {
		return false, f.acceptErr
	}
	f.add("accept " + r + " " + u)
	return true, nil
}
func (f *fakeMatrix) SetMembership(_ context.Context, g, r string, c map[string]any) (string, error) {
	if len(c) == 0 {
		f.add("membership clear " + r)
	} else {
		f.add("membership set " + r)
		f.mu.Lock()
		f.published = append(f.published, c)
		f.mu.Unlock()
	}
	return "$member", nil
}
func (f *fakeMatrix) Notify(_ context.Context, g, r, u, member string, lifetime time.Duration) (string, error) {
	f.add("ring " + r + " " + u + " " + member)
	return "$ring", nil
}
func (f *fakeMatrix) EnsureGhost(_ context.Context, g, name string) error {
	f.add("ghost " + g + " " + name)
	return nil
}
func (f *fakeMatrix) Notice(_ context.Context, g, r, text string) error {
	f.add("notice " + r + " " + text)
	return nil
}

func (f *fakeMatrix) Tell(_ context.Context, g, r, u, text string) error {
	f.add("tell " + r + " " + u + " " + text)
	return nil
}

func (f *fakeMatrix) InCall(_ context.Context, g, r string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inCall[r], nil
}

type fakeLiveKit struct {
	mu      sync.Mutex
	answer  chan error // what Dial returns
	present bool       // the phone
	alone   bool       // nobody else
	rooms   map[string]bool
	dialled []DialRequest
	removed []string
	slow    chan struct{} // Remove answers when it is closed
}

func (f *fakeLiveKit) Dial(ctx context.Context, req DialRequest) error {
	f.mu.Lock()
	f.dialled = append(f.dialled, req)
	f.mu.Unlock()
	select {
	case err := <-f.answer:
		if err == nil {
			f.mu.Lock()
			f.present = true
			f.mu.Unlock()
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (f *fakeLiveKit) Present(context.Context, string, string) (bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.present, !f.alone, nil
}
func (f *fakeLiveKit) ActiveRooms(context.Context) (map[string]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rooms, nil
}
func (f *fakeLiveKit) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.dialled) }
func (f *fakeLiveKit) Remove(_ context.Context, room, id string) error {
	f.mu.Lock()
	f.removed = append(f.removed, id)
	f.present = false
	slow := f.slow
	f.mu.Unlock()
	if slow != nil {
		<-slow
	}
	return nil
}

func newTestBridge(t *testing.T) (*Bridge, *fakeMatrix, *fakeLiveKit) {
	cfg := &Config{Users: map[string]UserConfig{
		"@u:k": {Extension: "102"}, "@boss:k": {Extension: "100", Outside: true}}}
	cfg.LiveKit.RingSeconds = 5
	cfg.LiveKit.ServiceURL = "https://rtc/livekit/jwt"
	rooms, err := LoadRooms(filepath.Join(t.TempDir(), "rooms.json"))
	if err != nil {
		t.Fatal(err)
	}
	mx := &fakeMatrix{encrypted: map[string]bool{}}
	lk := &fakeLiveKit{answer: make(chan error, 1)}
	b := NewBridge(cfg, mx, lk, rooms, zerolog.New(io.Discard))
	b.pollEvery = 10 * time.Millisecond
	return b, mx, lk
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	// Much longer than it takes, as CI machines can be slow
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for: %s", what)
}

// The user's client joining and leaving the call.
var (
	joined = CallMember{StateKey: "_DEV", Content: map[string]any{"device_id": "DEV", "focus_active": map[string]any{"type": "livekit"}}}
	left   = CallMember{StateKey: "_DEV", Content: map[string]any{}}
)

func TestOutboundCallPhoneHangsUp(t *testing.T) {
	b, mx, lk := newTestBridge(t)
	ctx := context.Background()
	b.OnInvite(ctx, "!r:k", "@sip_star43:k", "@u:k")
	if !mx.has("notice !r:k Start a call here") {
		t.Fatalf("no welcome notice: %v", mx.log)
	}
	b.OnCallMember(ctx, "!r:k", "@u:k", joined)
	eventually(t, "dial", func() bool { lk.mu.Lock(); defer lk.mu.Unlock(); return len(lk.dialled) == 1 })
	d := lk.dialled[0]
	if d.To != "*43" || d.Extension != "102" || d.Identity != "@sip_star43:k:SIPBRIDGE" || d.Room != LiveKitRoom("!r:k") {
		t.Fatalf("dial request %+v", d)
	}
	b.OnCallMember(ctx, "!r:k", "@u:k", joined) // a refresh while ringing: no second call
	lk.answer <- nil
	eventually(t, "membership", func() bool { return mx.has("membership set !r:k") })
	lk.mu.Lock()
	lk.present = false // the phone hangs up
	lk.mu.Unlock()
	eventually(t, "end", func() bool { return mx.has("membership clear !r:k") })
	eventually(t, "notice", func() bool { return mx.has("notice !r:k Call with *43 ended") })
	if len(lk.dialled) != 1 {
		t.Fatalf("dialled %d times", len(lk.dialled))
	}
}

func TestUserHangsUp(t *testing.T) {
	b, mx, lk := newTestBridge(t)
	ctx := context.Background()
	b.OnInvite(ctx, "!r:k", "@sip_102:k", "@u:k")
	b.OnCallMember(ctx, "!r:k", "@u:k", joined)
	lk.answer <- nil
	eventually(t, "membership", func() bool { return mx.has("membership set !r:k") })
	b.OnCallMember(ctx, "!r:k", "@u:k", left)
	if !mx.has("membership clear !r:k") || !mx.has("notice !r:k Call with 102 ended") {
		t.Fatalf("log %v", mx.log)
	}
	if len(lk.removed) == 0 || lk.removed[0] != "@sip_102:k:SIPBRIDGE" {
		t.Fatalf("removed %v", lk.removed)
	}
}

// LiveKit may take seconds to answer about a phone that is leaving just now: the call is over in
// Element all the same, and the room's next event waits for it.
func TestEndsWhileLiveKitIsSlow(t *testing.T) {
	b, mx, lk := newTestBridge(t)
	ctx := context.Background()
	b.OnInvite(ctx, "!r:k", "@sip_102:k", "@u:k")
	b.OnCallMember(ctx, "!r:k", "@u:k", joined)
	lk.answer <- nil
	eventually(t, "membership", func() bool { return mx.has("membership set !r:k") })
	slow, over := make(chan struct{}), make(chan struct{})
	lk.mu.Lock()
	lk.slow = slow
	lk.mu.Unlock()
	go func() { b.OnCallMember(ctx, "!r:k", "@u:k", left); close(over) }()
	eventually(t, "the end", func() bool { return mx.has("membership clear !r:k") && mx.has("notice !r:k Call with 102 ended") })
	select {
	case <-over:
		t.Error("didn't wait for LiveKit: the next call's phone could be removed instead")
	case <-time.After(20 * time.Millisecond):
	}
	close(slow)
	<-over
}

func TestNoAnswerAndCancel(t *testing.T) {
	b, mx, lk := newTestBridge(t)
	ctx := context.Background()
	b.OnInvite(ctx, "!r:k", "@sip_102:k", "@u:k")
	b.OnCallMember(ctx, "!r:k", "@u:k", joined)
	lk.answer <- errors.New("twirp error unavailable: sip status 486 Busy Here")
	eventually(t, "busy notice", func() bool { return mx.has("notice !r:k Call to 102: busy.") })
	// next attempt (leaving the call, and joining it again), cancelled by the user while ringing
	b.OnCallMember(ctx, "!r:k", "@u:k", left)
	b.OnCallMember(ctx, "!r:k", "@u:k", joined)
	eventually(t, "second dial", func() bool { lk.mu.Lock(); defer lk.mu.Unlock(); return len(lk.dialled) == 2 })
	b.OnCallMember(ctx, "!r:k", "@u:k", left)
	eventually(t, "cancel notice", func() bool { return mx.has("notice !r:k Call to 102 cancelled.") })
	if mx.has("membership set") {
		t.Fatal("membership published for an unanswered call")
	}
}

func TestRefusals(t *testing.T) {
	b, mx, lk := newTestBridge(t)
	ctx := context.Background()
	b.OnInvite(ctx, "!a:k", "@sip_74951234567:k", "@u:k") // @u may not call outside
	b.OnCallMember(ctx, "!a:k", "@u:k", joined)
	b.OnInvite(ctx, "!b:k", "@sip_102:k", "@stranger:k") // not in the users table: not even joined
	b.OnCallMember(ctx, "!b:k", "@stranger:k", joined)
	b.OnCallMember(ctx, "!b:k", "@someone-else:k", joined) // not the room's user: ignored
	b.OnCallMember(ctx, "!unknown:k", "@u:k", joined)      // not a phone room: ignored
	if !mx.has("notice !a:k You may call office extensions only") || !mx.has("decline !b:k You're not set up") || mx.has("join !b:k") || mx.has("notice !b:k") {
		t.Fatalf("log %v", mx.log)
	}
	time.Sleep(20 * time.Millisecond)
	if len(lk.dialled) != 0 {
		t.Fatalf("dialled %v", lk.dialled)
	}
	// the boss may
	b.OnInvite(ctx, "!c:k", "@sip_74951234567:k", "@boss:k")
	b.OnCallMember(ctx, "!c:k", "@boss:k", joined)
	eventually(t, "boss dials", func() bool { lk.mu.Lock(); defer lk.mu.Unlock(); return len(lk.dialled) == 1 })
	if lk.dialled[0].Extension != "100" {
		t.Fatalf("ext %v", lk.dialled[0])
	}
}

func TestEncryptedInvite(t *testing.T) {
	b, mx, _ := newTestBridge(t)
	mx.encrypted["!enc:k"] = true
	b.OnInvite(context.Background(), "!enc:k", "@sip_102:k", "@u:k")
	if !mx.has("create @u:k") || !mx.has("leave !enc:k") {
		t.Fatalf("log %v", mx.log)
	}
	if pr, ok := b.rooms.Get("!new:k"); !ok || pr.User != "@u:k" {
		t.Fatalf("new room not recorded: %v", pr)
	}
	if _, ok := b.rooms.Get("!enc:k"); ok {
		t.Fatal("encrypted room recorded")
	}
}

func TestWhyNot(t *testing.T) {
	// As LiveKit's client library gives it
	sip := func(code livekit.SIPStatusCode) error {
		return fmt.Errorf("x: %w", (&livekit.SIPStatus{Code: code, Status: "!room486:k at 10.0.0.4"}).GRPCStatus().Err())
	}
	const unknown = "failed. Try again, or ask the administrator: the reason is in the bridge's log."
	for _, c := range []struct {
		err          error
		text, result string
	}{
		{context.DeadlineExceeded, "no answer.", resultNoAnswer},
		{fmt.Errorf("x: %w", twirp.NewError(twirp.Canceled, "sip request timed out")), "no answer.", resultNoAnswer},
		{twirp.NewError(twirp.DeadlineExceeded, "request timed out"), "no answer.", resultNoAnswer},
		{twirp.NewError(twirp.Canceled, "transaction failed to complete (0 intermediate responses)"), unknown, resultFailed},
		{twirp.NewError(twirp.Unavailable, "no response from servers"), unknown, resultFailed},
		{grpcstatus.Error(codes.Canceled, "sip request timed out"), "no answer.", resultNoAnswer},
		{grpcstatus.Error(codes.Canceled, "service shutting down"), unknown, resultFailed},
		{sip(480), "no answer.", resultNoAnswer},
		{sip(487), "no answer.", resultNoAnswer},
		{sip(486), "busy.", resultBusy},
		{sip(600), "busy.", resultBusy},
		{sip(603), "they declined the call.", resultDeclined},
		{sip(404), "number not found.", resultNotFound},
		{sip(403), "not allowed by the office phone system.", resultRefused},
		{sip(488), "failed: the phone system and the bridge found no audio format they both know.", resultFailed},
		{sip(503), "failed: the phone system can't place it now (SIP status 503).", resultFailed},
		{sip(420), "failed (SIP status 420).", resultFailed},
		{errors.New("INVITE failed: sip status: 486: Busy Here"), "busy.", resultBusy}, // as text only
		{errors.New("sip status 404 Not Found"), "number not found.", resultNotFound},
		// Numbers that aren't a status, and what is nobody's business in the room
		{errors.New("twirp error: dial tcp 10.0.4.86:4804: i/o timeout"), unknown, resultFailed},
		{errors.New("no room !404:k"), unknown, resultFailed},
	} {
		if text, result := whyNot(c.err); text != c.text || result != c.result {
			t.Errorf("whyNot(%v) = %q, %s; want %q, %s", c.err, text, result, c.text, c.result)
		}
	}
}

// The ghost's membership lasts as long as the call.
func TestMembershipExtended(t *testing.T) {
	b, mx, lk := newTestBridge(t)
	start := time.Now()
	var later atomic.Int64
	b.now = func() time.Time { return start.Add(time.Duration(later.Load())) }
	_ = b.rooms.Set("!r:k", PhoneRoom{Ghost: "@sip_102:k", User: "@u:k"})
	lk.answer <- nil
	b.OnCallMember(context.Background(), "!r:k", "@u:k", joined)
	published := func(n int) func() bool {
		return func() bool { mx.mu.Lock(); defer mx.mu.Unlock(); return len(mx.published) == n }
	}
	eventually(t, "connected", published(1))
	first := mx.published[0]
	if first["expires"] != time.Hour.Milliseconds() || first["created_ts"] != nil {
		t.Errorf("the first one: %v", first)
	}
	time.Sleep(50 * time.Millisecond)
	if !published(1)() {
		t.Error("published again at once")
	}
	for i, at := range []time.Duration{31 * time.Minute, 62 * time.Minute, 93 * time.Minute} {
		later.Store(int64(at))
		eventually(t, "extended", published(i+2))
		if got := mx.published[i+1]; got["expires"] != (at+time.Hour).Milliseconds() || got["created_ts"] != start.UnixMilli() {
			t.Errorf("after %s: %v", at, got)
		}
	}
	lk.mu.Lock()
	lk.present = false
	lk.mu.Unlock()
	eventually(t, "cleared", func() bool { return mx.has("membership clear !r:k") })
	later.Store(int64(5 * time.Hour))
	time.Sleep(50 * time.Millisecond)
	if !published(4)() {
		t.Error("published after the call")
	}
}

func TestCallTo(t *testing.T) {
	b, mx, lk := newTestBridge(t)
	b.cfg.Homeserver.Domain = "k"
	ctx := context.Background()
	expect := func(user, number, want string) {
		t.Helper()
		if got := b.CallTo(ctx, user, number); !strings.Contains(got, want) {
			t.Fatalf("CallTo(%s, %s) = %q, want %q", user, number, got, want)
		}
	}
	// Refused: no room is made
	expect("@boss:k", "alice", "isn't a number")
	expect("@stranger:k", "201", "not set up")
	expect("@u:k", "+1 555 123-4567", "office extensions only")
	if mx.has("create") {
		t.Fatalf("log %v", mx.log)
	}
	expect("@boss:k", "+1 555 123-4567", "https://matrix.to/#/!new:k?via=k")
	if pr, ok := b.rooms.Get("!new:k"); !ok || pr.Ghost != "@sip_15551234567:k" || pr.User != "@boss:k" {
		t.Fatalf("room not recorded: %+v", pr)
	}
	if !mx.has("ghost @sip_15551234567:k 15551234567 (phone)") || !mx.has("notice !new:k Start a call here") {
		t.Fatalf("log %v", mx.log)
	}
	// Again: the same room
	mx.log = nil
	expect("@boss:k", "15551234567", "already")
	if mx.has("create") {
		t.Fatalf("log %v", mx.log)
	}
	// A call there dials it
	b.OnCallMember(ctx, "!new:k", "@boss:k", joined)
	eventually(t, "dial", func() bool { lk.mu.Lock(); defer lk.mu.Unlock(); return len(lk.dialled) == 1 })
	if lk.dialled[0].To != "15551234567" {
		t.Fatalf("dialled %+v", lk.dialled[0])
	}
	b.OnCallMember(ctx, "!new:k", "@boss:k", left)
	// The user left the room: a new one
	mx.mu.Lock()
	mx.members = map[string]string{"!new:k": "leave"}
	mx.mu.Unlock()
	expect("@boss:k", "15551234567", "invited you")
}
