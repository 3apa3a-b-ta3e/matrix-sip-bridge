package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// The crypto database opens and upgrades (pure-Go SQLite), takes over the appservice's state
// store, and keeps room state across a reopen.
func TestBotCryptoStore(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "crypto.db")
	as := appservice.Create()
	c, err := openBotCrypto(ctx, as, path, "a-long-random-secret-for-tests", zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	if as.StateStore != c.state {
		t.Fatal("the appservice doesn't use the crypto's state store")
	}
	room := id.RoomID("!r:k")
	if err := c.state.SetEncryptionEvent(ctx, room, &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}); err != nil {
		t.Fatal(err)
	}
	_ = c.state.SetMembership(ctx, room, "@v:k", event.MembershipJoin)
	if c.up() {
		t.Fatal("up before its device was set up")
	}
	_ = c.db.RawDB.Close()

	again, err := openBotCrypto(ctx, appservice.Create(), path, "a-long-random-secret-for-tests", zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	if !again.encrypted(ctx, room) {
		t.Fatal("encryption state lost")
	}
	if m, _ := again.state.GetRoomJoinedOrInvitedMembers(ctx, room); len(m) != 1 {
		t.Fatalf("members %v", m)
	}
	if string(pickleKey("a")) == string(pickleKey("b")) || len(pickleKey("a")) != 32 {
		t.Fatal("pickle key")
	}
}
