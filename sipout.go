package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

// Calls out in registration mode (docs/REGISTRATION.md, "Calls out"): livekit-sip's trunk points at
// the bridge, so LiveKit's INVITE for a number arrives here, with the one-time name the bridge gave
// the call when it asked LiveKit for it (X-Matrix-Call; anything else is refused). The bridge
// places the same call on the PBX from that user's account, answering the PBX's digest challenge,
// with livekit-sip's offer (its SRTP keys as optional over TLS, left out otherwise: offerToPBX); ringing, the answer (the PBX's SDP as is) and failures go back to
// livekit-sip, and hang-ups and cancels are passed on. The audio flows between the two directly.
//
// Early media: a 183 with SDP (ringback, announcements: "the number is busy") answers livekit-sip's
// leg at once with that SDP, since livekit-sip plays nothing it gets before a 200; the PBX's leg
// stays unanswered until its own final response. A failure then hangs livekit-sip's leg up, and a
// hang-up from Element cancels the PBX's INVITE. If the PBX's 200 has its audio elsewhere than its
// 183, livekit-sip hears of it with a re-INVITE (reinvite.go).
//
// SRTP required: a PBX that only takes RTP/SAVP refuses the optional offer (RTP/AVP with keys)
// with 488; the bridge then places the call again with livekit-sip's offer as is (RTP/SAVP).

type outCall struct {
	callID string                     // DialRequest.CallID
	lk     *sipgo.DialogServerSession // livekit-sip's leg (the bridge answered it)
	user   string                     // the Matrix user it's for (DTMF finds it by this)
	pbx    *sipgo.DialogClientSession // the PBX's leg, once it answered (nil before)
	media  *media                     // both legs, for requests within them (nil before)
	// pbxCallID: the PBX's leg's Call-ID, before it answered too
	pbxCallID string
	done      bool
	dropped   bool          // hung up by the bridge itself: livekit-sip may still need an answer
	ended     chan struct{} // closed once both legs are over
	once      sync.Once
	// early: livekit-sip's leg was answered with the PBX's early media; cancel cancels the PBX's
	// INVITE while it hasn't answered
	early  bool
	cancel func()
	// lkBye: livekit-sip sent BYE on its leg. sipgo reads each request in its own goroutine, so
	// a hang-up right after the answer can be read before its ACK; then the 200 looks unACKed
	// (RespondSDP fails) although livekit-sip simply hung up. Set before ReadBye ends the dialog.
	lkBye bool
}

// Expect lets livekit-sip place the call the bridge is about to ask LiveKit for (callOuts).
func (p *sipPBX) Expect(r DialRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expected[r.CallID] = r
}

// Forget: LiveKit has answered; no INVITE is expected for the call any more.
func (p *sipPBX) Forget(callID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.expected, callID)
}

// takeExpected is the call an INVITE from livekit-sip is for: the bridge asked for it, with this
// name and to this number, and no INVITE for it came yet.
func (p *sipPBX) takeExpected(req *sip.Request) (DialRequest, bool) {
	h := req.GetHeader(callIDHeader)
	if h == nil {
		return DialRequest{}, false
	}
	callID := strings.TrimSpace(h.Value())
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.expected[callID]
	if !ok || r.To != req.Recipient.User {
		return DialRequest{}, false
	}
	delete(p.expected, callID)
	return r, true
}

func (p *sipPBX) dialogsFor(a *sipAccount) *sipgo.DialogClientCache {
	if a.transport == "udp" && p.dcUDP != nil {
		return p.dcUDP // from the listening socket: the path the PBX knows for this account
	}
	return p.dcTCP
}

