package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// The ghost's one device: its LiveKit identity is always <ghost>:SIPBRIDGE.
const ghostDevice = "SIPBRIDGE"

const membershipExpiresMS = 4 * 3600 * 1000

// Matrix is what the bridge does on the Matrix side, as the ghosts.
type Matrix interface {
	Join(ctx context.Context, ghost, room string) error
	Leave(ctx context.Context, ghost, room string) error
	Encrypted(ctx context.Context, ghost, room string) (bool, error)
	// Membership is user's membership in room as the ghost sees it: join, invite, leave, ban, or
	// "" (never a member)
	Membership(ctx context.Context, ghost, room, user string) (string, error)
	CreatePhoneRoom(ctx context.Context, ghost, user string) (string, error)
	SetMembership(ctx context.Context, ghost, room string, content map[string]any) (string, error)
	Notify(ctx context.Context, ghost, room, user, membershipEvent string, lifetime time.Duration) (string, error)
	EnsureGhost(ctx context.Context, ghost, name string) error
	Notice(ctx context.Context, ghost, room, text string) error
}

// DialRequest is one outbound call from LiveKit to FreePBX.
type DialRequest struct {
	Room, Identity, Name, To, Extension string
	Ring                                time.Duration
	Pickup                              bool   // LiveKit's leg of a call in: the pickup trunk
	User                                string // the Matrix user: registration mode's account (X-Matrix-User)
}

// LiveKit is what the bridge asks of LiveKit.
type LiveKit interface {
	Dial(ctx context.Context, req DialRequest) error // returns once answered, or with why not
	Present(ctx context.Context, room, identity string) (bool, error)
	Remove(ctx context.Context, room, identity string) error
}

type callState int

const (
	dialing   callState = iota // out: LiveKit is dialling the number
	connected                  // both ways: talking
	ringing                    // in: Element rings the user, the caller hears ringing
	answering                  // in: the user joined; LiveKit dials the pickup number
)

type call struct {
	room, ghost, user, dial string
	state                   callState
	started                 time.Time
	cancel                  context.CancelFunc

	// calls in only
	inbound                   bool
	channel, pickupCh, bridge string // Asterisk's channels (the caller's, LiveKit's leg) and bridge
	pickupID, notification    string
}

type Bridge struct {
	cfg       *Config
	mx        Matrix
	lk        LiveKit
	rooms     *Rooms
	log       zerolog.Logger
	now       func() time.Time
	pollEvery time.Duration

	pbx PBX // nil: calls out only
	// hasLogin says whether a user has an account through the bot (registration mode); nil: none
	hasLogin func(user string) bool

	mu         sync.Mutex
	calls      map[string]*call // by Matrix room
	channels   map[string]*call // calls in, by Asterisk channel (both legs)
	pickups    map[string]*call // calls in being answered, by pickup number
	nextPickup int
}

func NewBridge(cfg *Config, mx Matrix, lk LiveKit, rooms *Rooms, log zerolog.Logger) *Bridge {
	return &Bridge{cfg: cfg, mx: mx, lk: lk, rooms: rooms, log: log, now: time.Now,
		pollEvery: 3 * time.Second, calls: map[string]*call{}, channels: map[string]*call{},
		pickups: map[string]*call{}, nextPickup: int(time.Now().UnixNano() % 1000000)}
}

func localpart(userID string) string {
	s := strings.TrimPrefix(userID, "@")
	if i := strings.IndexByte(s, ':'); i >= 0 {
		return s[:i]
	}
	return s
}

