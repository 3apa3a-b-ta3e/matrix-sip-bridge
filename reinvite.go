package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/rs/zerolog"
)

// Changes within an answered call (docs/REGISTRATION.md, "Changes during a call"): PBXs send
// INVITE or UPDATE again to refresh the session, to put the call on hold, or to move the audio to
// another address. The bridge answers them, and tells the other side when the audio's address or
// port changed, by its own re-INVITE.
//
// livekit-sip follows a new address, but it can't change the codec or the SRTP key of a running
// call (it answers 200 and goes on as before). Such an offer is refused with 488, which leaves the
// call as it was (RFC 3261, 14.1), rather than accepted into silence.

// side is one leg's dialog, for requests within it.
type side struct {
	name      string // for the log
	cli       *sipgo.Client
	newTx     func(context.Context, *sip.Request) (sip.ClientTransaction, error)
	writeBye  func(context.Context, *sip.Request) error
	transport string
	account   *sipAccount // the PBX's side: who answers its digest challenges

	mu        sync.Mutex
	target    sip.Uri // where its requests go: the Contact it gave last
	cseq      uint32  // its last INVITE's or UPDATE's
	sent, got []byte  // the SDP it was sent last, and the one it sent
}

// serverSide is the side of a leg that called the bridge.
func (p *sipPBX) serverSide(name string, d *sipgo.DialogServerSession, a *sipAccount, sent, got []byte) *side {
	s := &side{name: name, cli: p.cli, newTx: d.TransactionRequest, writeBye: d.WriteBye,
		transport: d.InviteRequest.Transport(), account: a, sent: sent, got: got}
	if c := d.InviteRequest.Contact(); c != nil {
		s.target = *c.Address.Clone()
	}
	if c := d.InviteRequest.CSeq(); c != nil {
		s.cseq = c.SeqNo
	}
	return s
}

// clientSide is the side of a leg the bridge called.
func (p *sipPBX) clientSide(name string, d *sipgo.DialogClientSession, a *sipAccount, sent, got []byte) *side {
	s := &side{name: name, cli: d.UA.Client, newTx: d.TransactionRequest, writeBye: d.WriteBye,
		transport: d.InviteRequest.Transport(), account: a, sent: sent, got: got,
		target: *d.InviteRequest.Recipient.Clone()}
	if c := d.InviteResponse.Contact(); c != nil {
		s.target = *c.Address.Clone()
	}
	return s
}

func (s *side) request(method sip.RequestMethod, body []byte, contentType string) *sip.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	req := sip.NewRequest(method, *s.target.Clone())
	req.SetTransport(s.transport)
	if contentType != "" {
		req.AppendHeader(sip.NewHeader("Content-Type", contentType))
	}
	req.SetBody(body)
	return req
}

func (s *side) retarget(c *sip.ContactHeader) {
	if c == nil || c.Address.Host == "" {
		return
	}
	s.mu.Lock()
	s.target = *c.Address.Clone()
	s.mu.Unlock()
}

// challenged is the header answering res if it is a digest challenge that can be answered.
func (s *side) challenged(res *sip.Response, method sip.RequestMethod, uri string) sip.Header {
	if s.account == nil || res == nil || (res.StatusCode != 401 && res.StatusCode != 407) {
		return nil
	}
	chalName, authName := authHeaders(res.StatusCode)
	chal := res.GetHeader(chalName)
	if chal == nil {
		return nil
	}
	s.account.mu.Lock()
	cred := s.account.cred
	s.account.mu.Unlock()
	value, _, _, err := cred.authorize(chal.Value(), string(method), uri)
	if err != nil {
		return nil
	}
	return sip.NewHeader(authName, value)
}

// send sends one request within the dialog, answering a challenge, and returns the final response
// with the request it answers. A 2xx to an INVITE still needs its ACK (reinvite).
func (s *side) send(ctx context.Context, method sip.RequestMethod, body []byte, contentType string) (*sip.Response, *sip.Request, sip.ClientTransaction, error) {
	var auth sip.Header
	for {
		req := s.request(method, body, contentType)
		if auth != nil {
			req.AppendHeader(auth)
		}
		tx, err := s.newTx(ctx, req)
		if err != nil {
			return nil, nil, nil, err
		}
		res, err := finalResponse(ctx, tx)
		if err != nil {
			tx.Terminate()
			return nil, nil, nil, err
		}
		if auth == nil {
			if auth = s.challenged(res, method, req.Recipient.Addr()); auth != nil {
				continue
			}
		}
		return res, req, tx, nil
	}
}

