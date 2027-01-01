package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/rs/zerolog"
	"github.com/twitchtv/twirp"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	"maunium.net/go/mautrix"
)

// The ghost's one device: its LiveKit identity is always <ghost>:SIPBRIDGE.
const ghostDevice = "SIPBRIDGE"

// membershipLifetime: clients take the ghost for gone from the call this long after its membership was
// published. It is published again halfway, so that it lasts as long as the call, and not much longer
// if the bridge dies.
const membershipLifetime = time.Hour

// Matrix is what the bridge does on the Matrix side, as the ghosts.
type Matrix interface {
	Join(ctx context.Context, ghost, room string) error
	Leave(ctx context.Context, ghost, room string) error
	// Decline turns an invitation down without ever joining; clients show the reason
	Decline(ctx context.Context, ghost, room, reason string) error
	Encrypted(ctx context.Context, ghost, room string) (bool, error)
	// Membership is user's membership in room as the ghost sees it: join, invite, leave, ban, or
	// "" (never a member)
	Membership(ctx context.Context, ghost, room, user string) (string, error)
	CreatePhoneRoom(ctx context.Context, ghost, user string) (string, error)
	// Accept accepts the ghost's invitation for the user, if the bridge may act as them (false: it may
	// not, so the user has to)
	Accept(ctx context.Context, ghost, room, user string) (bool, error)
	SetMembership(ctx context.Context, ghost, room string, content map[string]any) (string, error)
	// InCall: the ghost's call membership in the room is an active one
	InCall(ctx context.Context, ghost, room string) (bool, error)
	Notify(ctx context.Context, ghost, room, user, membershipEvent string, lifetime time.Duration) (string, error)
	EnsureGhost(ctx context.Context, ghost, name string) error
	Notice(ctx context.Context, ghost, room, text string) error
	// Tell sends a message that notifies the user (notices don't)
	Tell(ctx context.Context, ghost, room, user, text string) error
	Redact(ctx context.Context, ghost, room, eventID string) error
}

// DialRequest is one outbound call from LiveKit to FreePBX.
type DialRequest struct {
	Room, Identity, Name, To, Extension string
	Ring                                time.Duration
	Pickup                              bool   // LiveKit's leg of a call in: the pickup trunk
	User                                string // the Matrix user: registration mode's account (X-Matrix-User)
	// CallID is the call's secret, one-time name (X-Matrix-Call): registration mode takes an INVITE
	// from livekit-sip only with the one it expects
	CallID    string
	MaxLength time.Duration // LiveKit ends the call after this long (0: its own limit)
}

// LiveKit is what the bridge asks of LiveKit.
type LiveKit interface {
	Dial(ctx context.Context, req DialRequest) error // returns once answered, or with why not
	// Present: whether identity (the phone) is in the room, and whether anyone else is
	Present(ctx context.Context, room, identity string) (phone, others bool, err error)
	Remove(ctx context.Context, room, identity string) error
	// ActiveRooms are the names of the rooms that exist now
	ActiveRooms(ctx context.Context) (map[string]bool, error)
}

// callOuts is a PBX side that takes LiveKit's INVITEs itself (registration mode).
type callOuts interface {
	// Expect lets livekit-sip place this one call; Forget ends that
	Expect(req DialRequest)
	Forget(callID string)
	// EndCallOut hangs up a call out on the PBX, if LiveKit's own hang-up doesn't do it soon
	EndCallOut(callID string)
}

type callState int

const (
	dialing   callState = iota // out: LiveKit is dialling the number
	connected                  // both ways: talking
	ringing                    // in: Element rings the user, the caller hears ringing
	answering                  // in: the user joined; LiveKit dials the pickup number
)

type call struct {
	id                      string // DialRequest.CallID
	room, ghost, user, dial string
	state                   callState
	placed, started         time.Time // dialled or rung; answered
	cancel                  context.CancelFunc
	// devices are the user's devices that joined this call (state keys): it ends when the last one
	// leaves. One that was in an earlier call and hasn't left that doesn't count.
	devices map[string]bool

	// calls in only
	inbound                   bool
	channel, pickupCh, bridge string // Asterisk's channels (the caller's, LiveKit's leg) and bridge
	pickupID, notification    string
	gone                      bool // the caller hung up before the call was set up
}