// OnInvite: a user invited a ghost. The ghost joins; an encrypted room can't carry phone audio
// (the phone would hear noise), so then the ghost makes an unencrypted room instead and leaves.
func (b *Bridge) OnInvite(ctx context.Context, room, ghost, inviter string) {
	log := b.log.With().Str("room", room).Str("ghost", ghost).Str("user", inviter).Logger()
	dial, ok := DialString(localpart(ghost))
	if !ok {
		return
	}
	if err := b.mx.Join(ctx, ghost, room); err != nil {
		log.Err(err).Msg("join failed")
		return
	}
	enc, err := b.mx.Encrypted(ctx, ghost, room)
	if err != nil {
		log.Err(err).Msg("can't tell whether the room is encrypted")
		return
	}
	if enc {
		newRoom, err := b.mx.CreatePhoneRoom(ctx, ghost, inviter)
		if err != nil {
			log.Err(err).Msg("creating an unencrypted phone room failed")
			_ = b.mx.Notice(ctx, ghost, room, "Phone calls can't be end-to-end encrypted, and making an unencrypted room for them failed. Ask the administrator.")
			return
		}
		_ = b.rooms.Set(newRoom, PhoneRoom{Ghost: ghost, User: inviter})
		_ = b.mx.Notice(ctx, ghost, room, fmt.Sprintf("Phone calls can't be end-to-end encrypted, so calls to %s happen in a separate, unencrypted room: I've invited you to it.", dial))
		_ = b.mx.Leave(ctx, ghost, room)
		log.Info().Str("phone_room", newRoom).Msg("encrypted room: made an unencrypted phone room")
		return
	}
	_ = b.rooms.Set(room, PhoneRoom{Ghost: ghost, User: inviter})
	_ = b.mx.Notice(ctx, ghost, room, phoneRoomHelp(dial))
	log.Info().Msg("phone room ready")
}

// phoneRoom finds the phone room between a ghost and a user, or makes one and invites the user.
func (b *Bridge) phoneRoom(ctx context.Context, ghost, user, name string) (room string, created bool, err error) {
	if err := b.mx.EnsureGhost(ctx, ghost, name); err != nil {
		return "", false, fmt.Errorf("registering the ghost: %w", err)
	}
	if room, ok := b.rooms.Find(ghost, user); ok {
		// A phone room the user has left (before OnUserLeft existed, or an event it missed): ringing
		// there reaches nobody, so it's forgotten and a new one made. An error keeps the room.
		m, err := b.mx.Membership(ctx, ghost, room, user)
		if err != nil || m == "join" || m == "invite" {
			return room, false, nil
		}
		b.log.Info().Str("room", room).Str("membership", m).Msg("the user isn't in the phone room any more: a new one")
		_ = b.rooms.Delete(room)
		_ = b.mx.Leave(ctx, ghost, room)
	}
	if room, err = b.mx.CreatePhoneRoom(ctx, ghost, user); err != nil {
		return "", false, fmt.Errorf("creating a phone room: %w", err)
	}
	_ = b.rooms.Set(room, PhoneRoom{Ghost: ghost, User: user})
	return room, true, nil
}

// CallTo is the bot's call-to: it finds or makes the user's phone room for a number and returns
// what to tell them. The user starts the call there, as in any phone room.
func (b *Bridge) CallTo(ctx context.Context, user, number string) string {
	lp, err := GhostLocalpart(cleanNumber(number))
	if err != nil {
		return "❌ That isn't a number I can call. For example: call-to +1 555 123-4567, call-to 201, or call-to *43"
	}
	dial, _ := DialString(lp)
	u, ok := b.caller(user)
	if !ok {
		return b.notSetUp()
	}
	if IsExternal(dial) && !u.Outside {
		return extensionsOnly(dial)
	}
	ghost := "@" + lp + ":" + b.cfg.Homeserver.Domain
	room, created, err := b.phoneRoom(ctx, ghost, user, displayName(lp, dial))
	if err != nil {
		b.log.Err(err).Str("ghost", ghost).Str("user", user).Msg("call-to: no phone room")
		return "❌ Making a room for " + dial + " failed. Try again, or ask the administrator."
	}
	link := "https://matrix.to/#/" + room + "?via=" + b.cfg.Homeserver.Domain
	if created {
		_ = b.mx.Notice(ctx, ghost, room, phoneRoomHelp(dial))
		b.log.Info().Str("room", room).Str("ghost", ghost).Str("user", user).Msg("call-to: phone room made")
		return fmt.Sprintf("📞 I've invited you to a room for %s: accept, and start a voice call there.\n%s", dial, link)
	}
	return fmt.Sprintf("📞 You have a room for %s already: start a voice call there.\n%s", dial, link)
}