// callOut handles livekit-sip's INVITE for a call out; it returns once livekit-sip's leg has its
// final response (and, if answered, the ACK).
func (p *sipPBX) callOut(req *sip.Request, tx sip.ServerTransaction, r DialRequest) {
	accounts := p.accountsOf(r.User)
	if len(accounts) == 0 {
		p.log.Warn().Str("for", r.User).Msg("call out for someone without a registered account: refused")
		_ = tx.Respond(sip.NewResponseFromRequest(req, 403, "No account for this user", nil))
		return
	}
	a := accounts[0]
	d, err := p.dua.ReadInvite(req, tx)
	if err != nil {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 400, err.Error(), nil))
		return
	}
	number := req.Recipient.User
	log := p.log.With().Str("account", a.name()).Str("to", number).Logger()
	_ = d.Respond(100, "Trying", nil)

	// livekit-sip cancelling (the user left before the answer, or its ringing timeout) cancels
	// the PBX's leg: WaitAnswer sends CANCEL when ctx ends
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tx.OnCancel(func(*sip.Request) { cancel() })
	oc := &outCall{callID: r.CallID, lk: d, user: r.User, cancel: cancel, ended: make(chan struct{})}
	p.mu.Lock()
	p.calling[oc] = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		up := oc.pbx != nil
		p.mu.Unlock()
		if !up { // otherwise endOut does it
			p.over(oc)
		}
	}()
	notTaken := func() { // the bridge itself hung up: nobody cancelled livekit-sip's INVITE
		p.mu.Lock()
		dropped := oc.dropped && !oc.early
		p.mu.Unlock()
		if dropped {
			_ = d.Respond(480, "Temporarily Unavailable", nil)
		}
	}

	tls := a.transport == "tls"
	optional := offerToPBX(req.Body(), tls)
	var earlySDP []byte
	earlyDone := make(chan error, 1) // livekit-sip's ACK of the early answer
	ringing := false
	opts := sipgo.AnswerOptions{OnResponse: func(r *sip.Response) error {
		if r.StatusCode == 183 && len(r.Body()) > 0 && !oc.early && ctx.Err() == nil {
			if _, err := parseOffer(r.Body()); err == nil {
				earlySDP = r.Body()
				p.mu.Lock()
				oc.early = true
				p.outs[d.ID] = oc // livekit-sip's BYE now cancels the PBX's leg (endOut)
				p.mu.Unlock()
				log.Info().Bool("srtp", joinedSRTP(earlySDP)).Msg("call out: early media from the PBX, answered livekit-sip's leg with it")
				go func() { earlyDone <- d.RespondSDP(earlySDP) }() // returns once ACKed
				return nil
			}
		}
		if (r.StatusCode == 180 || r.StatusCode == 183) && !ringing && !oc.early {
			ringing = true
			_ = d.Respond(180, "Ringing", nil)
		}
		return nil
	}}

	offered := optional
	sess, err := p.invitePBX(ctx, a, oc, number, optional, opts)
	// A PBX requiring SRTP refused the optional offer: livekit-sip's own (RTP/SAVP) once more
	if res := dialogResponse(err); res != nil && res.StatusCode == 488 && tls && ctx.Err() == nil && !oc.early &&
		joinedSRTP(req.Body()) && strings.Contains(string(req.Body()), "RTP/SAVP") {
		log.Info().Msg("call out: 488 to optional SRTP, trying again with RTP/SAVP")
		offered = req.Body()
		sess, err = p.invitePBX(ctx, a, oc, number, offered, opts)
	}
	if sess == nil && err != nil && dialogResponse(err) == nil && ctx.Err() == nil {
		log.Warn().Err(err).Msg("call out: INVITE to the PBX failed")
		if oc.early {
			p.hangUpEarly(oc, earlyDone)
		} else {
			_ = d.Respond(503, "Service Unavailable", nil)
		}
		return
	}
	if err != nil {
		if ctx.Err() != nil { // cancelled by livekit-sip (or its BYE after early media)
			log.Info().AnErr("cancel", err).Msg("call out cancelled")
			notTaken()
			return
		}
		code, reason := 480, "Temporarily Unavailable"
		if res := dialogResponse(err); res != nil {
			code, reason = res.StatusCode, res.Reason
			if code == 401 || code == 407 { // challenged again: our credentials were refused
				code, reason = 403, "Forbidden"
			}
		}
		log.Info().Int("status", code).Str("reason", reason).Bool("early_media", oc.early).Msg("call out not answered")
		if oc.early { // livekit-sip's leg was answered already: hung up instead
			p.hangUpEarly(oc, earlyDone)
			return
		}
		_ = d.Respond(code, reason, nil)
		return
	}
	if err := sess.Ack(ctx); err != nil {
		log.Warn().Err(err).Msg("call out: ACK to the PBX failed")
	}
	answer := sess.InviteResponse.Body()
	if len(answer) == 0 && oc.early { // the 183's SDP was the answer already
		answer = earlySDP
	}
	toLK := answer
	if oc.early {
		toLK = earlySDP
	}
	pbx := p.clientSide("PBX", sess, a, offered, answer)
	p.mu.Lock()
	gone := oc.done // livekit-sip hung up while the PBX answered
	if !gone {
		oc.pbx = sess
		oc.media = newMedia(pbx, p.serverSide("livekit-sip", d, nil, toLK, req.Body()), answer, log, func() { p.endOut(oc, byBridge) })
		p.outs[d.ID] = oc
		p.outs[sess.ID] = oc
	}
	p.mu.Unlock()
	if gone {
		bctx, bcancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer bcancel()
		_ = pbx.bye(bctx)
		log.Info().Msg("call out answered after livekit-sip hung up: hung up")
		notTaken()
		return
	}
	log.Info().Bool("srtp", joinedSRTP(answer)).Bool("early_media", oc.early).Msg("call out answered")
	if oc.early {
		if err := <-earlyDone; err != nil {
			p.lkNotAnswered(oc, err, log)
			return
		}
		if !sameMedia(earlySDP, answer) {
			p.moveFromEarly(oc, earlySDP, answer, log)
		}
		return
	}
	if err := d.RespondSDP(answer); err != nil { // returns once ACKed
		p.lkNotAnswered(oc, err, log)
	}
}

