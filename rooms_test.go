package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"maunium.net/go/mautrix/appservice"
)

// device is a membership event of one of the user's devices.
func device(key string, m CallMember) CallMember {
	m.StateKey = key
	return m
}

func TestAnotherDeviceLeaves(t *testing.T) {
	ctx := context.Background()
	start := func(t *testing.T) *Bridge {
		b, _, lk := newTestBridge(t)
		b.OnInvite(ctx, "!r:k", "@sip_102:k", "@u:k")
		b.OnCallMember(ctx, "!r:k", "@u:k", device("phone", joined)) // in an earlier call, and never left it
		b.mu.Lock()
		c := b.calls["!r:k"]
		b.mu.Unlock()
		b.end(c, "test")
		b.OnCallMember(ctx, "!r:k", "@u:k", device("laptop", joined))
		eventually(t, "dialled", func() bool { return lk.count() == 2 })
		lk.answer <- nil
		eventually(t, "connected", func() bool { return b.up("!r:k") })
		return b
	}
	t.Run("one from an earlier call", func(t *testing.T) {
		b := start(t)
		b.OnCallMember(ctx, "!r:k", "@u:k", device("phone", left))
		if !b.up("!r:k") {
			t.Fatal("it ended the laptop's call")
		}
		b.OnCallMember(ctx, "!r:k", "@u:k", device("laptop", left))
		if b.up("!r:k") {
			t.Fatal("the laptop hung up, but the call goes on")
		}
	})
	t.Run("the other one is no reason to go on", func(t *testing.T) {
		b := start(t)
		b.OnCallMember(ctx, "!r:k", "@u:k", device("laptop", left))
		if b.up("!r:k") {
			t.Fatal("the laptop hung up, but the call goes on")
		}
	})
	t.Run("moved to another device", func(t *testing.T) {
		b := start(t)
		b.OnCallMember(ctx, "!r:k", "@u:k", device("tablet", joined))
		b.OnCallMember(ctx, "!r:k", "@u:k", device("laptop", left))
		if !b.up("!r:k") {
			t.Fatal("the tablet is still in the call")
		}
		b.OnCallMember(ctx, "!r:k", "@u:k", device("tablet", left))
		if b.up("!r:k") {
			t.Fatal("everybody left, but the call goes on")
		}
	})
}

func TestEncryptionTurnedOn(t *testing.T) {
	ctx := context.Background()
	encrypt := func(mx *fakeMatrix, room string) {
		mx.mu.Lock()
		defer mx.mu.Unlock()
		mx.encrypted = map[string]bool{room: true}
	}
	moved := func(t *testing.T, b *Bridge, mx *fakeMatrix) {
		t.Helper()
		if _, ok := b.rooms.Get("!r:k"); ok {
			t.Error("the encrypted room is still a phone room")
		}
		if pr, ok := b.rooms.Get("!new:k"); !ok || pr.User != "@u:k" || pr.Ghost != "@sip_102:k" {
			t.Errorf("no new room: %v", pr)
		}
		if !mx.has("notice !r:k This room is end-to-end encrypted now") || !mx.has("leave !r:k") {
			t.Errorf("log %v", mx.log)
		}
	}
	t.Run("during a call", func(t *testing.T) {
		b, mx, lk := newTestBridge(t)
		callOut(t, b, lk)
		encrypt(mx, "!r:k")
		b.OnEncrypted(ctx, "!r:k")
		if b.busy() != 0 || !mx.has("notice !r:k Call with 102 ended after") {
			t.Errorf("the call goes on: %v", mx.log)
		}
		moved(t, b, mx)
		b.OnEncrypted(ctx, "!r:k") // again, and in a room that isn't a phone room
		b.OnEncrypted(ctx, "!other:k")
	})
	t.Run("noticed before dialling", func(t *testing.T) {
		b, mx, lk := newTestBridge(t)
		b.OnInvite(ctx, "!r:k", "@sip_102:k", "@u:k")
		encrypt(mx, "!r:k")
		b.OnCallMember(ctx, "!r:k", "@u:k", joined)
		time.Sleep(20 * time.Millisecond)
		if lk.count() != 0 || b.busy() != 0 {
			t.Error("dialled")
		}
		moved(t, b, mx)
	})
	t.Run("noticed before ringing", func(t *testing.T) {
		b, mx, _, a := newInboundBridge(t)
		b.saveRoom("!r:k", PhoneRoom{Ghost: "@sip_102:k", User: "@u:k"})
		encrypt(mx, "!r:k")
		callIn(b, "ch1", "102", "102")
		if room := ringingRoom(t, b, mx, a, "ch1"); room != "!new:k" {
			t.Errorf("rings in %s", room)
		}
		moved(t, b, mx)
	})
}

func TestDamagedStateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "rooms.json")
	r, err := LoadRooms(path)
	if err != nil {
		t.Fatal(err)
	}
	pr := PhoneRoom{Ghost: "@sip_102:k", User: "@u:k"}
	if err := errors.Join(r.Set("!a:k", pr), r.Set("!b:k", pr)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, path + ".bak"} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", p, fi, err)
		}
	}
	for _, bad := range []string{"", `{"!a:k": {"gho`, `["!a:k"]`} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		r, err := LoadRooms(path)
		if err != nil || r.Damaged == nil {
			t.Fatalf("%q: %v, damaged %v", bad, err, r)
		}
		if _, ok := r.Get("!a:k"); !ok || len(r.All()) != 1 {
			t.Fatalf("%q: %v", bad, r.All())
		}
		if got, _ := os.ReadFile(path + ".damaged"); string(got) != bad {
			t.Fatalf("the damaged file wasn't kept: %q", got)
		}
		if err := r.Set("!b:k", pr); err != nil { // the backup stays a good one
			t.Fatal(err)
		}
		if r, err = LoadRooms(path); err != nil || r.Damaged != nil || len(r.All()) != 2 {
			t.Fatalf("after saving again: %v %v", r, err)
		}
		if err := r.Set("!b:k", pr); err != nil {
			t.Fatal(err)
		}
		if err := r.Delete("!b:k"); err != nil {
			t.Fatal(err)
		}
		if err := r.Delete("!b:k"); err != nil { // the file and its backup: only !a:k
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, err = LoadRooms(path); err != nil {
		t.Fatal(err)
	}
	if err := r.Set("!a:k", pr); err != nil {
		t.Fatal(err)
	}
	// Nothing to fall back to: an error that names the file
	_ = os.Remove(path + ".bak")
	_ = os.WriteFile(path, []byte("{"), 0o600)
	if _, err := LoadRooms(path); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("no backup: %v", err)
	}
}

func TestLogoutLeavesNoBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logins.json")
	l, err := LoadLogins(path, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(l.Put("@u:k", "pbx", "udp", SIPCred{Username: "201", HA1: "x"}), l.SetRoom("@u:k", "!b:k"), l.Delete("@u:k")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, path + ".bak"} {
		if data, err := os.ReadFile(p); err != nil || strings.Contains(string(data), "201") || !strings.Contains(string(data), "!b:k") {
			t.Errorf("%s: %s %v", p, data, err)
		}
	}
}