// newCallID is unguessable: with it, an INVITE is known to come from this bridge's own request.
func newCallID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return hex.EncodeToString(b)
}

// ghostMember is the ghost's call membership in one room. Its lock puts the membership's changes
// in order: a call that ended while its membership was being published takes it down afterwards,
// and doesn't take down the next call's.
type ghostMember struct {
	mu    sync.Mutex
	owner *call     // whose call the published membership is for (nil: none published)
	since time.Time // when it was first published for that call
}

type Bridge struct {
	cfg       *Config
	mx        Matrix
	lk        LiveKit
	rooms     *Rooms
	log       zerolog.Logger
	now       func() time.Time
	pollEvery time.Duration
	// aloneFor: a call whose user has been missing from LiveKit's room this long is hung up;
	// phoneGrace: how long the phone may be missing from it at the start of a call in
	aloneFor, phoneGrace time.Duration

	pbx     PBX // nil: calls out only
	metrics *metrics
	// hasLogin says whether a user has an account through the bot (registration mode); nil: none
	hasLogin func(user string) bool

	mu         sync.Mutex
	calls      map[string]*call // by Matrix room
	channels   map[string]*call // calls in, by Asterisk channel (both legs)
	pickups    map[string]*call // calls in being answered, by pickup number
	nextPickup int
	members    map[string]*ghostMember    // by Matrix room
	pairs      map[string]*pairLock       // by ghost and user, while their phone room is looked for
	joined     map[string]map[string]bool // users' devices in the call (state keys), by Matrix room
	recent     map[string][]time.Time     // when each user's calls out of the last hour started
	ended      map[string]time.Time       // when the last call ended, by Matrix room
	closing    bool                       // shutting down: no new calls
}

func NewBridge(cfg *Config, mx Matrix, lk LiveKit, rooms *Rooms, log zerolog.Logger) *Bridge {
	b := &Bridge{cfg: cfg, mx: mx, lk: lk, rooms: rooms, log: log, now: time.Now,
		pollEvery: 3 * time.Second, aloneFor: time.Minute, phoneGrace: 15 * time.Second,
		calls: map[string]*call{}, channels: map[string]*call{},
		pickups: map[string]*call{}, nextPickup: int(time.Now().UnixNano() % 1000000),
		members: map[string]*ghostMember{}, pairs: map[string]*pairLock{}, joined: map[string]map[string]bool{}, recent: map[string][]time.Time{},
		ended: map[string]time.Time{}}
	b.metrics = newMetrics(func() int {
		b.mu.Lock()
		defer b.mu.Unlock()
		return len(b.calls)
	})
	return b
}

// saveRoom and forgetRoom keep the phone rooms. If the file can't be written, the bridge goes on with
// what it has in memory; the log says that it will be lost at the next restart.
func (b *Bridge) saveRoom(room string, pr PhoneRoom) {
	if pr.Since == 0 {
		pr.Since = b.now().Unix()
	}
	if err := b.rooms.Set(room, pr); err != nil {
		b.log.Err(err).Str("room", room).Msg("saving the phone rooms failed: this one is forgotten at the next restart")
	}
}

func (b *Bridge) forgetRoom(room string) {
	if err := b.rooms.Delete(room); err != nil {
		b.log.Err(err).Str("room", room).Msg("saving the phone rooms failed: one that is no longer used comes back at the next restart")
	}
}

