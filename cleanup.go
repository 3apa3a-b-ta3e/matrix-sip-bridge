package main

import (
	"context"
	"sync"
	"time"
)

// The audio doesn't pass through the bridge, so calls would go on without it, with nobody to end
// them: they are ended before the bridge stops (Shutdown), what an earlier run left behind is
// cleared when it starts (CleanUpLiveKit, CleanUpMemberships), and after a lost connection to
// Asterisk's events the calls are compared with the channels that are still there (SyncChannels).

// Shutdown ends all calls and starts no new ones. It returns when that's done, or when ctx ends.
func (b *Bridge) Shutdown(ctx context.Context) {
	b.mu.Lock()
	b.closing = true
	var calls []*call
	isRinging := map[*call]bool{}
	for _, c := range b.calls {
		calls = append(calls, c)
		isRinging[c] = c.state == ringing
	}
	b.mu.Unlock()
	if len(calls) > 0 {
		b.log.Info().Int("calls", len(calls)).Msg("stopping: ending the calls")
	}
	var wg sync.WaitGroup
	for _, c := range calls {
		wg.Go(func() {
			if isRinging[c] {
				b.missed(c, "the bridge is restarting")
			}
			b.end(c, "the bridge is restarting") // also if it was answered just now
		})
	}
	if p, ok := b.pbx.(interface{ HangUpAll(context.Context) }); ok {
		wg.Go(func() { p.HangUpAll(ctx) }) // whatever LiveKit's side doesn't end in time
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		b.log.Warn().Msg("stopping: some calls may not have ended properly")
	}
}

// CleanUpLiveKit removes phones an earlier run left in LiveKit's rooms, which hangs them up. It
// runs before the bridge takes events, so none of them belongs to a call of this run.
func (b *Bridge) CleanUpLiveKit(ctx context.Context) {
	active, err := b.lk.ActiveRooms(ctx)
	if err != nil {
		b.log.Warn().Err(err).Msg("can't look for calls left from an earlier run")
		return
	}
	for room, pr := range b.rooms.All() {
		name, identity := LiveKitRoom(room), Identity(pr.Ghost, ghostDevice)
		if !active[name] {
			continue
		}
		phone, _, err := b.lk.Present(ctx, name, identity)
		if err != nil || !phone {
			continue
		}
		err = b.lk.Remove(ctx, name, identity)
		b.log.Info().Err(err).Str("room", room).Msg("a call left from an earlier run: hung up")
	}
}

// CleanUpMemberships clears ghosts' call memberships an earlier run left in the phone rooms (the
// phone would look as if it were still in the call). Calls may start meanwhile: theirs are left alone.
func (b *Bridge) CleanUpMemberships(ctx context.Context) {
	for room, pr := range b.rooms.All() {
		if ctx.Err() != nil {
			return
		}
		b.cleanUpMembership(ctx, room, pr.Ghost)
	}
}

func (b *Bridge) cleanUpMembership(ctx context.Context, room, ghost string) {
	m := b.member(room)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.owner != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, membershipTimeout)
	defer cancel()
	in, err := b.mx.InCall(ctx, ghost, room)
	if err != nil {
		b.log.Warn().Err(err).Str("room", room).Msg("can't tell whether the ghost was left in a call")
		return
	}
	if !in {
		return
	}
	_, err = b.mx.SetMembership(ctx, ghost, room, map[string]any{})
	b.log.Info().Err(err).Str("room", room).Msg("the ghost was left in a call by an earlier run: cleared")
}

// channelLister lists the channels the PBX holds for the bridge (ARI).
type channelLister interface {
	Channels(ctx context.Context) (map[string]bool, error)
}

// strayAfter: a channel no call knows is hung up if it's still there after this long.
var strayAfter = 10 * time.Second

// SyncChannels runs once the connection to Asterisk's events is up (again). Hang-ups meanwhile were
// missed: calls whose channel is gone end now. Channels no call knows are left from an earlier
// run or connection, and are hung up; a new call's could look the same until its event has been
// read, so they get a little time.
func (b *Bridge) SyncChannels(ctx context.Context, l channelLister) {
	known := func() map[string]bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		m := map[string]bool{}
		for ch := range b.channels {
			m[ch] = true
		}
		return m
	}
	before := known() // before asking: a channel that arrives in between isn't one that's gone
	there, err := l.Channels(ctx)
	if err != nil {
		b.log.Warn().Err(err).Msg("can't list the PBX's channels: calls that ended meanwhile may look up")
		return
	}
	for ch := range before {
		if !there[ch] {
			b.log.Info().Str("channel", ch).Msg("the channel is gone since the connection was lost")
			b.channelGone(ch)
		}
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(strayAfter):
	}
	still, err := l.Channels(ctx)
	if err != nil {
		return
	}
	now := known()
	for ch := range still {
		if there[ch] && !before[ch] && !now[ch] {
			b.log.Warn().Str("channel", ch).Msg("a channel no call knows (left from an earlier run): hung up")
			_ = b.pbx.Hangup(ctx, ch)
		}
	}
}
