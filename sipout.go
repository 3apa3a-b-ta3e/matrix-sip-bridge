package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/rs/zerolog"
)

// Calls out in registration mode (docs/REGISTRATION.md, "Calls out"): livekit-sip's trunk points at
// the bridge, so LiveKit's INVITE for a number (with X-Matrix-Extension) arrives here. The bridge
// places the same call on the PBX from that user's account, answering the PBX's digest challenge,
// with livekit-sip's offer (its SRTP keys as optional over TLS, left out otherwise: offerToPBX); ringing, the answer (the PBX's SDP as is) and failures go back to
// livekit-sip, and hang-ups and cancels are passed on. The audio flows between the two directly.
//
// Early media: a 183 with SDP (ringback, announcements: "the number is busy") answers livekit-sip's
// leg at once with that SDP, since livekit-sip plays nothing it gets before a 200; the PBX's leg
// stays unanswered until its own final response. A failure then hangs livekit-sip's leg up, and a
// hang-up from Element cancels the PBX's INVITE. The PBX's 200 is expected to keep the media of
// its 183 (as a B2BUA like Asterisk does); if it doesn't, the bridge logs it (livekit-sip keeps
// the early SDP: re-INVITEs aren't sent yet).
//
// SRTP required: a PBX that only takes RTP/SAVP refuses the optional offer (RTP/AVP with keys)
// with 488; the bridge then places the call again with livekit-sip's offer as is (RTP/SAVP).

type outCall struct {
	lk   *sipgo.DialogServerSession // livekit-sip's leg (the bridge answered it)
	user string                     // the Matrix user it's for (DTMF finds it by this)
	pbx  *sipgo.DialogClientSession // the PBX's leg, once it answered (nil before)
	done bool
	// early: livekit-sip's leg was answered with the PBX's early media; cancel cancels the PBX's
	// INVITE while it hasn't answered
	early  bool
	cancel func()
	// lkBye: livekit-sip sent BYE on its leg. sipgo reads each request in its own goroutine, so
	// a hang-up right after the answer can be read before its ACK; then the 200 looks unACKed
	// (RespondSDP fails) although livekit-sip simply hung up. Set before ReadBye ends the dialog.
	lkBye bool
}

// accountForCall: the account a call out goes from. X-Matrix-User names the Matrix user (sent by
// the bridge itself, through LiveKit); X-Matrix-Extension, from older releases, a configured
// user's extension.
func (p *sipPBX) accountForCall(req *sip.Request) (*sipAccount, string) {
	if h := req.GetHeader("X-Matrix-User"); h != nil {
		user := strings.TrimSpace(h.Value())
		if as := p.accountsOf(user); len(as) > 0 {
			return as[0], user
		}
		return nil, user
	}
	if h := req.GetHeader("X-Matrix-Extension"); h != nil {
		ext := strings.TrimSpace(h.Value())
		if user, ok := p.cfg.UserByExtension(ext); ok {
			if as := p.accountsOf(user); len(as) > 0 {
				return as[0], user
			}
		}
		return nil, "extension " + ext
	}
	return nil, ""
}

// isCallOut: livekit-sip's INVITE for a number (not a pickup).
func isCallOut(req *sip.Request) bool {
	return req.GetHeader("X-Matrix-User") != nil || req.GetHeader("X-Matrix-Extension") != nil
}

func (p *sipPBX) dialogsFor(a *sipAccount) *sipgo.DialogClientCache {
	if a.transport == "udp" && p.dcUDP != nil {
		return p.dcUDP // from the listening socket: the path the PBX knows for this account
	}
	return p.dcTCP
}