// dropLocked: c is no longer its room's call (b.mu held).
func (b *Bridge) dropLocked(c *call) {
	delete(b.calls, c.room)
	b.ended[c.room] = b.now()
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
	// Anyone who can reach the homeserver can invite a ghost, from other servers too: only those who
	// may call get it into a room
	why := ""
	if !b.mayInvite(inviter) {
		why = "You're not set up for phone calls here. Ask the administrator."
	} else if b.rooms.Count(inviter) >= maxPhoneRooms {
		why = fmt.Sprintf("You have %d phone rooms already, the most allowed. Leave some of them first.", maxPhoneRooms)
	}
	// A room is for one number: with a second ghost, a call there couldn't tell which one is meant
	if pr, ok := b.rooms.Get(room); ok && why == "" && pr.Ghost != ghost {
		m, err := b.mx.Membership(ctx, pr.Ghost, room, pr.Ghost)
		if m == "join" || err != nil && !errors.Is(err, mautrix.MForbidden) { // forbidden: not in the room
			other, _ := DialString(localpart(pr.Ghost))
			why = fmt.Sprintf("This room is for calls with %s already. Start another one for %s.", other, dial)
		}
	}
	if why != "" {
		log.Info().Str("why", why).Msg("invitation declined")
		if err := b.mx.Decline(ctx, ghost, room, why); err != nil {
			log.Warn().Err(err).Msg("declining the invitation failed")
		}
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
		newRoom, is, err := b.phoneRoom(ctx, ghost, inviter, displayName(localpart(ghost), dial))
		if err != nil {
			log.Err(err).Msg("creating an unencrypted phone room failed")
			_ = b.mx.Notice(ctx, ghost, room, "Phone calls can't be end-to-end encrypted, and making an unencrypted room for them failed. Ask the administrator.")
			return
		}
		where := "I've invited you to it."
		switch is {
		case joinedTo:
			where = "it's among your chats now.\n" + b.link(newRoom)
		case thereAlready:
			where = "you have one already.\n" + b.link(newRoom)
		}
		_ = b.mx.Notice(ctx, ghost, room, fmt.Sprintf("Phone calls can't be end-to-end encrypted, so calls to %s happen in a separate, unencrypted room: %s", dial, where))
		_ = b.mx.Leave(ctx, ghost, room)
		log.Info().Str("phone_room", newRoom).Msg("encrypted room: calls happen in an unencrypted phone room")
		return
	}
	b.saveRoom(room, PhoneRoom{Ghost: ghost, User: inviter})
	_ = b.mx.Notice(ctx, ghost, room, phoneRoomHelp(dial))
	log.Info().Msg("phone room ready")
}

// maxPhoneRooms: how many phone rooms a user can have ghosts invited to.
const maxPhoneRooms = 1000

// mayInvite: users who may call (the config's, and those with a login), and those who may log in, who
// are told how to when they call.
func (b *Bridge) mayInvite(user string) bool {
	if _, ok := b.caller(user); ok {
		return true
	}
	return b.hasLogin != nil && b.cfg.credentialsKey != "" && loginAllowed(b.cfg.LoginsAllowed, user)
}

// lockPair keeps two calls between the same ghost and user from both making a phone room.
func (b *Bridge) lockPair(ghost, user string) (unlock func()) {
	key := ghost + " " + user
	b.mu.Lock()
	l := b.pairs[key]
	if l == nil {
		l = &pairLock{}
		b.pairs[key] = l
	}
	l.users++
	b.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		b.mu.Lock()
		defer b.mu.Unlock()
		if l.users--; l.users == 0 {
			delete(b.pairs, key)
		}
	}
}

type pairLock struct {
	sync.Mutex
	users int // who has it or waits for it (Bridge.mu held)
}

// roomIs is how phoneRoom came by a room.
type roomIs int

const (
	thereAlready roomIs = iota
	invitedTo           // new: the user has an invitation
	joinedTo            // new: the user is in it
)

