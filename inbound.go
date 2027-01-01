package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Calls in (docs/DESIGN.md, "Calls in"): FreePBX holds a call for a user's extension in
// Stasis(sip-bridge, in, <ext>), sending ringback. The bridge rings the user in the phone room of
// the caller's number (the ghost publishes its membership, then a ring notification). When the user
// joins the call, LiveKit dials PickupPrefix+<n> as the ghost; FreePBX's from-livekit sends that to
// Stasis(sip-bridge, pickup, <n>), and the bridge puts the two channels in one Asterisk bridge.
// Declined, unanswered, or the caller gave up: the call goes back to FreePBX's dialplan (after
// Stasis(): the missed-call handling) and the room gets "Missed call".

// PBX is what the bridge asks of the PBX's side of a call in: Asterisk's ARI (ari.go), or the
// bridge's own SIP user agent in registration mode (sippbx.go). Channels are the PBX's call legs:
// the caller's, and LiveKit's pickup leg. Both report legs through OnARI: StasisStart with
// args [in, <extension>] or [pickup, <id>], and StasisEnd when a leg is gone.
type PBX interface {
	Ring(ctx context.Context, ch string) error
	Answer(ctx context.Context, ch string) error
	Hangup(ctx context.Context, ch string) error
	Continue(ctx context.Context, ch string) error
	Bridge(ctx context.Context, channels ...string) (string, error)
	DestroyBridge(ctx context.Context, id string) error
}

// pickupRing is how long LiveKit's leg to the pickup number may take (FreePBX answers at once).
const pickupRing = 20 * time.Second

// anonymousGhost stands for callers without a usable number.
const anonymousGhost = "sip_anonymous"

// OnARI handles one event of the Stasis application. It doesn't block.
func (b *Bridge) OnARI(ev ARIEvent) {
	ch := ev.Channel.ID
	switch ev.Type {
	case "StasisStart":
		switch {
		case len(ev.Args) == 2 && ev.Args[0] == "in":
			// Known from here on, before anything slow: a hang-up during the setup is then noticed
			c := &call{id: newCallID(), state: ringing, inbound: true, channel: ch, cancel: func() {}}
			b.mu.Lock()
			b.channels[ch] = c
			b.mu.Unlock()
			go b.incoming(c, ev.Args[1], ev.Channel.Caller.Number, ev.Channel.Caller.Name)
		case len(ev.Args) == 2 && ev.Args[0] == "pickup":
			go b.pickup(ch, ev.Args[1])
		default:
			b.log.Warn().Strs("args", ev.Args).Str("channel", ev.Channel.Name).Msg("Stasis call with unknown arguments: back to the dialplan")
			go func() { _ = b.pbx.Continue(context.Background(), ch) }()
		}
	case "StasisEnd":
		go b.channelGone(ch)
	}
}

