package main

import (
	"context"
	"errors"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

var callMemberEventType = event.Type{Type: callMemberType, Class: event.StateEventType}

// MatrixRTC ringing (MSC4075) and declining (MSC4310), as Element sends and handles them.
var (
	notificationEventType = event.Type{Type: "org.matrix.msc4075.rtc.notification", Class: event.MessageEventType}
	declineEventType      = event.Type{Type: "org.matrix.msc4310.rtc.decline", Class: event.MessageEventType}
)

// asMatrix does the Matrix side as the ghosts, through the appservice API.
type asMatrix struct {
	as     *appservice.AppService
	puppet *puppet // nil: the bridge can't act as the users
}

func (m asMatrix) intent(ghost string) *appservice.IntentAPI { return m.as.Intent(id.UserID(ghost)) }

func (m asMatrix) Join(ctx context.Context, ghost, room string) error {
	in := m.intent(ghost)
	if err := in.EnsureRegistered(ctx); err != nil {
		return err
	}
	if dial, ok := DialString(localpart(ghost)); ok {
		_ = in.SetDisplayName(ctx, dial+" (phone)")
	}
	return in.EnsureJoined(ctx, id.RoomID(room))
}

func (m asMatrix) Leave(ctx context.Context, ghost, room string) error {
	_, err := m.intent(ghost).LeaveRoom(ctx, id.RoomID(room))
	return err
}

func (m asMatrix) Decline(ctx context.Context, ghost, room, reason string) error {
	_, err := m.intent(ghost).LeaveRoom(ctx, id.RoomID(room), &mautrix.ReqLeave{Reason: reason})
	return err
}

func (m asMatrix) Encrypted(ctx context.Context, ghost, room string) (bool, error) {
	var c event.EncryptionEventContent
	err := m.intent(ghost).StateEvent(ctx, id.RoomID(room), event.StateEncryption, "", &c)
	if errors.Is(err, mautrix.MNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (m asMatrix) Membership(ctx context.Context, ghost, room, user string) (string, error) {
	var c event.MemberEventContent
	err := m.intent(ghost).StateEvent(ctx, id.RoomID(room), event.StateMember, user, &c)
	if errors.Is(err, mautrix.MNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return string(c.Membership), nil
}

func (m asMatrix) Accept(ctx context.Context, ghost, room, user string) (bool, error) {
	return m.puppet.accept(ctx, ghost, room, user)
}

// CreatePhoneRoom makes an unencrypted DM-style room for one user and one number.
func (m asMatrix) CreatePhoneRoom(ctx context.Context, ghost, user string) (string, error) {
	return m.CreateDM(ctx, ghost, user, "Phone calls through the office PBX. Not end-to-end encrypted.", false, false)
}

// CreateDM makes an unencrypted DM-style room between `creator` and one user: the user gets
// power 50, so they can't turn encryption on (100); anyone may publish call memberships (0).
// closed: nobody else can be invited (the bot's room, where passwords are typed). encrypted:
// end-to-end encrypted from the start (then the user may not turn encryption off either: it
// can't be).
func (m asMatrix) CreateDM(ctx context.Context, creator, user, topic string, closed, encrypted bool) (string, error) {
	in := m.intent(creator)
	if err := in.EnsureRegistered(ctx); err != nil {
		return "", err
	}
	var invite *int
	if closed {
		invite = new(int)
		*invite = 100
	}
	var initial []*event.Event
	if encrypted {
		initial = append(initial, &event.Event{Type: event.StateEncryption,
			Content: event.Content{Parsed: &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1}}})
	}
	resp, err := in.CreateRoom(ctx, &mautrix.ReqCreateRoom{
		InitialState: initial,
		Preset:       "private_chat",
		IsDirect:     true,
		Invite:       []id.UserID{id.UserID(user)},
		Topic:        topic,
		PowerLevelOverride: &event.PowerLevelsEventContent{
			// not the creator: rooms v12 give creators full power and refuse them here
			Users:     map[id.UserID]int{id.UserID(user): 50},
			InvitePtr: invite,
			Events: map[string]int{
				callMemberType:                    0,
				"org.matrix.msc4143.rtc.member":   0,
				event.StateEncryption.Type:        100,
				event.StatePowerLevels.Type:       100,
				event.StateTombstone.Type:         100,
				event.StateHistoryVisibility.Type: 100,
			},
		},
	})
	if err != nil {
		return "", err
	}
	return resp.RoomID.String(), nil
}

// Redact removes an event's content: a password typed to the bot, or digits that may be a PIN.
func (m asMatrix) Redact(ctx context.Context, by, room, eventID string) error {
	_, err := m.intent(by).RedactEvent(ctx, id.RoomID(room), id.EventID(eventID), mautrix.ReqRedact{Reason: "may be a password or a PIN"})
	return err
}

// Members counts a room's joined members.
func (m asMatrix) Members(ctx context.Context, by, room string) (int, error) {
	resp, err := m.intent(by).JoinedMembers(ctx, id.RoomID(room))
	if err != nil {
		return 0, err
	}
	return len(resp.Joined), nil
}

func (m asMatrix) SetMembership(ctx context.Context, ghost, room string, content map[string]any) (string, error) {
	resp, err := m.intent(ghost).SendStateEvent(ctx, id.RoomID(room), callMemberEventType,
		MembershipStateKey(ghost, ghostDevice), content)
	if err != nil {
		return "", err
	}
	return resp.EventID.String(), nil
}

func (m asMatrix) InCall(ctx context.Context, ghost, room string) (bool, error) {
	var c map[string]any
	err := m.intent(ghost).StateEvent(ctx, id.RoomID(room), callMemberEventType, MembershipStateKey(ghost, ghostDevice), &c)
	if errors.Is(err, mautrix.MNotFound) || errors.Is(err, mautrix.MForbidden) { // never set; not in the room any more
		return false, nil
	}
	return IsActiveMembership(c), err
}

// Notify rings `user` for the ghost's call in the room (docs/DESIGN.md, "Ringing test"):
// the mention is what makes Synapse push it; it refers to the ghost's membership event.
func (m asMatrix) Notify(ctx context.Context, ghost, room, user, membershipEvent string, lifetime time.Duration) (string, error) {
	resp, err := m.intent(ghost).SendMessageEvent(ctx, id.RoomID(room), notificationEventType, map[string]any{
		"m.mentions":        map[string]any{"user_ids": []string{user}},
		"notification_type": "ring",
		"m.call.intent":     "audio",
		"sender_ts":         time.Now().UnixMilli(),
		"lifetime":          lifetime.Milliseconds(),
		"m.relates_to":      map[string]any{"rel_type": "m.reference", "event_id": membershipEvent},
		"slot_id":           "m.call#ROOM",
	})
	if err != nil {
		return "", err
	}
	return resp.EventID.String(), nil
}

// EnsureGhost registers a ghost and gives it its display name.
func (m asMatrix) EnsureGhost(ctx context.Context, ghost, name string) error {
	in := m.intent(ghost)
	if err := in.EnsureRegistered(ctx); err != nil {
		return err
	}
	return in.SetDisplayName(ctx, name)
}

func (m asMatrix) Notice(ctx context.Context, ghost, room, text string) error {
	_, err := m.intent(ghost).SendNotice(ctx, id.RoomID(room), text)
	return err
}

// Tell sends a message that mentions the user. Unlike notices, which the default push rules mute, clients
// notify them of it.
func (m asMatrix) Tell(ctx context.Context, ghost, room, user, text string) error {
	_, err := m.intent(ghost).SendMessageEvent(ctx, id.RoomID(room), event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgText, Body: text, Mentions: &event.Mentions{UserIDs: []id.UserID{id.UserID(user)}}})
	return err
}

// queryHandler answers Synapse's "does this user exist?" for ghosts, so a DM with
// @sip_<number> can be started from any client.
type queryHandler struct{ as *appservice.AppService }

func (q queryHandler) QueryAlias(id.RoomAlias) bool { return false }
func (q queryHandler) QueryUser(userID id.UserID) bool {
	dial, ok := DialString(userID.Localpart())
	if !ok || userID.Homeserver() != q.as.HomeserverDomain {
		return false
	}
	in := q.as.Intent(userID)
	ctx := context.Background()
	if err := in.EnsureRegistered(ctx); err != nil {
		return false
	}
	_ = in.SetDisplayName(ctx, dial+" (phone)")
	return true
}

// botMX is asMatrix for the bot, with end-to-end encryption once its device is up (botcrypto.go).
type botMX struct {
	asMatrix
	c *botCrypto // nil: no encryption
}

func (m botMX) on() bool { return m.c != nil && m.c.up() }

// CreateDM: encrypted when the bot can be.
func (m botMX) CreateDM(ctx context.Context, creator, user, topic string, closed bool) (string, error) {
	on := m.on()
	room, err := m.asMatrix.CreateDM(ctx, creator, user, topic, closed, on)
	if err != nil || !on {
		return room, err
	}
	rid := id.RoomID(room)
	_ = m.c.state.SetEncryptionEvent(ctx, rid, &event.EncryptionEventContent{Algorithm: id.AlgorithmMegolmV1})
	_ = m.c.state.SetMembership(ctx, rid, id.UserID(creator), event.MembershipJoin)
	_ = m.c.state.SetMembership(ctx, rid, id.UserID(user), event.MembershipInvite)
	return room, nil
}

// Encrypted: and if so, the crypto learns the room (its settings and members).
func (m botMX) Encrypted(ctx context.Context, as, room string) (bool, error) {
	enc, err := m.asMatrix.Encrypted(ctx, as, room)
	if err == nil && enc && m.on() {
		err = m.c.track(ctx, id.RoomID(room))
	}
	return enc, err
}

// Notice: encrypted in an encrypted room.
func (m botMX) Notice(ctx context.Context, as, room, text string) error {
	if m.on() && m.c.encrypted(ctx, id.RoomID(room)) {
		return m.c.send(ctx, id.RoomID(room), event.EventMessage, &event.MessageEventContent{MsgType: event.MsgNotice, Body: text})
	}
	return m.asMatrix.Notice(ctx, as, room, text)
}