// phoneRoom finds the phone room between a ghost and a user, or makes one and invites the user.
func (b *Bridge) phoneRoom(ctx context.Context, ghost, user, name string) (room string, is roomIs, err error) {
	defer b.lockPair(ghost, user)()
	if err := b.mx.EnsureGhost(ctx, ghost, name); err != nil {
		return "", 0, fmt.Errorf("registering the ghost: %w", err)
	}
	for {
		room, ok := b.rooms.Find(ghost, user)
		if !ok {
			break
		}
		// A phone room the user has left, or that is encrypted now (an event the bridge missed):
		// ringing there reaches nobody, or gives a call without sound, so it's forgotten and a new
		// one made. An error keeps the room.
		m, err := b.mx.Membership(ctx, ghost, room, user)
		if err == nil && m != "join" && m != "invite" {
			b.log.Info().Str("room", room).Str("membership", m).Msg("the user isn't in the phone room any more: a new one")
		} else if enc, err := b.mx.Encrypted(ctx, ghost, room); err == nil && enc {
			b.log.Info().Str("room", room).Msg("the phone room is encrypted now: a new one")
			_ = b.mx.Notice(ctx, ghost, room, "This room is end-to-end encrypted now, and phone calls can't be. They go on in a separate, unencrypted room, which I'm making now.")
		} else {
			if m == "invite" { // ringing there reaches nobody either
				b.accept(ctx, ghost, room, user)
			}
			return room, thereAlready, nil
		}
		b.forgetRoom(room)
		_ = b.mx.Leave(ctx, ghost, room)
	}
	if room, err = b.mx.CreatePhoneRoom(ctx, ghost, user); err != nil {
		return "", 0, fmt.Errorf("creating a phone room: %w", err)
	}
	b.saveRoom(room, PhoneRoom{Ghost: ghost, User: user})
	if b.accept(ctx, ghost, room, user) {
		return room, joinedTo, nil
	}
	return room, invitedTo, nil
}

// accept accepts the ghost's invitation for the user, if the bridge may: Element only rings in rooms the
// user has joined.
func (b *Bridge) accept(ctx context.Context, ghost, room, user string) bool {
	ok, err := b.mx.Accept(ctx, ghost, room, user)
	if err != nil { // it can be half done
		b.log.Warn().Err(err).Str("room", room).Str("user", user).Bool("joined", ok).Msg("accepting the invitation for the user failed")
	}
	return ok
}