// incoming: a call in for ext, an extension (ARI mode) or the Matrix user itself (registration
// mode, where accounts belong to users). c holds only its channel yet.
func (b *Bridge) incoming(c *call, ext, number, name string) {
	ctx, ch := context.Background(), c.channel
	back := func() { // to the dialplan, unless the caller is gone
		b.mu.Lock()
		gone := c.gone
		b.forgetChannelsLocked(c)
		b.mu.Unlock()
		if !gone {
			_ = b.pbx.Continue(ctx, ch)
		}
	}
	log := b.log.With().Str("channel", ch).Str("ext", ext).Str("from", number).Logger()
	user, ok := ext, strings.HasPrefix(ext, "@")
	if !ok {
		user, ok = b.cfg.UserByExtension(ext)
	}
	if !ok {
		log.Warn().Msg("call in for an extension no Matrix user has: back to the dialplan")
		back()
		return
	}
	if err := b.pbx.Ring(ctx, ch); err != nil {
		log.Warn().Err(err).Msg("sending ringback failed")
	}
	dial, lp := number, anonymousGhost
	if l, err := GhostLocalpart(b.cfg.number(number)); err == nil {
		lp = l
		dial, _ = DialString(lp) // as the ghost is named for calls out (no '+')
	} else {
		dial = "an unknown number"
	}
	ghost := "@" + lp + ":" + b.cfg.Homeserver.Domain
	who := dial
	if name != "" && name != number && lp != anonymousGhost {
		who = name + " (" + dial + ")"
	}
	room, is, err := b.phoneRoom(ctx, ghost, user, displayName(lp, dial))
	if err != nil {
		log.Err(err).Msg("no phone room for the call: back to the dialplan")
		back()
		return
	}
	if is != thereAlready {
		accept := "Accept this invitation to answer calls from this number in Element. "
		if is == joinedTo {
			accept = ""
		}
		_ = b.mx.Notice(ctx, ghost, room, fmt.Sprintf("Calls with %s happen here (not end-to-end encrypted). %sDuring a call, type digits here (e.g. 1234#) to send them as tones.", dial, accept))
	}
	log = log.With().Str("room", room).Str("user", user).Logger()

	ring := time.Duration(b.cfg.LiveKit.RingSeconds) * time.Second
	b.mu.Lock()
	why := ""
	switch {
	case c.gone:
		why = "they hung up"
	case b.closing:
		why = "the bridge is restarting"
	case b.calls[room] != nil:
		why = "you were in a call"
	}
	if why != "" {
		b.mu.Unlock()
		log.Info().Str("why", why).Msg("not ringing: back to the dialplan")
		b.metrics.ended(in, resultOfMissed(why))
		back()
		_ = b.mx.Tell(ctx, ghost, room, user, fmt.Sprintf("Missed call from %s (%s).", who, why))
		return
	}
	c.room, c.ghost, c.user, c.dial, c.placed = room, ghost, user, who, b.now()
	timer := time.AfterFunc(ring, func() { b.missed(c, "no answer") })
	c.cancel = func() { timer.Stop() }
	b.calls[room] = c
	b.mu.Unlock()

	member, ok, err := b.publish(c)
	if err != nil {
		log.Err(err).Msg("publishing the ghost's membership failed")
		b.missed(c, "the bridge couldn't ring you")
		return
	}
	if !ok || !b.current(c) { // it ended meanwhile (and took the membership down)
		return
	}
	notif, err := b.mx.Notify(ctx, ghost, room, user, member, ring)
	if err != nil {
		log.Err(err).Msg("sending the ring failed")
		b.missed(c, "the bridge couldn't ring you")
		return
	}
	b.mu.Lock()
	c.notification = notif
	b.mu.Unlock()
	log.Info().Msg("ringing")
}

func displayName(localpart, dial string) string {
	if localpart == anonymousGhost {
		return "Unknown number (phone)"
	}
	return dial + " (phone)"
}

// declined: why a call in was missed if the user didn't want it.
const declined = "declined"

// OnDecline: the user declined a ringing call (Element's Decline on the ring notification).
func (b *Bridge) OnDecline(room, sender, notification string) {
	b.mu.Lock()
	c := b.calls[room]
	ok := c != nil && c.inbound && c.state == ringing && sender == c.user && notification == c.notification
	b.mu.Unlock()
	if ok {
		b.missed(c, declined)
	}
}

// missed ends a call in that nobody answered: the caller goes back to FreePBX's dialplan.
func (b *Bridge) missed(c *call, why string) {
	b.mu.Lock()
	if b.calls[c.room] != c || c.state != ringing {
		b.mu.Unlock()
		return
	}
	b.dropLocked(c)
	b.forgetChannelsLocked(c)
	b.mu.Unlock()
	c.cancel()
	ctx := context.Background()
	if why != "they hung up" {
		if err := b.pbx.Continue(ctx, c.channel); err != nil {
			b.log.Warn().Err(err).Str("channel", c.channel).Msg("handing the call back failed; hanging up")
			_ = b.pbx.Hangup(ctx, c.channel)
		}
	}
	b.unpublish(c)
	text := fmt.Sprintf("Missed call from %s (%s).", c.dial, why)
	if why == declined { // no news to the user
		_ = b.mx.Notice(ctx, c.ghost, c.room, text)
	} else {
		_ = b.mx.Tell(ctx, c.ghost, c.room, c.user, text)
	}
	b.log.Info().Str("room", c.room).Str("why", why).Msg("call in missed")
	b.metrics.ended(in, resultOfMissed(why))
}