func finalResponse(ctx context.Context, tx sip.ClientTransaction) (*sip.Response, error) {
	for {
		select {
		case res := <-tx.Responses():
			if res == nil {
				return nil, errNoResponse
			}
			if !res.IsProvisional() {
				return res, nil
			}
		case <-tx.Done():
			return nil, errors.Join(errNoResponse, tx.Err())
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// bye hangs the leg up.
func (s *side) bye(ctx context.Context) error {
	req := s.request(sip.BYE, nil, "")
	err := s.writeBye(ctx, req)
	if auth := s.challenged(dialogResponse(err), sip.BYE, req.Recipient.Addr()); auth != nil {
		req = s.request(sip.BYE, nil, "")
		req.AppendHeader(auth)
		err = s.writeBye(ctx, req)
	}
	return err
}

// media is an answered call's two sides and what they agreed on.
type media struct {
	pbx, lk *side
	codec   string // "PCMA/8000"
	suite   string // SRTP's crypto suite ("": plain RTP)
	log     zerolog.Logger
	end     func() // hangs both legs up

	busy chan struct{} // holds one token while a change is being negotiated
}

// newMedia: answer is the SDP that settled the call's codec and key.
func newMedia(pbx, lk *side, answer []byte, log zerolog.Logger, end func()) *media {
	m := &media{pbx: pbx, lk: lk, log: log, end: end, busy: make(chan struct{}, 1)}
	if a, err := parseOffer(answer); err == nil {
		if c := a.audioCodec(); c != nil {
			m.codec = c.name
		}
		if len(a.crypto) > 0 {
			m.suite = a.crypto[0].suite
		}
	}
	return m
}

// begin starts negotiating a change; false: another one is under way. It waits a moment for that
// one to end: requests are handled at the same time, so a side's next one can be read before the
// ACK it sent to finish the last.
func (m *media) begin() bool {
	select {
	case m.busy <- struct{}{}:
		return true
	case <-time.After(500 * time.Millisecond):
		return false
	}
}

func (m *media) done() { <-m.busy }

func (m *media) other(s *side) *side {
	if s == m.pbx {
		return m.lk
	}
	return m.pbx
}

// reinviteTimeout bounds the other side's answer, while the side that asked waits.
const reinviteTimeout = 8 * time.Second

// reinvite offers sdp to a side and takes its answer. The error of a refusal is *refusedError.
func (s *side) reinvite(sdp []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), reinviteTimeout)
	defer cancel()
	res, req, tx, err := s.send(ctx, sip.INVITE, sdp, "application/sdp")
	if err != nil {
		return err
	}
	if !res.IsSuccess() {
		return &refusedError{res.StatusCode, res.Reason}
	}
	s.retarget(res.Contact())
	ack := func() {
		a := s.request(sip.ACK, nil, "")
		for _, h := range []sip.Header{req.From(), req.To(), req.CallID()} {
			a.AppendHeader(sip.HeaderClone(h))
		}
		a.AppendHeader(&sip.CSeqHeader{SeqNo: req.CSeq().SeqNo, MethodName: sip.ACK})
		for _, h := range req.GetHeaders("Route") {
			a.AppendHeader(sip.HeaderClone(h))
		}
		if r := a.Route(); r != nil {
			a.SetDestination(r.Address.HostPort())
		}
		maxForwards := sip.MaxForwardsHeader(70)
		a.AppendHeader(&maxForwards)
		_ = s.cli.WriteRequest(a, sipgo.ClientRequestAddVia)
	}
	// The transaction stays until its timer ends it: a repeated 200 means the ACK was lost
	tx.OnRetransmission(func(*sip.Response) { ack() })
	ack()
	s.mu.Lock()
	s.sent = sdp
	if _, err := parseOffer(res.Body()); err == nil {
		s.got = res.Body()
	}
	s.mu.Unlock()
	return nil
}

type refusedError struct {
	code   int
	reason string
}

func (e *refusedError) Error() string { return fmt.Sprintf("refused: %d %s", e.code, e.reason) }

// mediaOf finds the call and the side an in-dialog request came from. known without m: the call
// is still being set up.
func (p *sipPBX) mediaOf(req *sip.Request) (m *media, from *side, known bool) {
	if id, err := sip.DialogIDFromRequestUAS(req); err == nil {
		p.mu.Lock()
		oc, leg := p.outs[id], p.legs[id]
		p.mu.Unlock()
		switch {
		case oc != nil && oc.lk.ID == id:
			if m := p.outMedia(oc); m != nil {
				return m, m.lk, true
			}
			return nil, nil, true
		case leg != nil:
			p.mu.Lock()
			m := leg.media
			p.mu.Unlock()
			if m == nil {
				return nil, nil, true
			}
			if leg.pickup {
				return m, m.lk, true
			}
			return m, m.pbx, true
		}
	}
	if s := p.clientDialog(req); s != nil {
		p.mu.Lock()
		oc := p.outs[s.ID]
		p.mu.Unlock()
		if oc != nil {
			if m := p.outMedia(oc); m != nil {
				return m, m.pbx, true
			}
			return nil, nil, true
		}
	}
	callID := req.CallID()
	p.mu.Lock()
	defer p.mu.Unlock()
	for oc := range p.calling {
		if callID != nil && oc.pbxCallID == callID.Value() && !oc.done { // the PBX hasn't answered yet
			return nil, nil, true
		}
	}
	return nil, nil, false
}

func (p *sipPBX) outMedia(oc *outCall) *media {
	p.mu.Lock()
	defer p.mu.Unlock()
	return oc.media
}

// inDialog: the request belongs to a dialog (an INVITE without a To tag starts one).
func inDialog(req *sip.Request) bool {
	to := req.To()
	return to != nil && to.Params != nil && to.Params.Has("tag")
}

// onReoffer answers an INVITE or UPDATE within a dialog.
func (p *sipPBX) onReoffer(req *sip.Request, tx sip.ServerTransaction) {
	respond := func(code int, reason string, headers ...sip.Header) {
		res := sip.NewResponseFromRequest(req, code, reason, nil)
		for _, h := range headers {
			res.AppendHeader(h)
		}
		if code < 300 {
			res.AppendHeader(sip.HeaderClone(&p.dua.ContactHDR))
		}
		_ = tx.Respond(res)
	}
	later := sip.NewHeader("Retry-After", "2")
	refresh := req.Method == sip.UPDATE && len(req.Body()) == 0 // no change: only that the call is still up
	m, from, known := p.mediaOf(req)
	switch {
	case !known || req.CSeq() == nil:
		respond(481, "Call/Transaction Does Not Exist")
		return
	case m == nil && refresh:
		respond(200, "OK")
		return
	case m == nil:
		respond(500, "Server Internal Error", later)
		return
	}
	from.mu.Lock()
	old := from.cseq != 0 && req.CSeq().SeqNo <= from.cseq
	if !old {
		from.cseq = req.CSeq().SeqNo
	}
	from.mu.Unlock()
	if old {
		respond(500, "Server Internal Error", later)
		return
	}
	if refresh {
		from.retarget(req.Contact())
		respond(200, "OK")
		return
	}
	if !m.begin() {
		respond(491, "Request Pending")
		return
	}
	defer m.done()

	log := m.log.With().Str("from", from.name).Str("request", string(req.Method)).Logger()
	var answer []byte
	if len(req.Body()) == 0 { // an INVITE without an offer asks for ours; the answer comes in its ACK
		from.mu.Lock()
		answer = nextSDP(from.sent, withDirection(from.sent, "sendrecv"))
		from.mu.Unlock()
	} else {
		var err error
		if answer, err = m.change(from, req.Body()); err != nil {
			log.Warn().Err(err).Msg("a change to the call refused: it goes on as before")
			var r *refusedError
			if errors.As(err, &r) && r.code == 491 {
				respond(491, "Request Pending")
			} else {
				respond(488, "Not Acceptable Here")
			}
			return
		}
	}
	from.retarget(req.Contact())
	from.mu.Lock()
	from.sent = answer
	from.mu.Unlock()
	res := sip.NewSDPResponseFromRequest(req, answer)
	res.AppendHeader(sip.HeaderClone(&p.dua.ContactHDR))
	log.Info().Msg("the call was changed or refreshed")
	if req.Method != sip.INVITE {
		_ = tx.Respond(res)
		return
	}
	ack, err := p.respondUntilACK(req, tx, res)
	if err != nil {
		log.Warn().Err(err).Msg("no ACK for the answer to a re-INVITE: hanging up")
		m.end()
		return
	}
	if ack != nil && len(req.Body()) == 0 && len(ack.Body()) > 0 {
		if err := m.answered(from, ack.Body()); err != nil {
			log.Warn().Err(err).Msg("the answer in the ACK couldn't be passed on")
		}
	}
}

func ackKey(req *sip.Request) string {
	tag := ""
	if f := req.From(); f != nil && f.Params != nil {
		tag, _ = f.Params.Get("tag")
	}
	if req.CallID() == nil || req.CSeq() == nil {
		return ""
	}
	return req.CallID().Value() + "\x00" + tag + "\x00" + strconv.FormatUint(uint64(req.CSeq().SeqNo), 10)
}

// respondUntilACK sends a 2xx to a re-INVITE again and again until its ACK comes (RFC 3261,
// 13.3.1.4: the transaction doesn't do it). The ACK is nil if the call ended meanwhile.
func (p *sipPBX) respondUntilACK(req *sip.Request, tx sip.ServerTransaction, res *sip.Response) (*sip.Request, error) {
	key, acked := ackKey(req), make(chan *sip.Request, 1)
	p.mu.Lock()
	p.acks[key] = acked
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.acks, key)
		p.mu.Unlock()
	}()
	if err := tx.Respond(res); err != nil {
		return nil, err
	}
	giveUp := time.After(ackTimeout)
	for wait := sip.T1; ; wait = min(2*wait, sip.T2) {
		select {
		case ack := <-acked:
			return ack, nil
		case ack := <-tx.Acks():
			return ack, nil
		case <-giveUp:
			return nil, errors.New("no ACK")
		case <-time.After(wait):
			if _, _, known := p.mediaOf(req); !known {
				return nil, nil
			}
			_ = tx.Respond(res)
		}
	}
}