// CallTo is the bot's call-to: it finds or makes the user's phone room for a number and returns
// what to tell them. The user starts the call there, as in any phone room.
func (b *Bridge) CallTo(ctx context.Context, user, number string) string {
	lp, err := GhostLocalpart(b.cfg.number(number))
	if err != nil {
		return "❌ That isn't a number I can call. For example: call-to +1 555 123-4567, call-to 201, or call-to *43"
	}
	dial, _ := DialString(lp)
	u, ok := b.caller(user)
	if !ok {
		return b.notSetUp()
	}
	if why := b.cfg.refusal(u, dial); why != "" {
		return why
	}
	ghost := "@" + lp + ":" + b.cfg.Homeserver.Domain
	room, is, err := b.phoneRoom(ctx, ghost, user, displayName(lp, dial))
	if err != nil {
		b.log.Err(err).Str("ghost", ghost).Str("user", user).Msg("call-to: no phone room")
		return "❌ Making a room for " + dial + " failed. Try again, or ask the administrator."
	}
	link := b.link(room)
	if is != thereAlready {
		_ = b.mx.Notice(ctx, ghost, room, phoneRoomHelp(dial))
		b.log.Info().Str("room", room).Str("ghost", ghost).Str("user", user).Msg("call-to: phone room made")
		if is == joinedTo {
			return fmt.Sprintf("📞 Here is your room for %s: start a voice call there.\n%s", dial, link)
		}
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
// room and its user, a call there ends, the room is forgotten and the ghost leaves it too: the next
// call between them gets a new room, with an invitation (ringing in a room the user isn't in would
// reach nobody).
func (b *Bridge) OnUserLeft(ctx context.Context, room, user string) {
	pr, ok := b.rooms.Get(room)
	if !ok || pr.User != user {
		return
	}
	b.closeRoom(room, "you left the room")
	_ = b.mx.Leave(ctx, pr.Ghost, room)
	b.log.Info().Str("room", room).Str("user", user).Str("ghost", pr.Ghost).Msg("the user left the phone room: forgotten")
}

// closeRoom ends a phone room's call, if there is one, and forgets the room.
func (b *Bridge) closeRoom(room, why string) {
	b.mu.Lock()
	delete(b.joined, room)
	c := b.calls[room]
	isRinging := c != nil && c.state == ringing
	b.mu.Unlock()
	switch {
	case isRinging:
		b.missed(c, why)
	case c != nil:
		b.end(c, why)
	}
	b.mu.Lock()
	delete(b.ended, room)
	b.mu.Unlock()
	b.forgetRoom(room)
}

// OnEncrypted: end-to-end encryption was turned on in a room, which can't be undone. In a phone room,
// Element would encrypt the next call's audio, which the phone can't play: calls go on in a new room.
func (b *Bridge) OnEncrypted(ctx context.Context, room string) {
	if pr, ok := b.rooms.Get(room); ok {
		b.moveRoom(ctx, room, pr)
	}
}

func (b *Bridge) moveRoom(ctx context.Context, room string, pr PhoneRoom) {
	log := b.log.With().Str("room", room).Str("ghost", pr.Ghost).Str("user", pr.User).Logger()
	b.closeRoom(room, "end-to-end encryption was turned on in this room")
	lp := localpart(pr.Ghost)
	dial, _ := DialString(lp)
	newRoom, is, err := b.phoneRoom(ctx, pr.Ghost, pr.User, displayName(lp, dial))
	if err != nil {
		log.Err(err).Msg("the phone room is encrypted now, and making a new one failed")
		b.saveRoom(room, pr) // tried again when there is a call
		_ = b.mx.Notice(ctx, pr.Ghost, room, "This room is end-to-end encrypted now, and phone calls can't be. Making a separate room for them failed: try again later, or ask the administrator.")
		return
	}
	if is != thereAlready && dial != "" {
		_ = b.mx.Notice(ctx, pr.Ghost, newRoom, phoneRoomHelp(dial))
	}
	_ = b.mx.Notice(ctx, pr.Ghost, room, "This room is end-to-end encrypted now, and phone calls can't be. They go on in a separate, unencrypted room:\n"+b.link(newRoom))
	_ = b.mx.Leave(ctx, pr.Ghost, room)
	log.Info().Str("phone_room", newRoom).Msg("the phone room is encrypted now: calls go on in another one")
}

func (b *Bridge) link(room string) string {
	return "https://matrix.to/#/" + room + "?via=" + b.cfg.Homeserver.Domain
}

// staleJoin: a join older than this isn't a wish to call now (events the homeserver kept while the
// bridge was down).
const staleJoin = time.Minute

// OnCallMember: a call membership changed in a room. The owner joining the call dials the number,
// or answers a call in that is ringing; the owner leaving hangs up, once none of their devices that
// joined this call is left in it.
//
// Only joining dials: clients send an active membership again while they stay in the call (to
// extend its expiry, or because their camera went on), and after the phone hung up the user is
// usually still sitting in it.
func (b *Bridge) OnCallMember(ctx context.Context, room, sender string, m CallMember) {
	pr, ok := b.rooms.Get(room)
	if !ok || sender == pr.Ghost || sender != pr.User {
		return
	}
	active := IsActiveMembership(m.Content)
	if active && m.expired() {
		return
	}
	b.mu.Lock()
	was := b.joined[room][m.StateKey]
	if !active {
		delete(b.joined[room], m.StateKey)
	} else {
		if b.joined[room] == nil {
			b.joined[room] = map[string]bool{}
		}
		b.joined[room][m.StateKey] = true
	}
	c := b.calls[room]
	state, inbound, leaves := dialing, false, false
	if c != nil {
		state, inbound = c.state, c.inbound
		switch {
		case !active:
			wasIn := c.devices[m.StateKey]
			delete(c.devices, m.StateKey)
			leaves = wasIn && len(c.devices) == 0
		case !m.refresh():
			c.addDeviceLocked(m.StateKey)
		}
	}
	b.mu.Unlock()
	log := b.log.With().Str("room", room).Str("user", sender).Logger()
	switch {
	case active && c == nil && m.Age > staleJoin:
		log.Info().Dur("age", m.Age).Msg("the user joined the call a while ago: not dialling")
	case active && c == nil && (was || m.refresh()):
		log.Info().Msg("the user is still in an earlier call: not dialling")
		dial, _ := DialString(localpart(pr.Ghost))
		_ = b.mx.Notice(ctx, pr.Ghost, room, fmt.Sprintf("Not calling %s again: you're still in the earlier call here. To call, leave it and start a new one.", dial))
	case active && c == nil:
		b.start(room, pr, m.StateKey)
	case active && inbound && state == ringing:
		b.answer(c)
	case leaves && !(inbound && state == ringing):
		b.end(c, "you hung up")
	case !active && c != nil:
		log.Info().Msg("one of the user's devices left the call; another one is still in it, or hasn't joined yet")
	}
}

// addDeviceLocked: one of the user's devices joined the call (b.mu held).
func (c *call) addDeviceLocked(device string) {
	if c.devices == nil {
		c.devices = map[string]bool{}
	}
	c.devices[device] = true
}

func (b *Bridge) start(room string, pr PhoneRoom, device string) {
	ctx := context.Background()
	dial, ok := DialString(localpart(pr.Ghost))
	if !ok { // the anonymous caller's room: there is no number to call
		_ = b.mx.Notice(ctx, pr.Ghost, room, "There's no number to call here.")
		return
	}
	u, ok := b.caller(pr.User)
	if !ok {
		_ = b.mx.Notice(ctx, pr.Ghost, room, b.notSetUp())
		return
	}
	log := b.log.With().Str("room", room).Str("user", pr.User).Str("dial", dial).Logger()
	if why := b.cfg.refusal(u, dial); why != "" {
		log.Info().Msg("a call that isn't allowed: refused")
		b.metrics.ended(out, resultRefused)
		_ = b.mx.Notice(ctx, pr.Ghost, room, why)
		return
	}
	if enc, err := b.mx.Encrypted(ctx, pr.Ghost, room); err != nil {
		log.Warn().Err(err).Msg("can't tell whether the room is encrypted: dialling all the same")
	} else if enc {
		b.moveRoom(ctx, room, pr)
		return
	}
	ring := time.Duration(b.cfg.LiveKit.RingSeconds) * time.Second
	dctx, cancel := context.WithTimeout(context.Background(), ring+15*time.Second)
	c := &call{id: newCallID(), room: room, ghost: pr.Ghost, user: pr.User, dial: dial, state: dialing, cancel: cancel,
		devices: map[string]bool{device: true}, placed: b.now()}
	b.mu.Lock()
	if b.calls[room] != nil {
		b.mu.Unlock()
		cancel()
		return
	}
	why := "the bridge is restarting; try again in a minute"
	if !b.closing {
		why = b.overLimitLocked(pr.User)
	}
	if why != "" {
		b.mu.Unlock()
		cancel()
		log.Warn().Str("why", why).Msg("call out refused")
		b.metrics.ended(out, resultRefused)
		_ = b.mx.Notice(ctx, pr.Ghost, room, fmt.Sprintf("Not calling %s: %s.", dial, why))
		return
	}
	b.calls[room] = c
	b.mu.Unlock()
	log.Info().Str("ext", u.Extension).Msg("dialling")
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

// place has LiveKit place a call; registration mode's side takes LiveKit's INVITE for it only
// while this runs.
func (b *Bridge) place(ctx context.Context, req DialRequest) error {
	req.MaxLength = b.cfg.Limits.callLength()
	if co, ok := b.pbx.(callOuts); ok {
		co.Expect(req)
		defer co.Forget(req.CallID)
	} else {
		req.CallID = "" // the PBX has no use for it
	}
	return b.lk.Dial(ctx, req)
}

func (b *Bridge) dial(ctx context.Context, c *call, u UserConfig, ring time.Duration) {
	identity := Identity(c.ghost, ghostDevice)
	err := b.place(ctx, DialRequest{Room: LiveKitRoom(c.room), Identity: identity, Name: c.dial,
		To: c.dial, Extension: u.Extension, User: c.user, Ring: ring, CallID: c.id})
	b.mu.Lock()
	if b.calls[c.room] != c { // hung up meanwhile
		b.mu.Unlock()
		_ = b.lk.Remove(context.Background(), LiveKitRoom(c.room), identity)
		return
	}
	if err != nil {
		b.dropLocked(c)
		b.mu.Unlock()
		c.cancel()
		b.log.Info().Err(err).Str("room", c.room).Msg("call not answered")
		why, result := whyNot(err)
		b.metrics.ended(out, result)
		_ = b.mx.Notice(context.Background(), c.ghost, c.room, fmt.Sprintf("Call to %s: %s", c.dial, why))
		return
	}
	c.state, c.started = connected, b.now()
	b.mu.Unlock()
	if _, ok, err := b.publish(c); err != nil {
		b.log.Err(err).Str("room", c.room).Msg("publishing the ghost's membership failed")
	} else if !ok { // hung up just now
		return
	}
	b.log.Info().Str("room", c.room).Str("dial", c.dial).Msg("connected")
	b.metrics.answered(out, b.now().Sub(c.placed))
	go b.watch(c)
}

func (b *Bridge) member(room string) *ghostMember {
	b.mu.Lock()
	defer b.mu.Unlock()
	m := b.members[room]
	if m == nil {
		m = &ghostMember{}
		b.members[room] = m
	}
	return m
}

// current: c is still its room's call.
func (b *Bridge) current(c *call) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[c.room] == c
}

// membershipTimeout bounds one change of a membership: the next one waits for it.
const membershipTimeout = 30 * time.Second

// publish makes the ghost a member of the call, unless c has ended (ok false).
func (b *Bridge) publish(c *call) (eventID string, ok bool, err error) {
	m := b.member(c.room)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !b.current(c) {
		return "", false, nil
	}
	m.owner, m.since = c, b.now() // also if it fails: it may have arrived all the same
	ctx, cancel := context.WithTimeout(context.Background(), membershipTimeout)
	defer cancel()
	eventID, err = b.mx.SetMembership(ctx, c.ghost, c.room,
		MembershipContent(c.room, c.ghost, ghostDevice, b.cfg.LiveKit.ServiceURL, membershipLifetime, time.Time{}))
	return eventID, err == nil, err
}

// extend publishes the ghost's membership again, to last for another membershipLifetime from now.
func (b *Bridge) extend(c *call) error {
	m := b.member(c.room)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.owner != c || !b.current(c) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), membershipTimeout)
	defer cancel()
	// Its lifetime counts from when the ghost joined
	_, err := b.mx.SetMembership(ctx, c.ghost, c.room,
		MembershipContent(c.room, c.ghost, ghostDevice, b.cfg.LiveKit.ServiceURL, b.now().Sub(m.since)+membershipLifetime, m.since))
	return err
}