// answer: the user joined the ringing call. LiveKit dials the pickup number as the ghost.
func (b *Bridge) answer(c *call) {
	b.mu.Lock()
	if b.calls[c.room] != c || c.state != ringing {
		b.mu.Unlock()
		return
	}
	c.state = answering
	b.nextPickup = (b.nextPickup + 1) % 1000000
	c.pickupID = fmt.Sprintf("%06d", b.nextPickup)
	b.pickups[c.pickupID] = c
	b.mu.Unlock()
	c.cancel() // the ring timeout
	b.log.Info().Str("room", c.room).Str("pickup", c.pickupID).Msg("answered: connecting")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), pickupRing+10*time.Second)
		defer cancel()
		err := b.place(ctx, DialRequest{Room: LiveKitRoom(c.room), Identity: Identity(c.ghost, ghostDevice),
			Name: c.dial, To: b.cfg.PickupPrefix() + c.pickupID, Ring: pickupRing, Pickup: true, CallID: c.id})
		if err != nil {
			b.log.Err(err).Str("room", c.room).Msg("LiveKit's leg to the pickup number failed")
			b.end(c, "the bridge couldn't connect it")
		}
	}()
}

// pickup: LiveKit's leg for an answered call arrived. Both channels are answered and bridged.
func (b *Bridge) pickup(ch, id string) {
	ctx := context.Background()
	b.mu.Lock()
	c := b.pickups[id]
	delete(b.pickups, id)
	if c == nil || b.calls[c.room] != c || c.state != answering {
		b.mu.Unlock()
		b.log.Warn().Str("pickup", id).Msg("pickup for no call being answered: hanging up")
		_ = b.pbx.Hangup(ctx, ch)
		return
	}
	c.pickupCh = ch
	b.channels[ch] = c
	b.mu.Unlock()
	for _, leg := range []string{c.channel, ch} {
		if err := b.pbx.Answer(ctx, leg); err != nil {
			b.log.Err(err).Str("channel", leg).Msg("answering failed")
			b.end(c, "the bridge couldn't connect it")
			return
		}
	}
	br, err := b.pbx.Bridge(ctx, c.channel, ch)
	b.mu.Lock()
	c.bridge = br
	up := err == nil && b.calls[c.room] == c
	if up {
		c.state, c.started = connected, b.now()
	}
	b.mu.Unlock()
	if err != nil {
		b.log.Err(err).Str("room", c.room).Msg("bridging failed")
		b.end(c, "the bridge couldn't connect it")
		return
	}
	if !up { // ended meanwhile: the bridge it didn't know of yet goes too
		_ = b.pbx.DestroyBridge(ctx, br)
		return
	}
	b.log.Info().Str("room", c.room).Str("from", c.dial).Msg("connected")
	b.metrics.answered(in, b.now().Sub(c.placed))
	go b.watch(c)
}

// channelGone: a channel left Stasis (hung up, or handed back). For the caller's channel or
// LiveKit's leg of a call in, the call ends.
func (b *Bridge) channelGone(ch string) {
	b.mu.Lock()
	c := b.channels[ch]
	if c == nil {
		b.mu.Unlock()
		return
	}
	if c.room == "" { // still being set up: incoming finds out before it rings
		c.gone = true
		delete(b.channels, ch)
		b.mu.Unlock()
		return
	}
	state := c.state
	if ch == c.channel {
		c.channel = "" // gone: nothing to hang up
	} else {
		c.pickupCh = ""
	}
	b.mu.Unlock()
	if state == ringing {
		b.missed(c, "they hung up")
		return
	}
	b.end(c, "they hung up")
}

func (b *Bridge) forgetChannelsLocked(c *call) {
	for ch, cc := range b.channels {
		if cc == c {
			delete(b.channels, ch)
		}
	}
	if c.pickupID != "" {
		delete(b.pickups, c.pickupID)
	}
}

// hangupLegs hangs up what's left of a call in on Asterisk's side.
func (b *Bridge) hangupLegs(ctx context.Context, c *call) {
	b.mu.Lock()
	legs, br := []string{c.channel, c.pickupCh}, c.bridge
	b.mu.Unlock()
	for _, leg := range legs {
		if leg != "" {
			_ = b.pbx.Hangup(ctx, leg)
		}
	}
	if br != "" {
		_ = b.pbx.DestroyBridge(ctx, br)
	}
}