func TestListen(t *testing.T) {
	as := appservice.Create()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if _, _, err := listen(as.Router, as.Middleware, addr); err == nil {
		t.Fatal("the port is taken, and no error")
	}
	_ = l.Close()
	failed, stop, err := listen(as.Router, as.Middleware, addr)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get("http://" + addr + "/_matrix/mau/live")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status %d", resp.StatusCode)
	}
	stop()
	select {
	case err := <-failed:
		t.Errorf("stopping is no failure: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestConfigListen(t *testing.T) {
	for listen, ok := range map[string]bool{"127.0.0.1:29350": true, ":29350": true, "[::1]:29350": true,
		"29350": false, "0.0.0.0": false, "0.0.0.0:": false, "0.0.0.0:0": false, "0.0.0.0:http": false, "0.0.0.0:70000": false} {
		_, err := loadTestConfigBase(t, strings.Replace(baseConfig, "0.0.0.0:29350", listen, 1))
		if (err == nil) != ok || err != nil && !strings.Contains(err.Error(), "appservice.listen") {
			t.Errorf("%s: %v", listen, err)
		}
	}
}

func loadTestConfigBase(t *testing.T, config string) (*Config, error) {
	t.Helper()
	t.Setenv("SIPBRIDGE_LIVEKIT_SECRET", "x")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(path)
}

// A ghost joins only rooms of users who may call, or may log in to; anyone else's invitation is
// declined without joining, whatever server they are on.
func TestInvitesOnlyFromUsers(t *testing.T) {
	b, mx, _ := newTestBridge(t)
	ctx := context.Background()
	b.cfg.LoginsAllowed, b.cfg.credentialsKey = []string{"*:k"}, "key"

	b.OnInvite(ctx, "!1:k", "@sip_102:k", "@other:k") // ARI mode: there are no logins
	if !mx.has("decline !1:k") || mx.has("join !1:k") {
		t.Fatalf("ari mode: %v", mx.log)
	}
	logins := map[string]bool{"@in:elsewhere": true}
	b.hasLogin = func(u string) bool { return logins[u] }
	b.OnInvite(ctx, "!2:k", "@sip_102:k", "@other:k") // may log in
	b.OnInvite(ctx, "!3:k", "@sip_102:k", "@in:elsewhere")
	b.OnInvite(ctx, "!4:k", "@sip_102:k", "@out:elsewhere")
	b.OnInvite(ctx, "!5:k", "@sip_102:k", "@u:k") // in the config
	for room, joins := range map[string]bool{"!2:k": true, "!3:k": true, "!4:k": false, "!5:k": true} {
		if _, stored := b.rooms.Get(room); mx.has("join "+room) != joins || mx.has("decline "+room) == joins || stored != joins {
			t.Errorf("%s: joined %v, want %v: %v", room, mx.has("join "+room), joins, mx.log)
		}
	}

	for i := range maxPhoneRooms {
		b.rooms.m[fmt.Sprintf("!many%d:k", i)] = PhoneRoom{Ghost: "@sip_102:k", User: "@u:k"}
	}
	b.OnInvite(ctx, "!6:k", "@sip_103:k", "@u:k")
	if !mx.has("decline !6:k You have 1000 phone rooms") {
		t.Fatalf("no limit: %v", mx.log[len(mx.log)-2:])
	}
}

// Two first calls from the same number at once share one phone room.
func TestOnePhoneRoom(t *testing.T) {
	b, mx, _ := newTestBridge(t)
	mx.creating = make(chan struct{})
	rooms := make(chan string, 4)
	for range 4 {
		go func() {
			room, _, err := b.phoneRoom(context.Background(), "@sip_201:k", "@u:k", "201 (phone)")
			if err != nil {
				t.Error(err)
			}
			rooms <- room
		}()
	}
	eventually(t, "one is being made", func() bool { return mx.has("create @u:k") })
	// A call from another number doesn't wait for that one
	_ = b.rooms.Set("!other:k", PhoneRoom{Ghost: "@sip_202:k", User: "@u:k"})
	if room, is, err := b.phoneRoom(context.Background(), "@sip_202:k", "@u:k", "202 (phone)"); room != "!other:k" || is != thereAlready || err != nil {
		t.Errorf("%s %v %v", room, is, err)
	}
	close(mx.creating)
	for range 4 {
		if room := <-rooms; room != "!new:k" {
			t.Errorf("room %q", room)
		}
	}
	made := 0
	for _, l := range mx.log {
		if l == "create @u:k" {
			made++
		}
	}
	if made != 1 || len(b.pairs) != 0 {
		t.Errorf("%d rooms made, %d locks left", made, len(b.pairs))
	}
}

// A room stays the one of its first number.
func TestSecondGhostInvited(t *testing.T) {
	ctx := context.Background()
	b, mx, _ := newTestBridge(t)
	b.OnInvite(ctx, "!r:k", "@sip_102:k", "@boss:k")
	b.OnInvite(ctx, "!r:k", "@sip_103:k", "@boss:k")
	if !mx.has("decline !r:k This room is for calls with 102 already. Start another one for 103.") {
		t.Errorf("log %v", mx.log)
	}
	if pr, _ := b.rooms.Get("!r:k"); pr.Ghost != "@sip_102:k" || pr.Since == 0 {
		t.Errorf("%+v", pr)
	}
	// Once the first one is gone, the room is free
	mx.members = map[string]string{"!r:k": "leave"}
	b.OnInvite(ctx, "!r:k", "@sip_103:k", "@boss:k")
	if pr, _ := b.rooms.Get("!r:k"); pr.Ghost != "@sip_103:k" {
		t.Errorf("%+v", pr)
	}
}

// Inviting the ghost to an encrypted room doesn't make another phone room if there is one.
func TestEncryptedInviteWithPhoneRoom(t *testing.T) {
	b, mx, _ := newTestBridge(t)
	_ = b.rooms.Set("!have:k", PhoneRoom{Ghost: "@sip_102:k", User: "@boss:k"})
	mx.encrypted["!enc:k"] = true
	b.OnInvite(context.Background(), "!enc:k", "@sip_102:k", "@boss:k")
	if mx.has("create ") || !mx.has("leave !enc:k") || !mx.has("notice !enc:k Phone calls can't be end-to-end encrypted, so calls to 102 happen in a separate, unencrypted room: you have one already.\nhttps://matrix.to/#/!have:k") {
		t.Errorf("log %v", mx.log)
	}
}