func phoneRoomHelp(dial string) string {
	return fmt.Sprintf("Start a call here (voice) to call %s. During a call, type digits here (e.g. 1234#) to send them as tones. This room is not end-to-end encrypted.", dial)
}

// notSetUp: what a user who may not place calls is told.
func (b *Bridge) notSetUp() string {
	if b.hasLogin != nil {
		return "You're not set up for phone calls yet: send \"login\" to the bridge bot to connect your SIP account."
	}
	return "You're not set up for phone calls yet (no office extension). Ask the administrator."
}

func extensionsOnly(dial string) string {
	return fmt.Sprintf("You may call office extensions only, not %s.", dial)
}

// OnUserLeft: someone left or was removed from a room (an m.room.member event). If it is a phone
// room and its user, the room is forgotten and the ghost leaves it too: the next call between them
// gets a new room, with an invitation (ringing in a room the user isn't in would reach nobody).
func (b *Bridge) OnUserLeft(ctx context.Context, room, user string) {
	pr, ok := b.rooms.Get(room)
	if !ok || pr.User != user {
		return
	}
	_ = b.rooms.Delete(room)
	_ = b.mx.Leave(ctx, pr.Ghost, room)
	b.log.Info().Str("room", room).Str("user", user).Str("ghost", pr.Ghost).Msg("the user left the phone room: forgotten")
}

// OnCallMember: a call membership changed in a room. The owner joining the call dials the number,
// or answers a call in that is ringing; the owner leaving hangs up.
func (b *Bridge) OnCallMember(ctx context.Context, room, sender string, content map[string]any) {
	pr, ok := b.rooms.Get(room)
	if !ok || sender == pr.Ghost || sender != pr.User {
		return
	}
	active := IsActiveMembership(content)
	b.mu.Lock()
	c := b.calls[room]
	b.mu.Unlock()
	switch {
	case active && c == nil:
		b.start(room, pr)
	case active && c.inbound && c.state == ringing:
		b.answer(c)
	case !active && c != nil && !(c.inbound && c.state == ringing):
		b.end(c, "you hung up")
	}
}

func (b *Bridge) start(room string, pr PhoneRoom) {
	ctx := context.Background()
	dial, _ := DialString(localpart(pr.Ghost))
	u, ok := b.caller(pr.User)
	if !ok {
		_ = b.mx.Notice(ctx, pr.Ghost, room, b.notSetUp())
		return
	}
	if IsExternal(dial) && !u.Outside {
		_ = b.mx.Notice(ctx, pr.Ghost, room, extensionsOnly(dial))
		return
	}
	ring := time.Duration(b.cfg.LiveKit.RingSeconds) * time.Second
	dctx, cancel := context.WithTimeout(context.Background(), ring+15*time.Second)
	c := &call{room: room, ghost: pr.Ghost, user: pr.User, dial: dial, state: dialing, cancel: cancel}
	b.mu.Lock()
	if b.calls[room] != nil {
		b.mu.Unlock()
		cancel()
		return
	}
	b.calls[room] = c
	b.mu.Unlock()
	b.log.Info().Str("room", room).Str("dial", dial).Str("ext", u.Extension).Msg("dialling")
	go b.dial(dctx, c, u, ring)
}

// caller: may this user place calls, and as what? A configured user as configured; a user with a
// login through the bot as their own account, whose PBX decides what may be dialled.
func (b *Bridge) caller(user string) (UserConfig, bool) {
	if u, ok := b.cfg.Users[user]; ok {
		return u, true
	}
	if b.hasLogin != nil && b.hasLogin(user) {
		return UserConfig{Outside: true}, true
	}
	return UserConfig{}, false
}