// moveFromEarly: the PBX's answer has its audio elsewhere than its early media. livekit-sip follows
// a new address, not a new codec or key.
func (p *sipPBX) moveFromEarly(oc *outCall, early, answer []byte, log zerolog.Logger) {
	m := p.outMedia(oc)
	if m == nil || !m.begin() {
		return
	}
	defer m.done()
	e, errE := parseOffer(early)
	a, errA := parseOffer(answer)
	err := errors.Join(errE, errA)
	if err == nil {
		if e.codec(m.codec) == nil || (len(e.crypto) > 0) != (len(a.crypto) > 0) || (m.suite != "" && e.key(m.suite).inline() != a.key(m.suite).inline()) {
			err = errors.New("another codec or SRTP key")
		} else {
			err = m.move(m.lk, e, a)
		}
	}
	if err != nil {
		log.Warn().Err(err).Msg("call out: the PBX's answer has other media than its early media, and livekit-sip couldn't be told: there may be no sound")
	}
}

// lkNotAnswered: livekit-sip's leg didn't ACK its answer.
func (p *sipPBX) lkNotAnswered(oc *outCall, err error, log zerolog.Logger) {
	p.mu.Lock()
	hungUp := oc.lkBye
	p.mu.Unlock()
	if hungUp { // its BYE came before (or raced) its ACK: outByeOrAck passes it to the PBX
		return
	}
	// livekit-sip's leg never took the answer: both legs are hung up, the PBX's above all
	// (it answered and was ACKed; left alone, the call would stay up there)
	log.Warn().Err(err).Msg("call out: livekit-sip's leg didn't take the answer; hanging up")
	p.endOut(oc, byBridge)
}

// hangUpEarly: the PBX's leg failed after its early media answered livekit-sip's leg, which is
// hung up (once its ACK came, or didn't).
func (p *sipPBX) hangUpEarly(oc *outCall, earlyDone <-chan error) {
	<-earlyDone
	p.endOut(oc, byPBX)
}

