package main

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

type fakeBotMatrix struct {
	mu        sync.Mutex
	notices   []string
	redacted  []string
	joined    []string
	left      []string
	created   []string
	encrypted bool
	members   int
}

func (f *fakeBotMatrix) Join(_ context.Context, _, r string) error {
	f.mu.Lock()
	f.joined = append(f.joined, r)
	f.mu.Unlock()
	return nil
}
func (f *fakeBotMatrix) Decline(_ context.Context, _, r, why string) error {
	f.mu.Lock()
	f.notices = append(f.notices, "declined "+r+" "+why)
	f.mu.Unlock()
	return nil
}
func (f *fakeBotMatrix) Leave(_ context.Context, _, r string) error {
	f.mu.Lock()
	f.left = append(f.left, r)
	f.mu.Unlock()
	return nil
}
func (f *fakeBotMatrix) Encrypted(context.Context, string, string) (bool, error) {
	return f.encrypted, nil
}
func (f *fakeBotMatrix) Members(context.Context, string, string) (int, error) { return f.members, nil }
func (f *fakeBotMatrix) CreateDM(_ context.Context, _, u, _ string, closed bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !closed {
		return "", errors.New("the bot's DM must be closed")
	}
	f.created = append(f.created, u)
	return "!dm:k", nil
}
func (f *fakeBotMatrix) Notice(_ context.Context, _, r, text string) error {
	f.mu.Lock()
	f.notices = append(f.notices, r+" "+text)
	f.mu.Unlock()
	return nil
}
func (f *fakeBotMatrix) Redact(_ context.Context, _, r, ev string) error {
	f.mu.Lock()
	f.redacted = append(f.redacted, ev)
	f.mu.Unlock()
	return nil
}