func (b *Bridge) dial(ctx context.Context, c *call, u UserConfig, ring time.Duration) {
	identity := Identity(c.ghost, ghostDevice)
	err := b.lk.Dial(ctx, DialRequest{Room: LiveKitRoom(c.room), Identity: identity, Name: c.dial,
		To: c.dial, Extension: u.Extension, User: c.user, Ring: ring})
	b.mu.Lock()
	if b.calls[c.room] != c { // hung up meanwhile
		b.mu.Unlock()
		_ = b.lk.Remove(context.Background(), LiveKitRoom(c.room), identity)
		return
	}
	if err != nil {
		delete(b.calls, c.room)
		b.mu.Unlock()
		c.cancel()
		b.log.Info().Err(err).Str("room", c.room).Msg("call not answered")
		_ = b.mx.Notice(context.Background(), c.ghost, c.room, fmt.Sprintf("Call to %s: %s", c.dial, whyNot(err)))
		return
	}
	c.state, c.started = connected, b.now()
	b.mu.Unlock()
	if _, err := b.mx.SetMembership(context.Background(), c.ghost, c.room,
		MembershipContent(c.room, c.ghost, ghostDevice, b.cfg.LiveKit.ServiceURL, membershipExpiresMS)); err != nil {
		b.log.Err(err).Str("room", c.room).Msg("publishing the ghost's membership failed")
	}
	b.log.Info().Str("room", c.room).Str("dial", c.dial).Msg("connected")
	go b.watch(c)
}

// watch notices the phone hanging up (its participant leaves LiveKit's room).
func (b *Bridge) watch(c *call) {
	t := time.NewTicker(b.pollEvery)
	defer t.Stop()
	for range t.C {
		b.mu.Lock()
		cur := b.calls[c.room]
		b.mu.Unlock()
		if cur != c {
			return
		}
		ok, err := b.lk.Present(context.Background(), LiveKitRoom(c.room), Identity(c.ghost, ghostDevice))
		if err != nil {
			b.log.Warn().Err(err).Str("room", c.room).Msg("can't tell whether the phone is still there")
			continue
		}
		if !ok {
			b.end(c, "they hung up")
			return
		}
	}
}

func (b *Bridge) end(c *call, why string) {
	b.mu.Lock()
	if b.calls[c.room] != c {
		b.mu.Unlock()
		return
	}
	delete(b.calls, c.room)
	b.forgetChannelsLocked(c)
	state, started := c.state, c.started
	b.mu.Unlock()
	c.cancel()
	ctx := context.Background()
	if c.inbound {
		b.hangupLegs(ctx, c)
	}
	_ = b.lk.Remove(ctx, LiveKitRoom(c.room), Identity(c.ghost, ghostDevice))
	if state == connected || c.inbound {
		if _, err := b.mx.SetMembership(ctx, c.ghost, c.room, map[string]any{}); err != nil {
			b.log.Err(err).Str("room", c.room).Msg("clearing the ghost's membership failed")
		}
	}
	if state == connected {
		d := b.now().Sub(started).Round(time.Second)
		_ = b.mx.Notice(ctx, c.ghost, c.room, fmt.Sprintf("Call with %s ended after %d:%02d (%s).", c.dial, int(d.Minutes()), int(d.Seconds())%60, why))
	} else if c.inbound {
		_ = b.mx.Notice(ctx, c.ghost, c.room, fmt.Sprintf("Call from %s couldn't be connected (%s).", c.dial, why))
	} else {
		_ = b.mx.Notice(ctx, c.ghost, c.room, fmt.Sprintf("Call to %s cancelled.", c.dial))
	}
	b.log.Info().Str("room", c.room).Str("why", why).Msg("call ended")
}

func whyNot(err error) string {
	s := err.Error()
	switch {
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(s, "timeout"), strings.Contains(s, "408"), strings.Contains(s, "480"):
		return "no answer."
	case strings.Contains(s, "486"), strings.Contains(s, "busy"):
		return "busy."
	case strings.Contains(s, "404"), strings.Contains(s, "484"):
		return "number not found."
	case strings.Contains(s, "403"):
		return "not allowed by the office phone system."
	}
	return "failed (" + s + ")."
}