var ackTimeout = 64 * sip.T1

// takeACK hands an ACK to the re-INVITE waiting for it.
func (p *sipPBX) takeACK(req *sip.Request) bool {
	p.mu.Lock()
	acked := p.acks[ackKey(req)]
	p.mu.Unlock()
	if acked == nil {
		return false
	}
	select {
	case acked <- req:
	default: // a repeated one
	}
	return true
}

// change takes a side's new offer: the other side hears of a new address or port, and the answer
// has the other side's media (between begin and done).
func (m *media) change(from *side, offer []byte) (answer []byte, err error) {
	n, err := parseOffer(offer)
	if err != nil {
		return nil, err
	}
	codec := n.codec(m.codec)
	if codec == nil {
		return nil, fmt.Errorf("the offer lacks the call's codec %s", m.codec)
	}
	from.mu.Lock()
	sent, got := from.sent, from.got
	from.mu.Unlock()
	old, err := parseOffer(got)
	if err != nil {
		return nil, err
	}
	var key *sdpCrypto // the offer's, with the call's suite
	if m.suite == "" {
		if strings.Contains(n.proto, "SAVP") {
			return nil, errors.New("the offer requires SRTP, but the call began without it")
		}
	} else if key = n.key(m.suite); key == nil || key.inline() != old.key(m.suite).inline() {
		return nil, errors.New("the offer has another SRTP key, or none")
	}
	to := m.other(from)
	if err := m.move(to, old, n); err != nil {
		return nil, fmt.Errorf("%s: %w", to.name, err)
	}
	to.mu.Lock()
	theirs, err := parseOffer(to.got)
	to.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if key != nil {
		their := theirs.key(m.suite)
		if their == nil {
			return nil, errors.New("the other side has no SRTP key")
		}
		key = &sdpCrypto{tag: key.tag, suite: key.suite, params: their.params}
	}
	var dtmf *sdpCodec
	if d := n.codec(dtmfCodec); d != nil {
		if t := theirs.codec(dtmfCodec); t != nil && t.pt == d.pt {
			dtmf = d
		}
	}
	ptime := theirs.ptime
	if ptime == "" {
		ptime = n.ptime
	}
	answer = answerSDP(theirs.addr, theirs.port, n.proto, *codec, dtmf, ptime, key)
	mirror := map[string]string{"sendonly": "recvonly", "recvonly": "sendonly", "inactive": "inactive"}
	if d := mirror[n.direction]; d != "" { // on hold
		answer = withDirection(answer, d)
	}
	if !onHold(n.addr) { // otherwise the old address counts again after the hold
		from.mu.Lock()
		from.got = offer
		from.mu.Unlock()
	}
	return nextSDP(sent, answer), nil
}