// invitePBX places the call on the PBX from the account and waits for the final response,
// answering the PBX's digest challenge (a login keeps HA1, not the password) with the same
// INVITE again, the next CSeq and the answer. A nil session: the INVITE couldn't be sent.
func (p *sipPBX) invitePBX(ctx context.Context, a *sipAccount, oc *outCall, number string, body []byte, opts sipgo.AnswerOptions) (*sipgo.DialogClientSession, error) {
	to := sip.Uri{Scheme: "sip", User: number, Host: a.host, Port: a.port}
	if a.transport != "udp" {
		to.UriParams = sip.NewParams()
		to.UriParams.Add("transport", a.transport)
	}
	from := &sip.FromHeader{Address: sip.Uri{Scheme: "sip", User: a.username, Host: a.host}, Params: sip.NewParams()}
	from.Params.Add("tag", sip.GenerateTagN(16))
	invite := sip.NewRequest(sip.INVITE, to)
	invite.SetBody(body)
	invite.SetTransport(strings.ToUpper(a.transport))
	invite.SetDestination(a.destination()) // a login's checked address (see refreshServerIPs)
	callID := sip.CallIDHeader(uuid.NewString())
	p.mu.Lock()
	oc.pbxCallID = callID.Value()
	p.mu.Unlock()
	invite.AppendHeader(&callID)
	invite.AppendHeader(from)
	invite.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	sess, err := p.dialogsFor(a).WriteInvite(ctx, invite)
	if err != nil {
		return nil, err
	}
	err = sess.WaitAnswer(ctx, opts)
	if res := dialogResponse(err); res != nil && (res.StatusCode == 401 || res.StatusCode == 407) && ctx.Err() == nil {
		chalName, authName := authHeaders(res.StatusCode)
		a.mu.Lock()
		cred := a.cred
		a.mu.Unlock()
		var value string
		if chal := res.GetHeader(chalName); chal == nil {
			err = fmt.Errorf("%d without %s", res.StatusCode, chalName)
		} else if value, _, _, err = cred.authorize(chal.Value(), "INVITE", sess.InviteRequest.Recipient.Addr()); err == nil {
			again := sess.InviteRequest.Clone()
			again.RemoveHeader("Via")
			again.CSeq().SeqNo++
			again.AppendHeader(sip.NewHeader(authName, value))
			var s2 *sipgo.DialogClientSession
			if s2, err = p.dialogsFor(a).WriteInvite(ctx, again); err != nil {
				return nil, err
			}
			sess = s2
			err = sess.WaitAnswer(ctx, opts)
		}
	}
	return sess, err
}

// sameMedia: two SDPs with the same audio address, port and key (or both unparseable).
func sameMedia(x, y []byte) bool {
	a, errA := parseOffer(x)
	b, errB := parseOffer(y)
	if errA != nil || errB != nil {
		return errA != nil && errB != nil
	}
	key := func(m *sdpMedia) string {
		if len(m.crypto) > 0 {
			return m.crypto[0].params
		}
		return ""
	}
	return a.addr == b.addr && a.port == b.port && key(a) == key(b)
}

// dialogResponse: the final response behind WaitAnswer's error, if it was one.
func dialogResponse(err error) *sip.Response {
	var dp *sipgo.ErrDialogResponse
	if errors.As(err, &dp) && dp != nil {
		return dp.Res
	}
	var dv sipgo.ErrDialogResponse
	if errors.As(err, &dv) {
		return dv.Res
	}
	return nil
}

// hangUpBy says who ended a call out: the others are told.
type hangUpBy string

const (
	byLiveKit hangUpBy = "livekit-sip"
	byPBX     hangUpBy = "PBX"
	byBridge  hangUpBy = "bridge"
)

// endOut ends a call out.
func (p *sipPBX) endOut(oc *outCall, by hangUpBy) {
	p.mu.Lock()
	if oc.done {
		p.mu.Unlock()
		return
	}
	oc.done = true
	oc.dropped = by == byBridge
	delete(p.outs, oc.lk.ID)
	pbx, early, m := oc.pbx, oc.early, oc.media
	if pbx != nil {
		delete(p.outs, pbx.ID)
	}
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	if by != byPBX {
		if pbx != nil {
			wg.Go(func() {
				if err := m.pbx.bye(ctx); err != nil {
					p.log.Warn().Err(err).Msg("call out: hanging up on the PBX failed")
				}
			})
		} else { // the PBX hasn't answered: CANCEL
			oc.cancel()
		}
	}
	if by != byLiveKit && (pbx != nil || early) {
		wg.Go(func() { _ = oc.lk.Bye(ctx) })
	}
	wg.Wait()
	if pbx != nil {
		p.over(oc)
	}
	p.log.Info().Str("by", string(by)).Msg("call out ended")
}