// unpublish clears the ghost's membership if it is c's.
func (b *Bridge) unpublish(c *call) {
	m := b.member(c.room)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.owner != c {
		return
	}
	m.owner = nil
	ctx, cancel := context.WithTimeout(context.Background(), membershipTimeout)
	defer cancel()
	if _, err := b.mx.SetMembership(ctx, c.ghost, c.room, map[string]any{}); err != nil {
		b.log.Err(err).Str("room", c.room).Msg("clearing the ghost's membership failed")
	}
}

// watch notices what nobody tells the bridge: the phone hanging up (its participant leaves
// LiveKit's room), the user's client being gone without having left the call (it crashed or lost
// its network), and a call that LiveKit should have ended for its length. It also keeps the ghost's
// membership from running out.
func (b *Bridge) watch(c *call) {
	b.mu.Lock()
	started := c.started
	b.mu.Unlock()
	length := b.cfg.Limits.callLength()
	var phoneGone, alone time.Time // since when; zero: not
	extendAt := b.now().Add(membershipLifetime / 2)
	t := time.NewTicker(b.pollEvery)
	defer t.Stop()
	for range t.C {
		if !b.current(c) {
			return
		}
		if now := b.now(); !now.Before(extendAt) {
			extendAt = now.Add(membershipLifetime / 2)
			if err := b.extend(c); err != nil {
				b.log.Warn().Err(err).Str("room", c.room).Msg("extending the ghost's membership failed: trying again in a minute")
				extendAt = now.Add(time.Minute)
			}
		}
		tooLong := length > 0 && b.now().Sub(started) >= length
		if tooLong && b.now().Sub(started) >= length+time.Minute {
			b.end(c, "the longest a call may last was reached")
			return
		}
		phone, others, err := b.lk.Present(context.Background(), LiveKitRoom(c.room), Identity(c.ghost, ghostDevice))
		if err != nil {
			b.log.Warn().Err(err).Str("room", c.room).Msg("can't tell whether the phone is still there")
			continue
		}
		now := b.now()
		switch {
		case phone:
			phoneGone = time.Time{}
		case tooLong:
			b.end(c, "the longest a call may last was reached")
			return
		case !c.inbound:
			b.end(c, "they hung up")
			return
		case phoneGone.IsZero(): // a call in: its hang-up is the PBX's to report, and comes first
			phoneGone = now
		case now.Sub(phoneGone) >= b.phoneGrace:
			b.end(c, "the connection to the phone was lost")
			return
		}
		switch {
		case others:
			alone = time.Time{}
		case alone.IsZero():
			alone = now
		case now.Sub(alone) >= b.aloneFor:
			b.mu.Lock()
			delete(b.joined, c.room) // gone without leaving: joining again is a new call
			b.mu.Unlock()
			b.end(c, "your connection to the call was lost")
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
	b.dropLocked(c)
	b.forgetChannelsLocked(c)
	state, started := c.state, c.started
	b.mu.Unlock()
	c.cancel()
	ctx := context.Background()
	// Beside the rest, which the user sees: LiveKit takes 5 s to answer about a phone that is leaving
	// just now, and a PBX may not answer a BYE. Waited for all the same, so that the next call's phone
	// isn't the one removed
	var hangups sync.WaitGroup
	defer hangups.Wait()
	if c.inbound {
		hangups.Go(func() { b.hangupLegs(ctx, c) })
	}
	hangups.Go(func() { _ = b.lk.Remove(ctx, LiveKitRoom(c.room), Identity(c.ghost, ghostDevice)) })
	if co, ok := b.pbx.(callOuts); ok && !c.inbound {
		go co.EndCallOut(c.id)
	}
	b.unpublish(c)
	b.metrics.finished(c.inbound, state, b.now().Sub(started))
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

// whyNot: why a call out wasn't answered, for the user and for the metrics. What the user can't make
// anything of is only in the log: it may have addresses and names of servers.
func whyNot(err error) (text, result string) {
	code := sipStatus(err)
	switch code {
	case 408, 480, 487:
		return "no answer.", resultNoAnswer
	case 486, 600:
		return "busy.", resultBusy
	case 603, 607, 608:
		return "they declined the call.", resultDeclined
	case 404, 410, 484, 604:
		return "number not found.", resultNotFound
	case 401, 402, 403, 407:
		return "not allowed by the office phone system.", resultRefused
	case 415, 488, 606:
		return "failed: the phone system and the bridge found no audio format they both know.", resultFailed
	case 0:
		if timedOut(err) {
			return "no answer.", resultNoAnswer
		}
		return "failed. Try again, or ask the administrator: the reason is in the bridge's log.", resultFailed
	}
	if code >= 500 && code < 600 {
		return fmt.Sprintf("failed: the phone system can't place it now (SIP status %d).", code), resultFailed
	}
	return fmt.Sprintf("failed (SIP status %d).", code), resultFailed
}

// sipStatus is the SIP status in LiveKit's answer, 0 if it has none.
func sipStatus(err error) int {
	if s := livekit.SIPStatusFrom(err); s != nil {
		return int(s.GetCode())
	}
	if m := sipStatusText.FindStringSubmatch(err.Error()); m != nil { // LiveKit before it sent them on their own
		code, _ := strconv.Atoi(m[1])
		return code
	}
	return 0
}

var sipStatusText = regexp.MustCompile(`\bsip status:? ([1-6][0-9]{2})\b`)

// timedOut: the phone rang for as long as the bridge lets it. LiveKit gives no SIP status then.
func timedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	const rang = "sip request timed out"
	var te twirp.Error // errors without a SIP status come as LiveKit's server sent them
	if errors.As(err, &te) {
		return te.Code() == twirp.DeadlineExceeded || te.Code() == twirp.Canceled && te.Msg() == rang
	}
	st, ok := grpcstatus.FromError(err)
	return ok && (st.Code() == codes.DeadlineExceeded || st.Code() == codes.Canceled && st.Message() == rang)
}