// last waits for a notice containing s.
func (f *fakeBotMatrix) wait(t *testing.T, s string) string {
	t.Helper()
	for i := 0; i < 200; i++ {
		f.mu.Lock()
		for _, n := range f.notices {
			if strings.Contains(n, s) {
				f.mu.Unlock()
				return n
			}
		}
		f.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	t.Fatalf("no notice with %q; got %q", s, f.notices)
	return ""
}

type fakeAccounts struct {
	mu        sync.Mutex
	password  string // the one that works
	logins    map[string]SIPCred
	restored  []string
	configged map[string]bool
}

func (f *fakeAccounts) Login(_ context.Context, user, server, transport, username, password string) (SIPCred, error) {
	if password != f.password {
		return SIPCred{}, errors.New("wrong username or password (403 Forbidden)")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c := SIPCred{Username: username, Password: password}
	c, _ = c.withHA1("asterisk", "MD5")
	f.logins[user] = c
	return c, nil
}
func (f *fakeAccounts) Restore(user, server, transport string, cred SIPCred) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restored = append(f.restored, user+" "+server+" "+cred.Username+" "+cred.HA1)
	f.logins[user] = cred
	return nil
}
func (f *fakeAccounts) Logout(user string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.logins[user]
	delete(f.logins, user)
	return ok
}
func (f *fakeAccounts) StatusOf(user string) (RegStatus, bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.configged[user] {
		return RegStatus{User: user, Account: "190@pbx", Registered: true}, true, true
	}
	if c, ok := f.logins[user]; ok {
		return RegStatus{User: user, Account: c.Username + "@pbx", Registered: true, Until: time.Now().Add(time.Minute)}, true, false
	}
	return RegStatus{}, false, false
}

func newTestBot(t *testing.T) (*Bot, *fakeBotMatrix, *fakeAccounts, *Logins) {
	t.Helper()
	cfg := &Config{LoginsAllowed: []string{"*:k"}, ServersAllowed: []string{"192.168.1.0/24", "pbx.example"}}
	cfg.Homeserver.Domain = "k"
	logins, err := LoadLogins(filepath.Join(t.TempDir(), "logins.json"), "a-long-random-secret-for-tests")
	if err != nil {
		t.Fatal(err)
	}
	mx := &fakeBotMatrix{members: 2}
	acc := &fakeAccounts{password: "s3cret", logins: map[string]SIPCred{}, configged: map[string]bool{}}
	b := NewBot("@sip:k", cfg, mx, acc, logins, zerolog.Nop())
	b.lookup = func(_ context.Context, h string) ([]string, error) {
		switch h {
		case "pbx.example":
			return []string{"203.0.113.5"}, nil
		case "evil.example":
			return []string{"127.0.0.1"}, nil
		}
		return nil, errors.New("NXDOMAIN")
	}
	return b, mx, acc, logins
}

func TestBotLogin(t *testing.T) {
	b, mx, acc, logins := newTestBot(t)
	ctx := context.Background()
	b.OnInvite(ctx, "!r:k", "@v:k")
	mx.wait(t, "Commands:")
	if logins.Room("@v:k") != "!r:k" {
		t.Fatal("bot room not stored")
	}
	// Nothing happens in other rooms, or for other users
	b.OnMessage(ctx, "!other:k", "@v:k", "$0", "login")
	b.OnMessage(ctx, "!r:k", "@w:k", "$0", "login")
	if len(mx.notices) != 1 {
		t.Fatalf("answered outside the user's room: %q", mx.notices)
	}

	b.OnMessage(ctx, "!r:k", "@v:k", "$1", "login")
	mx.wait(t, "SIP server?")
	b.OnMessage(ctx, "!r:k", "@v:k", "$2", "evil.example:5060")
	mx.wait(t, "isn't allowed")
	b.OnMessage(ctx, "!r:k", "@v:k", "$3", "10.0.0.1")
	b.OnMessage(ctx, "!r:k", "@v:k", "$4", "192.168.1.20:5080;transport=tcp")
	mx.wait(t, "Username")
	b.OnMessage(ctx, "!r:k", "@v:k", "$5", "201")
	mx.wait(t, "Password?")
	b.OnMessage(ctx, "!r:k", "@v:k", "$6", "wrong")
	mx.wait(t, "Login failed: wrong username or password")
	if _, _, ok, _ := logins.Get("@v:k"); ok {
		t.Fatal("a failed login was stored")
	}

	b.OnMessage(ctx, "!r:k", "@v:k", "$7", "login")
	b.OnMessage(ctx, "!r:k", "@v:k", "$8", "192.168.1.20")
	b.OnMessage(ctx, "!r:k", "@v:k", "$9", "201")
	b.OnMessage(ctx, "!r:k", "@v:k", "$10", "s3cret")
	mx.wait(t, "✅ Registered as 201@192.168.1.20 over UDP")
	if strings.Join(mx.redacted, " ") != "$6 $10" {
		t.Fatalf("redacted %v, want the two passwords", mx.redacted)
	}
	rec, cred, ok, err := logins.Get("@v:k")
	if !ok || err != nil || rec.Server != "192.168.1.20" || rec.Transport != "udp" || cred.Password != "" || cred.HA1 == "" {
		t.Fatalf("stored %+v %+v %v %v", rec, cred, ok, err)
	}
	for _, n := range mx.notices {
		if strings.Contains(n, "s3cret") {
			t.Fatal("the password was echoed")
		}
	}

	b.OnMessage(ctx, "!r:k", "@v:k", "$11", "status")
	mx.wait(t, "✅ Registered: 201@pbx")

	// After a restart, the stored login registers again with HA1
	b2 := NewBot("@sip:k", b.cfg, mx, acc, logins, zerolog.Nop())
	b2.RestoreLogins()
	if len(acc.restored) != 1 || !strings.Contains(acc.restored[0], "@v:k 192.168.1.20 201 "+cred.HA1) {
		t.Fatalf("restored %v", acc.restored)
	}

	// Failure and recovery notices, once each
	b.RegistrationChanged("@v:k", false, "no answer from 192.168.1.20")
	b.RegistrationChanged("@v:k", false, "no answer from 192.168.1.20")
	b.RegistrationChanged("@v:k", true, "")
	b.RegistrationChanged("@v:k", true, "")
	mx.wait(t, "registered again")
	time.Sleep(50 * time.Millisecond)
	n := 0
	for _, s := range mx.notices {
		if strings.Contains(s, "registration failed") || strings.Contains(s, "registered again") {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("%d registration notices, want 2: %q", n, mx.notices)
	}

	b.OnMessage(ctx, "!r:k", "@v:k", "$12", "logout")
	mx.wait(t, "Logged out")
	if _, _, ok, _ := logins.Get("@v:k"); ok || acc.logins["@v:k"].Username != "" {
		t.Fatal("logout left the login")
	}
}

func TestBotRooms(t *testing.T) {
	b, mx, acc, logins := newTestBot(t)
	ctx := context.Background()

	// Encrypted: the bot makes its own, closed, unencrypted DM and leaves
	mx.encrypted = true
	b.OnInvite(ctx, "!enc:k", "@v:k")
	mx.wait(t, "encrypted")
	if logins.Room("@v:k") != "!dm:k" || len(mx.left) != 1 || mx.left[0] != "!enc:k" {
		t.Fatalf("room %s, left %v", logins.Room("@v:k"), mx.left)
	}

	// With encryption, the bot stays in an encrypted DM
	b.e2ee = func() bool { return true }
	b.OnInvite(ctx, "!enc2:k", "@e:k")
	mx.wait(t, "This room is end-to-end encrypted")
	if logins.Room("@e:k") != "!enc2:k" {
		t.Fatalf("encrypted DM not kept: %s", logins.Room("@e:k"))
	}
	if !b.Accepts("@e:k", "!enc2:k") || b.Accepts("@e:k", "!enc:k") || b.Accepts("@sip:k", "!enc2:k") {
		t.Fatal("Accepts")
	}
	b.e2ee = func() bool { return false }

	// Users not allowed: the bot doesn't even join
	b.OnInvite(ctx, "!x:k", "@x:evil")
	mx.wait(t, "declined !x:k You aren't allowed")
	if logins.Room("@x:evil") != "" || slices.Contains(mx.joined, "!x:k") {
		t.Fatal("joined or stored a room for a user not allowed")
	}

	// A user with an account from the config doesn't log in
	mx.encrypted = false
	acc.configged["@c:k"] = true
	b.OnInvite(ctx, "!c:k", "@c:k")
	b.OnMessage(ctx, "!c:k", "@c:k", "$1", "login")
	mx.wait(t, "set up by the administrator")

	// No logins configured: the bot says so
	off := NewBot("@sip:k", b.cfg, mx, acc, nil, zerolog.Nop())
	off.OnInvite(ctx, "!o:k", "@o:k")
	mx.wait(t, "declined !o:k Logging in with your own SIP account isn't enabled")
}

func TestParseServer(t *testing.T) {
	for in, want := range map[string]string{
		"pbx.example.com":                   "pbx.example.com udp",
		"pbx.example.com:5080":              "pbx.example.com:5080 udp",
		"sip:pbx.example.com;transport=TCP": "pbx.example.com tcp",
		"[2001:db8::1]:5060":                "[2001:db8::1]:5060 udp",
		"pbx;transport=tls":                 "pbx tls",
		"sips:pbx:5062":                     "pbx:5062 tls",
		"pbx;transport=sctp":                "error",
		"pbx:99999":                         "error",
		"user@pbx":                          "error",
	} {
		s, tr, err := parseServer(in)
		got := s + " " + tr
		if err != nil {
			got = "error"
		}
		if got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}

func TestBotCallTo(t *testing.T) {
	b, mx, _, _ := newTestBot(t)
	ctx := context.Background()
	b.callTo = func(_ context.Context, user, number string) string { return "room for " + user + " " + number }
	b.OnInvite(ctx, "!r:k", "@v:k")
	b.OnMessage(ctx, "!r:k", "@v:k", "$1", "call-to")
	mx.wait(t, "Which number?")
	b.OnMessage(ctx, "!r:k", "@v:k", "$2", "Call-To +1 555 123-4567")
	mx.wait(t, "room for @v:k +1 555 123-4567")
	b.OnMessage(ctx, "!r:k", "@v:k", "$3", "call *43")
	mx.wait(t, "room for @v:k *43")
}

// startLogin takes a login to the question for the password.
func startLogin(t *testing.T, b *Bot, mx *fakeBotMatrix, username string) {
	t.Helper()
	ctx := context.Background()
	b.OnInvite(ctx, "!r:k", "@v:k")
	b.OnMessage(ctx, "!r:k", "@v:k", "$login", "login")
	b.OnMessage(ctx, "!r:k", "@v:k", "$server", "192.168.1.20")
	b.OnMessage(ctx, "!r:k", "@v:k", "$user", username)
	mx.wait(t, "Password?")
}

func (f *fakeBotMatrix) deleted(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.redacted, id)
}

func TestBotDeletesLatePasswords(t *testing.T) {
	ctx := context.Background()
	t.Run("expired", func(t *testing.T) {
		b, mx, acc, _ := newTestBot(t)
		startLogin(t, b, mx, "201")
		b.mu.Lock()
		b.flows["@v:k"].started = time.Now().Add(-loginFlowAge - time.Minute)
		b.mu.Unlock()
		b.OnMessage(ctx, "!r:k", "@v:k", "$1", "status") // a command isn't a password
		if mx.deleted("$1") {
			t.Fatal("deleted a command")
		}
		b.OnMessage(ctx, "!r:k", "@v:k", "$2", "s3cret")
		mx.wait(t, "That login has expired")
		if !mx.deleted("$2") || len(acc.logins) != 0 {
			t.Fatalf("redacted %v, logins %v", mx.redacted, acc.logins)
		}
		b.OnMessage(ctx, "!r:k", "@v:k", "$3", "hello") // the password has come: no more guessing
		if mx.deleted("$3") {
			t.Fatal("deleted an ordinary message")
		}
	})
	t.Run("restart", func(t *testing.T) {
		b, mx, acc, logins := newTestBot(t)
		startLogin(t, b, mx, "201")
		again, err := LoadLogins(logins.path, "a-long-random-secret-for-tests")
		if err != nil {
			t.Fatal(err)
		}
		b2 := NewBot("@sip:k", b.cfg, mx, acc, again, zerolog.Nop())
		b2.OnMessage(ctx, "!r:k", "@v:k", "$1", "s3cret")
		if !mx.deleted("$1") {
			t.Fatal("not deleted")
		}
	})
	t.Run("another room since", func(t *testing.T) {
		b, mx, acc, _ := newTestBot(t)
		startLogin(t, b, mx, "201")
		b.OnInvite(ctx, "!r2:k", "@v:k")
		b.OnMessage(ctx, "!r:k", "@v:k", "$1", "s3cret")
		mx.wait(t, "✅ Registered")
		if !mx.deleted("$1") || acc.logins["@v:k"].Username != "201" {
			t.Fatal("not deleted, or not used")
		}
	})
	t.Run("too early", func(t *testing.T) {
		b, mx, _, _ := newTestBot(t)
		b.OnInvite(ctx, "!r:k", "@v:k")
		b.OnMessage(ctx, "!r:k", "@v:k", "$1", "login")
		b.OnMessage(ctx, "!r:k", "@v:k", "$2", "192.168.1.20")
		b.OnMessage(ctx, "!r:k", "@v:k", "$3", "my pass word")
		if !mx.deleted("$3") {
			t.Fatal("not deleted")
		}
	})
	t.Run("again after a failure", func(t *testing.T) {
		b, mx, _, _ := newTestBot(t)
		startLogin(t, b, mx, "201")
		b.OnMessage(ctx, "!r:k", "@v:k", "$1", "wrong")
		mx.wait(t, "Nothing was stored.")
		eventually(t, "the login over", func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.flows["@v:k"] == nil })
		b.OnMessage(ctx, "!r:k", "@v:k", "$2", "s3cret")
		mx.wait(t, "To try again, send login")
		if !mx.deleted("$2") {
			t.Fatal("not deleted")
		}
	})
	t.Run("not allowed any more", func(t *testing.T) {
		b, mx, _, _ := newTestBot(t)
		startLogin(t, b, mx, "201")
		b.cfg.LoginsAllowed = nil
		b.OnMessage(ctx, "!r:k", "@v:k", "$1", "s3cret")
		if !mx.deleted("$1") {
			t.Fatal("not deleted")
		}
	})
}

// slowAccounts holds up logins until its gate opens.
type slowAccounts struct {
	*fakeAccounts
	gate chan struct{}
}

func (s *slowAccounts) Login(ctx context.Context, user, server, transport, username, password string) (SIPCred, error) {
	<-s.gate
	return s.fakeAccounts.Login(ctx, user, server, transport, username, password)
}

func TestBotWhileRegistering(t *testing.T) {
	b, mx, acc, logins := newTestBot(t)
	ctx := context.Background()
	startLogin(t, b, mx, "201")
	b.OnMessage(ctx, "!r:k", "@v:k", "$1", "s3cret")
	mx.wait(t, "✅ Registered")
	eventually(t, "the login over", func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.flows["@v:k"] == nil })

	slow := &slowAccounts{acc, make(chan struct{})}
	b.acc = slow
	startLogin(t, b, mx, "301")
	b.OnMessage(ctx, "!r:k", "@v:k", "$2", "typo")
	for i, cmd := range []string{"logout", "relogin", "login", "cancel"} {
		b.OnMessage(ctx, "!r:k", "@v:k", "$c"+strconv.Itoa(i), cmd)
	}
	if _, _, ok, _ := logins.Get("@v:k"); !ok || acc.logins["@v:k"].Username != "201" {
		t.Fatal("the earlier login was touched")
	}
	b.OnMessage(ctx, "!r:k", "@v:k", "$3", "* s3cret") // the password, corrected
	if !mx.deleted("$2") || !mx.deleted("$3") || mx.deleted("$c0") {
		t.Fatalf("redacted %v", mx.redacted)
	}
	close(slow.gate)
	mx.wait(t, "Your earlier login stays as it was.")
	if rec, _, ok, _ := logins.Get("@v:k"); !ok || rec.Username != "201" {
		t.Fatal("the earlier login is gone")
	}
}