// over: nothing is left of a call out.
func (p *sipPBX) over(oc *outCall) {
	p.mu.Lock()
	delete(p.calling, oc)
	p.mu.Unlock()
	oc.once.Do(func() { close(oc.ended) })
}

// hangUpAfter is how long LiveKit has to hang up a call that has ended, before the bridge does it
// itself: LiveKit or livekit-sip may be gone.
var hangUpAfter = 3 * time.Second

// EndCallOut hangs a call out up on the PBX unless LiveKit's own hang-up does it soon (callOuts).
func (p *sipPBX) EndCallOut(callID string) {
	p.mu.Lock()
	var oc *outCall
	for c := range p.calling {
		if c.callID == callID {
			oc = c
		}
	}
	p.mu.Unlock()
	if oc == nil {
		return
	}
	select {
	case <-oc.ended:
	case <-time.After(hangUpAfter):
		p.log.Warn().Msg("call out: LiveKit didn't hang up; the bridge does")
		p.endOut(oc, byBridge)
	}
}

// HangUpAll ends every call: it waits a little for the hang-ups under way, then hangs up the rest.
func (p *sipPBX) HangUpAll(ctx context.Context) {
	left := func() (outs []*outCall, legs []string) {
		p.mu.Lock()
		defer p.mu.Unlock()
		for oc := range p.calling {
			outs = append(outs, oc)
		}
		for id := range p.legs {
			legs = append(legs, id)
		}
		return outs, legs
	}
	wait := func(until <-chan time.Time) bool {
		for {
			if outs, legs := left(); len(outs)+len(legs) == 0 {
				return true
			}
			select {
			case <-ctx.Done():
				return false
			case <-until:
				return false
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	if wait(time.After(hangUpAfter)) {
		return
	}
	outs, legs := left()
	p.log.Warn().Int("calls", len(outs)+len(legs)).Msg("stopping: hanging up what LiveKit left")
	for _, oc := range outs {
		go p.endOut(oc, byBridge)
	}
	for _, id := range legs {
		go func() { _ = p.Hangup(ctx, id) }()
	}
	wait(nil)
}

// clientDialog is the PBX's leg of a call out that a request of the PBX's belongs to.
func (p *sipPBX) clientDialog(req *sip.Request) *sipgo.DialogClientSession {
	for _, dc := range []*sipgo.DialogClientCache{p.dcUDP, p.dcTCP} {
		if dc == nil {
			continue
		}
		if s, err := dc.MatchRequestDialog(req); err == nil {
			return s
		}
	}
	return nil
}

// outByeOrAck routes an in-dialog request of a call out: true if it belonged to one.
func (p *sipPBX) outByeOrAck(req *sip.Request, tx sip.ServerTransaction) bool {
	if id, err := sip.DialogIDFromRequestUAS(req); err == nil {
		p.mu.Lock()
		oc := p.outs[id]
		p.mu.Unlock()
		if oc != nil && oc.lk.ID == id { // livekit-sip's leg
			if req.IsAck() {
				_ = oc.lk.ReadAck(req, tx)
			} else {
				p.mu.Lock()
				oc.lkBye = true // before ReadBye ends the dialog, which callOut may be waiting on
				p.mu.Unlock()
				_ = oc.lk.ReadBye(req, tx)
				go p.endOut(oc, byLiveKit)
			}
			return true
		}
	}
	if req.IsAck() {
		return false
	}
	s := p.clientDialog(req)
	if s == nil {
		return false
	}
	p.mu.Lock()
	oc := p.outs[s.ID]
	p.mu.Unlock()
	_ = s.ReadBye(req, tx)
	if oc != nil {
		go p.endOut(oc, byPBX)
	}
	return true
}
