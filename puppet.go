package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// puppet acts as the users themselves ("double puppeting", as the mautrix bridges call it), and does
// one thing with that: it accepts the ghosts' invitations into phone rooms. Element only rings in rooms
// that the user has joined, so without it the first call from a new number can't ring. The token is that
// of an appservice whose namespace has the homeserver's users (README, "Ringing for the first call").
type puppet struct {
	as     *appservice.AppService
	token  string
	domain string
	direct sync.Mutex // m.direct is read, changed and written back
}

// accept joins the user to the phone room that the ghost has invited them to, and marks it as their
// direct chat, as their client would have: Element X rings full-screen only in those.
func (p *puppet) accept(ctx context.Context, ghost, room, user string) (bool, error) {
	if p == nil || id.UserID(user).Homeserver() != p.domain {
		return false, nil
	}
	cli, err := p.as.NewExternalMautrixClient(id.UserID(user), p.token, "")
	if err != nil {
		return false, err
	}
	cli.SetAppServiceUserID = true
	if _, err := cli.JoinRoomByID(ctx, id.RoomID(room)); err != nil {
		return false, fmt.Errorf("joining as the user: %w", err)
	}
	if err := p.markDirect(ctx, cli, ghost, room); err != nil {
		return true, fmt.Errorf("marking the room as a direct chat: %w", err)
	}
	return true, nil
}

func (p *puppet) markDirect(ctx context.Context, cli *mautrix.Client, ghost, room string) error {
	p.direct.Lock()
	defer p.direct.Unlock()
	// Only the ghost's entry is touched: whatever else is in there stays as it is
	chats := map[string]json.RawMessage{}
	err := cli.GetAccountData(ctx, event.AccountDataDirectChats.Type, &chats)
	if err != nil && !errors.Is(err, mautrix.MNotFound) {
		return err
	}
	if chats == nil { // it was null
		chats = map[string]json.RawMessage{}
	}
	var rooms []string
	if old, ok := chats[ghost]; ok {
		if err := json.Unmarshal(old, &rooms); err != nil {
			return err
		}
	}
	if slices.Contains(rooms, room) {
		return nil
	}
	if chats[ghost], err = json.Marshal(append(rooms, room)); err != nil {
		return err
	}
	return cli.SetAccountData(ctx, event.AccountDataDirectChats.Type, chats)
}