// answered takes a side's answer to an offer of ours (in an ACK).
func (m *media) answered(from *side, answer []byte) error {
	n, err := parseOffer(answer)
	if err != nil {
		return err
	}
	from.mu.Lock()
	old, err := parseOffer(from.got)
	from.mu.Unlock()
	if err != nil {
		return err
	}
	if err := m.move(m.other(from), old, n); err != nil {
		return err
	}
	if !onHold(n.addr) {
		from.mu.Lock()
		from.got = answer
		from.mu.Unlock()
	}
	return nil
}

// move tells a side that the other one's audio is now at n's address, if it wasn't before.
func (m *media) move(to *side, old, n *sdpMedia) error {
	if onHold(n.addr) || (n.addr == old.addr && n.port == old.port) {
		return nil
	}
	to.mu.Lock()
	sdp := nextSDP(to.sent, moveSDP(to.sent, n.addr, n.port))
	to.mu.Unlock()
	m.log.Info().Str("side", to.name).Msg("the other side's audio moved: re-INVITE")
	return to.reinvite(sdp)
}

// onHold: the old way of putting a call on hold, an offer with the address 0.0.0.0.
func onHold(addr string) bool {
	ip, err := netip.ParseAddr(addr)
	return err == nil && ip.IsUnspecified()
}
