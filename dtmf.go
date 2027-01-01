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
	errNoResponse  = errors.New("no response")
	errNoCall      = errors.New("the call is over")
	errNotAnswered = errors.New("the call isn't answered yet")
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

// DTMFSender sends DTMF into a call: a call in by the PBX's channel, a call out by its
// DialRequest.CallID.
type DTMFSender interface {
	SendDTMF(ctx context.Context, channel, callID, digits string) error
}

// lateDigits: digits typed this soon after a call were probably meant for it.
const lateDigits = time.Minute

// OnMessage: a text message in a room. In a phone room, from its user, during a call, a message
// of digits is sent to the PBX as DTMF; the ghost says so, or why it wasn't. It doesn't repeat the
// digits: they may be a PIN.
func (b *Bridge) OnMessage(ctx context.Context, room, sender, eventID, body string) {
	pr, ok := b.rooms.Get(room)
	if !ok || sender != pr.User {
		return
	}
	digits, ok := parseDTMF(body)
	if !ok {
		return
	}
	b.mu.Lock()
	c := b.calls[room]
	var channel, callID string
	up := c != nil && c.state == connected
	if up && c.inbound {
		channel = c.channel
	} else if up {
		callID = c.id
	}
	ended, known := b.ended[room]
	late := known && b.now().Sub(ended) < lateDigits
	b.mu.Unlock()
	ds, can := b.pbx.(DTMFSender)
	var err error
	switch {
	case c == nil && !late:
		return // an ordinary message: a number somebody wanted to write down
	case c == nil:
		err = errNoCall
	case !up:
		err = errNotAnswered
	case !can:
		err = errors.New("it isn't possible with this PBX connection")
	default:
		err = ds.SendDTMF(ctx, channel, callID, digits)
	}
	log := b.log.With().Str("room", room).Str("user", sender).Logger()
	n := len(strings.ReplaceAll(digits, ",", ""))
	var text string
	if err != nil {
		log.Warn().Err(err).Msg("DTMF not sent")
		text = fmt.Sprintf("Not sent: %v.", err)
	} else {
		log.Info().Int("digits", n).Msg("DTMF sent")
		if text = fmt.Sprintf("Sent %d tones.", n); n == 1 {
			text = "Sent 1 tone."
		}
	}
	if b.cfg.RedactDigits {
		if rerr := b.mx.Redact(ctx, pr.Ghost, room, eventID); rerr != nil {
			log.Warn().Err(rerr).Msg("deleting the digits failed")
			text += " I couldn't delete your message: if it's a PIN, delete it yourself."
		}
	}
	_ = b.mx.Notice(ctx, pr.Ghost, room, text)
}

// SendDTMF sends digits as SIP INFO in the PBX's dialog of a call: a call in by its channel (the
// PBX's leg), a call out by its ID.
func (p *sipPBX) SendDTMF(ctx context.Context, channel, callID, digits string) error {
	var m *media
	p.mu.Lock()
	if channel != "" {
		if leg := p.legs[channel]; leg != nil {
			m = leg.media
		}
	} else {
		for _, oc := range p.outs {
			if callID == "" || oc.callID != callID || oc.done {
				continue
			}
			if oc.media == nil {
				p.mu.Unlock()
				return errNotAnswered
			}
			m = oc.media
			break
		}
	}
	p.mu.Unlock()
	if m == nil {
		return errNoCall
	}
	// One digit at a time, each confirmed, as a phone would send them
	for _, r := range digits {
		if r == ',' {
			time.Sleep(dtmfPause)
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		res, _, tx, err := m.pbx.send(rctx, sip.INFO, fmt.Appendf(nil, "Signal=%c\r\nDuration=250\r\n", r), "application/dtmf-relay")
		cancel()
		if tx != nil {
			tx.Terminate()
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