// callOut handles livekit-sip's INVITE for a call out; it returns once livekit-sip's leg has its
// final response (and, if answered, the ACK).
func (p *sipPBX) callOut(req *sip.Request, tx sip.ServerTransaction) {
	a, who := p.accountForCall(req)
	if a == nil {
		p.log.Warn().Str("for", who).Msg("call out for someone without a registered account: refused")
		_ = tx.Respond(sip.NewResponseFromRequest(req, 403, "No account for this user", nil))
		return
	}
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
	oc := &outCall{lk: d, user: who, cancel: cancel}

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

	sess, err := p.invitePBX(ctx, a, number, optional, opts)
	// A PBX requiring SRTP refused the optional offer: livekit-sip's own (RTP/SAVP) once more
	if res := dialogResponse(err); res != nil && res.StatusCode == 488 && tls && ctx.Err() == nil && !oc.early &&
		joinedSRTP(req.Body()) && strings.Contains(string(req.Body()), "RTP/SAVP") {
		log.Info().Msg("call out: 488 to optional SRTP, trying again with RTP/SAVP")
		sess, err = p.invitePBX(ctx, a, number, req.Body(), opts)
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
	p.mu.Lock()
	gone := oc.done // livekit-sip hung up while the PBX answered
	if !gone {
		oc.pbx = sess
		p.outs[d.ID] = oc
		p.outs[sess.ID] = oc
	}
	p.mu.Unlock()
	if gone {
		bctx, bcancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer bcancel()
		_ = sess.Bye(bctx)
		log.Info().Msg("call out answered after livekit-sip hung up: hung up")
		return
	}
	log.Info().Bool("srtp", joinedSRTP(sess.InviteResponse.Body())).Bool("early_media", oc.early).Msg("call out answered")
	if oc.early {
		if !sameMedia(earlySDP, sess.InviteResponse.Body()) {
			log.Warn().Msg("call out: the PBX's answer has other media than its early media; livekit-sip keeps the early one")
		}
		if err := <-earlyDone; err != nil {
			p.lkNotAnswered(oc, err, log)
		}
		return
	}
	if err := d.RespondSDP(sess.InviteResponse.Body()); err != nil { // returns once ACKed
		p.lkNotAnswered(oc, err, log)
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
	p.endOut(oc, true)
	bctx, bcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer bcancel()
	_ = oc.lk.Bye(bctx)
}

// hangUpEarly: the PBX's leg failed after its early media answered livekit-sip's leg, which is
// hung up (once its ACK came, or didn't).
func (p *sipPBX) hangUpEarly(oc *outCall, earlyDone <-chan error) {
	<-earlyDone
	p.endOut(oc, false)
}

// invitePBX places the call on the PBX from the account and waits for the final response,
// answering the PBX's digest challenge (a login keeps HA1, not the password) with the same
// INVITE again, the next CSeq and the answer. A nil session: the INVITE couldn't be sent.
func (p *sipPBX) invitePBX(ctx context.Context, a *sipAccount, number string, body []byte, opts sipgo.AnswerOptions) (*sipgo.DialogClientSession, error) {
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

// endOut ends a call out after one side hung up: fromLK says which one.
func (p *sipPBX) endOut(oc *outCall, fromLK bool) {
	p.mu.Lock()
	if oc.done {
		p.mu.Unlock()
		return
	}
	oc.done = true
	delete(p.outs, oc.lk.ID)
	pbx := oc.pbx
	if pbx != nil {
		delete(p.outs, pbx.ID)
	}
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if fromLK {
		if pbx != nil {
			_ = pbx.Bye(ctx)
		} else if oc.cancel != nil { // during early media: the PBX hasn't answered, CANCEL it
			oc.cancel()
		}
	} else {
		_ = oc.lk.Bye(ctx)
	}
	p.log.Info().Bool("from_livekit", fromLK).Msg("call out ended")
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
				go p.endOut(oc, true)
			}
			return true
		}
	}
	if req.IsAck() {
		return false
	}
	for _, dc := range []*sipgo.DialogClientCache{p.dcUDP, p.dcTCP} {
		if dc == nil {
			continue
		}
		s, err := dc.MatchRequestDialog(req)
		if err != nil {
			continue
		}
		p.mu.Lock()
		oc := p.outs[s.ID]
		p.mu.Unlock()
		_ = s.ReadBye(req, tx)
		if oc != nil {
			go p.endOut(oc, false)
		}
		return true
	}
	return false
}
