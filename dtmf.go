package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/emiago/sipgo/sip"
)

// DTMF (docs/REGISTRATION.md, "DTMF"): Element has no keypad in calls, so digits typed in the
// phone room during a call (a message of only 0-9 * # A-D, spaces, and commas for a pause) go to
// the PBX as SIP INFO (application/dtmf-relay) in the call's dialog; Asterisk takes them on any
// PJSIP endpoint and passes them on as DTMF (menus, voicemail PINs). The audio itself never
// passes the bridge, so RFC 4733 telephone-events can't be sent from here.

// maxDTMF is the most digits one message may carry.
const maxDTMF = 32

var (
	// errNoResponse: sipgo ended a transaction with neither a response nor an error
	errNoResponse = errors.New("no response")
	errNoCall     = errors.New("no call is up in this room")
	errNotAnswerd = errors.New("the call isn't answered yet")
)

// dtmfGap is the pause after each digit; a comma pauses dtmfPause.
var (
	dtmfGap   = 150 * time.Millisecond
	dtmfPause = 500 * time.Millisecond
)

// parseDTMF reads a message as digits: only 0-9 * # A-D (any case), spaces and commas, at least
// one digit, at most maxDTMF. ok false: an ordinary message.
func parseDTMF(body string) (digits string, ok bool) {
	var b strings.Builder
	n := 0
	for _, r := range strings.TrimSpace(body) {
		switch {
		case r >= '0' && r <= '9', r == '*', r == '#', r >= 'A' && r <= 'D':
			b.WriteRune(r)
			n++
		case r >= 'a' && r <= 'd':
			b.WriteRune(r - 'a' + 'A')
			n++
		case r == ',':
			b.WriteRune(r)
		case r == ' ' || r == '\t':
		default:
			return "", false
		}
	}
	if n == 0 || n > maxDTMF {
		return "", false
	}
	return b.String(), true
}

// DTMFSender sends DTMF into a call: a call in by the PBX's channel, a call out by the user.
type DTMFSender interface {
	SendDTMF(ctx context.Context, user, channel, digits string) error
}

// OnMessage: a text message in a room. In a phone room, from its user, during a call, a message
// of digits is sent to the PBX as DTMF; the ghost says what went, or why it didn't.
func (b *Bridge) OnMessage(ctx context.Context, room, sender, body string) {
	pr, ok := b.rooms.Get(room)
	if !ok || sender != pr.User {
		return
	}
	digits, ok := parseDTMF(body)
	if !ok {
		return
	}
	ds, ok := b.pbx.(DTMFSender)
	if !ok {
		_ = b.mx.Notice(ctx, pr.Ghost, room, "Sending digits isn't possible with this PBX connection.")
		return
	}
	b.mu.Lock()
	c := b.calls[room]
	var channel string
	up := c != nil && c.state == connected
	if up && c.inbound {
		channel = c.channel
	}
	b.mu.Unlock()
	log := b.log.With().Str("room", room).Str("user", sender).Logger()
	if !up {
		_ = b.mx.Notice(ctx, pr.Ghost, room, fmt.Sprintf("Not sent (%s): %s", errNoCall, digits))
		return
	}
	if err := ds.SendDTMF(ctx, pr.User, channel, digits); err != nil {
		log.Warn().Err(err).Msg("DTMF not sent")
		_ = b.mx.Notice(ctx, pr.Ghost, room, fmt.Sprintf("Not sent (%v): %s", err, digits))
		return
	}
	log.Info().Int("digits", len(strings.ReplaceAll(digits, ",", ""))).Msg("DTMF sent")
	_ = b.mx.Notice(ctx, pr.Ghost, room, "Sent: "+digits)
}

// SendDTMF sends digits as SIP INFO in the PBX's dialog of the user's call: a call in by its
// channel (the PBX's leg), a call out by the user (the one whose PBX leg is answered).
func (p *sipPBX) SendDTMF(ctx context.Context, user, channel, digits string) error {
	var do func(ctx context.Context, req *sip.Request) (*sip.Response, error)
	var target sip.Uri
	var transport string
	p.mu.Lock()
	if channel != "" {
		leg := p.legs[channel]
		if leg != nil && leg.answered {
			do, transport = leg.d.Do, leg.d.InviteRequest.Transport()
			if c := leg.d.InviteRequest.Contact(); c != nil {
				target = c.Address
			}
		}
	} else {
		for _, oc := range p.outs {
			if oc.user != user || oc.done {
				continue
			}
			if oc.pbx == nil {
				p.mu.Unlock()
				return errNotAnswerd
			}
			do, transport = oc.pbx.Do, oc.pbx.InviteRequest.Transport()
			if c := oc.pbx.InviteResponse.Contact(); c != nil {
				target = c.Address
			}
			break
		}
	}
	p.mu.Unlock()
	if do == nil || target.Host == "" {
		return errNoCall
	}
	// One digit at a time, each confirmed, as a phone would send them
	for _, r := range digits {
		if r == ',' {
			time.Sleep(dtmfPause)
			continue
		}
		req := sip.NewRequest(sip.INFO, *target.Clone())
		req.SetTransport(transport)
		req.AppendHeader(sip.NewHeader("Content-Type", "application/dtmf-relay"))
		req.SetBody([]byte(fmt.Sprintf("Signal=%c\r\nDuration=250\r\n", r)))
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		res, err := do(rctx, req)
		cancel()
		if err == nil && res == nil {
			err = errNoResponse
		}
		if err != nil {
			return fmt.Errorf("the PBX didn't answer: %w", err)
		}
		if !res.IsSuccess() {
			return fmt.Errorf("the PBX refused it: %d %s", res.StatusCode, res.Reason)
		}
		time.Sleep(dtmfGap)
	}
	return nil
}
