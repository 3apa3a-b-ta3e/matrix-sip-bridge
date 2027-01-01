package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
)

// Requests within an answered call: refreshes, holds and moves (reinvite.go), over real UDP.

// reinvited has a peer take the bridge's re-INVITEs, answering with sdp; got has each one's SDP,
// acked counts their ACKs.
func reinvited(p *sipPeer, sdp string, got chan string, acked chan struct{}) {
	p.srv.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
		got <- string(req.Body())
		res := sip.NewSDPResponseFromRequest(req, []byte(sdp))
		res.AppendHeader(&sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: "livekit", Host: "127.0.0.1", Port: p.port}})
		_ = tx.Respond(res)
		<-tx.Done()
	})
	p.srv.OnAck(func(*sip.Request, sip.ServerTransaction) { acked <- struct{}{} })
}

// inCall is a party that sends requests in the call's dialog.
type inCall interface {
	TransactionRequest(ctx context.Context, req *sip.Request) (sip.ClientTransaction, error)
	WriteRequest(req *sip.Request) error
}

// ask sends a request in the dialog, and the ACK for a 2xx to an INVITE (with ackSDP).
func ask(t *testing.T, d inCall, to sip.Uri, method sip.RequestMethod, sdp, ackSDP string) *sip.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := sip.NewRequest(method, to)
	if sdp != "" {
		req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		req.SetBody([]byte(sdp))
	}
	tx, err := d.TransactionRequest(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	res, err := finalResponse(ctx, tx)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	if method == sip.INVITE && res.IsSuccess() {
		ack := sip.NewRequest(sip.ACK, to)
		// The re-INVITE's number (RFC 3261, 13.2.2.4): sipgo would take the first INVITE's
		ack.AppendHeader(&sip.CSeqHeader{SeqNo: req.CSeq().SeqNo, MethodName: sip.ACK})
		if ackSDP != "" {
			ack.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
			ack.SetBody([]byte(ackSDP))
		}
		if err := d.WriteRequest(ack); err != nil {
			t.Fatal(err)
		}
	}
	return res
}

// answeringPBX answers calls and keeps their dialogs.
func answeringPBX(calls chan *sipgo.DialogServerSession) func(p *sipPeer) {
	return func(p *sipPeer) {
		(&fakeRegistrar{}).serve(p, "201", "s3cret")
		chal := &digest.Challenge{Realm: "pbx", Nonce: "n", Algorithm: "MD5"}
		p.srv.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
			if req.GetHeader("Authorization") == nil {
				res := sip.NewResponseFromRequest(req, 401, "Unauthorized", nil)
				res.AppendHeader(sip.NewHeader("WWW-Authenticate", chal.String()))
				_ = tx.Respond(res)
				return
			}
			d, err := p.ds.ReadInvite(req, tx)
			if err != nil {
				return
			}
			calls <- d
			_ = d.RespondSDP([]byte(pbxOffer))
		})
	}
}

func movedTo(sdp, addr, port string) string {
	return strings.NewReplacer("192.0.2.10", addr, "m=audio 14000 ", "m=audio "+port+" ").Replace(sdp)
}

func received(t *testing.T, what string, ch chan string) string {
	t.Helper()
	select {
	case s := <-ch:
		return s
	case <-time.After(5 * time.Second):
		t.Fatalf("no %s", what)
		return ""
	}
}

func nothing(t *testing.T, what string, ch chan string) {
	t.Helper()
	select {
	case s := <-ch:
		t.Fatalf("%s:\n%s", what, s)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestReinviteCallOut(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := make(chan *sipgo.DialogServerSession, 1)
	pbx := newPeer(t, ctx, "pbx", answeringPBX(calls))
	toLK, acked := make(chan string, 4), make(chan struct{}, 4)
	lk := newPeer(t, ctx, "livekit", func(p *sipPeer) { reinvited(p, lkOffer, toLK, acked) })
	p, _ := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)
	out, err := lk.dc.Invite(ctx, bridgeURI(p, "5551234"), []byte(lkOffer), asked(p, "@u:k", "5551234"), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	if err := out.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = out.Ack(ctx)
	d := <-calls
	eventually(t, "the call is up", func() bool { return d.LoadState() == sip.DialogStateConfirmed })
	to := d.InviteRequest.Contact().Address

	// A refresh: answered with livekit-sip's address, and livekit-sip isn't bothered
	res := ask(t, d, to, sip.INVITE, pbxOffer, "")
	if b := string(res.Body()); res.StatusCode != 200 || !strings.Contains(b, "c=IN IP4 198.51.100.7") || !strings.Contains(b, "m=audio 10042 ") || !strings.Contains(b, "a=sendrecv") {
		t.Fatalf("refresh: %d\n%s", res.StatusCode, b)
	}
	res = ask(t, d, to, sip.UPDATE, "", "")
	if res.StatusCode != 200 || len(res.Body()) != 0 {
		t.Fatalf("UPDATE without SDP: %d\n%s", res.StatusCode, res.Body())
	}
	// On hold, both ways of saying it, and back
	hold := strings.Replace(pbxOffer, "a=sendrecv", "a=sendonly", 1)
	if hold == pbxOffer {
		hold += "a=sendonly\r\n"
	}
	res = ask(t, d, to, sip.INVITE, hold, "")
	if res.StatusCode != 200 || !strings.Contains(string(res.Body()), "a=recvonly") {
		t.Fatalf("hold: %d\n%s", res.StatusCode, res.Body())
	}
	if res = ask(t, d, to, sip.UPDATE, movedTo(pbxOffer, "0.0.0.0", "14000"), ""); res.StatusCode != 200 {
		t.Fatalf("hold with 0.0.0.0: %d", res.StatusCode)
	}
	if res = ask(t, d, to, sip.UPDATE, pbxOffer, ""); res.StatusCode != 200 || !strings.Contains(string(res.Body()), "a=sendrecv") {
		t.Fatalf("back from hold: %d\n%s", res.StatusCode, res.Body())
	}
	nothing(t, "livekit-sip got a re-INVITE though no address changed", toLK)

	// The PBX's audio moves (direct media): livekit-sip hears of it, before the PBX is answered
	if res = ask(t, d, to, sip.INVITE, movedTo(pbxOffer, "192.0.2.77", "15000"), ""); res.StatusCode != 200 {
		t.Fatalf("move: %d", res.StatusCode)
	}
	if b := received(t, "re-INVITE", toLK); !strings.Contains(b, "c=IN IP4 192.0.2.77") || !strings.Contains(b, "m=audio 15000 ") {
		t.Fatalf("livekit-sip got:\n%s", b)
	}
	select {
	case <-acked:
	case <-time.After(5 * time.Second):
		t.Fatal("livekit-sip's 200 wasn't ACKed")
	}

	// A codec livekit-sip can't switch to: refused, and the call goes on
	if res = ask(t, d, to, sip.INVITE, "v=0\r\no=- 1 9 IN IP4 192.0.2.10\r\ns=-\r\nc=IN IP4 192.0.2.10\r\nt=0 0\r\nm=audio 14000 RTP/AVP 18\r\n", ""); res.StatusCode != 488 {
		t.Fatalf("another codec: %d", res.StatusCode)
	}
	if res = ask(t, d, to, sip.INVITE, strings.Replace(pbxOffer, "RTP/AVP", "RTP/SAVP", 1), ""); res.StatusCode != 488 {
		t.Fatalf("SRTP in a plain call: %d", res.StatusCode)
	}

	// No SDP in the re-INVITE: the bridge offers, the answer comes in the ACK
	res = ask(t, d, to, sip.INVITE, "", movedTo(pbxOffer, "192.0.2.78", "15002"))
	if b := string(res.Body()); res.StatusCode != 200 || !strings.Contains(b, "m=audio 10042 ") {
		t.Fatalf("offer: %d\n%s", res.StatusCode, b)
	}
	if b := received(t, "re-INVITE", toLK); !strings.Contains(b, "c=IN IP4 192.0.2.78") {
		t.Fatalf("livekit-sip got:\n%s", b)
	}

	// Hanging up still works, both ways through the same dialogs
	if err := out.Bye(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-pbx.byes:
	case <-time.After(5 * time.Second):
		t.Fatal("the PBX got no BYE")
	}
	if res = ask(t, d, to, sip.INVITE, pbxOffer, ""); res.StatusCode != 481 {
		t.Fatalf("after the call: %d, want 481", res.StatusCode)
	}
}

func TestReinviteCallIn(t *testing.T) {
	old := ackTimeout
	ackTimeout = 1200 * time.Millisecond
	defer func() { ackTimeout = old }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) { (&fakeRegistrar{}).serve(p, "201", "s3cret") })
	toLK, acked := make(chan string, 4), make(chan struct{}, 4)
	lk := newPeer(t, ctx, "livekit", func(p *sipPeer) { reinvited(p, lkOffer, toLK, acked) })
	p, events := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)
	in, err := pbx.dc.Invite(ctx, bridgeURI(p, "201"), []byte(pbxOffer), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	chIn := waitEvent(t, events, "StasisStart").Channel.ID
	out, err := lk.dc.Invite(ctx, bridgeURI(p, "pickup-000042"), []byte(lkOffer), asked(p, "", "pickup-000042"), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	chLK := waitEvent(t, events, "StasisStart").Channel.ID
	var wg sync.WaitGroup
	for _, s := range []*sipgo.DialogClientSession{in, out} {
		wg.Go(func() {
			if err := s.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
				t.Error(err)
			}
			_ = s.Ack(ctx)
		})
	}
	if _, err := p.Bridge(ctx, chIn, chLK); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	to := in.InviteResponse.Contact().Address
	res := ask(t, in, to, sip.INVITE, movedTo(pbxOffer, "192.0.2.77", "15000"), "")
	if b := string(res.Body()); res.StatusCode != 200 || !strings.Contains(b, "c=IN IP4 198.51.100.7") {
		t.Fatalf("move: %d\n%s", res.StatusCode, b)
	}
	if b := received(t, "re-INVITE", toLK); !strings.Contains(b, "c=IN IP4 192.0.2.77") || !strings.Contains(b, "m=audio 15000 ") {
		t.Fatalf("livekit-sip got:\n%s", b)
	}

	// Nobody ACKs: the 200 is repeated, and in the end the call is hung up
	req := sip.NewRequest(sip.INVITE, to)
	req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	req.SetBody([]byte(pbxOffer))
	tx, err := in.TransactionRequest(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	again := make(chan string, 8)
	tx.OnRetransmission(func(*sip.Response) { again <- "200" })
	if res, err := finalResponse(ctx, tx); err != nil || res.StatusCode != 200 {
		t.Fatalf("%v %v", res, err)
	}
	received(t, "repeated 200", again)
	for range 2 {
		waitEvent(t, events, "StasisEnd")
	}
	select {
	case <-pbx.byes:
	case <-time.After(5 * time.Second):
		t.Fatal("the PBX got no BYE")
	}
}

// The PBX's answer has its audio elsewhere than its early media.
func TestAnswerMovesFromEarlyMedia(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) {
		(&fakeRegistrar{}).serve(p, "201", "s3cret")
		p.srv.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
			d, _ := p.ds.ReadInvite(req, tx)
			_ = d.Respond(183, "Session Progress", []byte(pbxOffer), sip.NewHeader("Content-Type", "application/sdp"))
			time.Sleep(100 * time.Millisecond)
			_ = d.RespondSDP([]byte(movedTo(pbxOffer, "192.0.2.77", "15000")))
		})
	})
	toLK, acked := make(chan string, 4), make(chan struct{}, 4)
	lk := newPeer(t, ctx, "livekit", func(p *sipPeer) { reinvited(p, lkOffer, toLK, acked) })
	p, _ := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)
	out, err := lk.dc.Invite(ctx, bridgeURI(p, "5551234"), []byte(lkOffer), asked(p, "@u:k", "5551234"), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	if err := out.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = out.Ack(ctx)
	if b := received(t, "re-INVITE", toLK); !strings.Contains(b, "c=IN IP4 192.0.2.77") || !strings.Contains(b, "m=audio 15000 ") {
		t.Fatalf("livekit-sip got:\n%s", b)
	}
}

// SRTP: keys stay as they were agreed; livekit-sip can't take a new one during a call.
func TestReofferSRTP(t *testing.T) {
	pbxKey, lkKey := parsed(t, pbxOfferSRTP).crypto[0], parsed(t, lkOfferSRTP)
	toPBX, toLK, err := joinSDP([]byte(pbxOfferSRTP), []byte(lkOfferSRTP), true)
	if err != nil {
		t.Fatal(err)
	}
	m := newMedia(&side{name: "PBX", sent: toPBX, got: []byte(pbxOfferSRTP)}, &side{name: "livekit-sip", sent: toLK, got: []byte(lkOfferSRTP)}, toPBX, newTestLogger(), nil)
	if m.suite == "" {
		t.Fatal("no SRTP agreed")
	}
	answer, err := m.change(m.pbx, []byte(pbxOfferSRTP))
	if err != nil {
		t.Fatal(err)
	}
	if got := parsed(t, string(answer)).crypto; len(got) != 1 || got[0].inline() != lkKey.key(m.suite).inline() {
		t.Fatalf("answer's key %+v", got)
	}
	if string(answer) != string(toPBX) {
		t.Errorf("a refresh changed the answer:\n%s\n---\n%s", toPBX, answer)
	}
	if _, err := m.change(m.pbx, []byte(strings.ReplaceAll(pbxOfferSRTP, pbxKey.inline(), "inline:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"))); err == nil {
		t.Fatal("a new key was accepted")
	}
	if _, err := m.change(m.pbx, []byte(pbxOffer)); err == nil {
		t.Fatal("SRTP was dropped")
	}
}

func parsed(t *testing.T, sdp string) *sdpMedia {
	t.Helper()
	m, err := parseOffer([]byte(sdp))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestSDPEdits(t *testing.T) {
	const two = "v=0\r\no=- 7 3 IN IP4 192.0.2.10\r\ns=-\r\nc=IN IP4 192.0.2.10\r\nt=0 0\r\nm=audio 14000 RTP/AVP 8\r\na=rtcp:14001\r\na=sendrecv\r\nm=video 0 RTP/AVP 96\r\na=x\r\n"
	if got, want := string(moveSDP([]byte(two), "2001:db8::1", 15000)),
		"v=0\r\no=- 7 3 IN IP4 192.0.2.10\r\ns=-\r\nc=IN IP6 2001:db8::1\r\nt=0 0\r\nm=audio 15000 RTP/AVP 8\r\na=sendrecv\r\nm=video 0 RTP/AVP 96\r\na=x\r\n"; got != want {
		t.Errorf("moved:\n%s", got)
	}
	if got := string(withDirection([]byte(two), "recvonly")); !strings.Contains(got, "a=rtcp:14001\r\na=recvonly\r\nm=video") || strings.Contains(got, "sendrecv") {
		t.Errorf("direction:\n%s", got)
	}
	if got := string(nextSDP([]byte(two), moveSDP([]byte(two), "192.0.2.11", 14000))); !strings.Contains(got, "o=- 7 4 IN IP4 192.0.2.10\r\n") {
		t.Errorf("changed:\n%s", got)
	}
	if got := string(nextSDP([]byte(two), []byte(strings.Replace(two, "o=- 7 3", "o=- 9 9", 1)))); got != two {
		t.Errorf("unchanged:\n%s", got)
	}
	if parsed(t, strings.Replace(two, "a=sendrecv", "a=sendonly", 1)).direction != "sendonly" || parsed(t, two).direction != "" {
		t.Error("direction not read")
	}
}

// A call in without an offer: the PBX gets livekit-sip's, and livekit-sip the answer in the PBX's ACK.
func TestLateOffer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) { (&fakeRegistrar{}).serve(p, "201", "s3cret") })
	toLK, acked := make(chan string, 4), make(chan struct{}, 4)
	lk := newPeer(t, ctx, "livekit", func(p *sipPeer) { reinvited(p, lkOffer, toLK, acked) })
	p, events := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)
	start := func() (in, out *sipgo.DialogClientSession, chIn, chLK string) {
		t.Helper()
		in, err := pbx.dc.Invite(ctx, bridgeURI(p, "201"), nil)
		if err != nil {
			t.Fatal(err)
		}
		chIn = waitEvent(t, events, "StasisStart").Channel.ID
		out, err = lk.dc.Invite(ctx, bridgeURI(p, "pickup-000042"), []byte(lkOffer), asked(p, "", "pickup-000042"), sip.NewHeader("Content-Type", "application/sdp"))
		if err != nil {
			t.Fatal(err)
		}
		return in, out, chIn, waitEvent(t, events, "StasisStart").Channel.ID
	}
	ackWith := func(in *sipgo.DialogClientSession, sdp string) {
		t.Helper()
		if err := in.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
			t.Fatal(err)
		}
		ack := sip.NewRequest(sip.ACK, in.InviteResponse.Contact().Address)
		ack.SetBody([]byte(sdp))
		if sdp != "" {
			ack.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		}
		if err := in.WriteAck(ctx, ack); err != nil {
			t.Fatal(err)
		}
	}

	in, out, chIn, chLK := start()
	bridged := make(chan error, 1)
	go func() { _, err := p.Bridge(ctx, chIn, chLK); bridged <- err }()
	ackWith(in, strings.Replace(pbxOffer, "RTP/AVP 8 0 9 101", "RTP/AVP 8 101", 1))
	if err := out.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = out.Ack(ctx)
	if err := <-bridged; err != nil {
		t.Fatal(err)
	}
	if b := string(in.InviteResponse.Body()); !strings.Contains(b, "198.51.100.7") || mLines([]byte(b)) != "m=audio 10042 RTP/AVP 9 0 8 101" {
		t.Errorf("the PBX was offered:\n%s", b)
	}
	if b := string(out.InviteResponse.Body()); !strings.Contains(b, "192.0.2.10") || mLines([]byte(b)) != "m=audio 14000 RTP/AVP 8 101" {
		t.Errorf("livekit-sip was answered:\n%s", b)
	}
	// Changes work as in other calls
	res := ask(t, in, in.InviteResponse.Contact().Address, sip.INVITE, movedTo(pbxOffer, "192.0.2.77", "15000"), "")
	if b := res.Body(); res.StatusCode != 200 || mLines(b) != "m=audio 10042 RTP/AVP 8 101" {
		t.Errorf("move: %d\n%s", res.StatusCode, b)
	}
	if b := received(t, "re-INVITE", toLK); !strings.Contains(b, "c=IN IP4 192.0.2.77") || !strings.Contains(b, "m=audio 15000 ") {
		t.Errorf("livekit-sip got:\n%s", b)
	}
	if err := in.Bye(ctx); err != nil {
		t.Fatal(err)
	}
	if ev := waitEvent(t, events, "StasisEnd"); ev.Channel.ID != chIn {
		t.Errorf("StasisEnd for %s", ev.Channel.ID)
	}
	_ = p.Hangup(ctx, chLK)

	// An ACK without an answer: no call, and both legs can be hung up
	in, out, chIn, chLK = start()
	go func() { _ = out.WaitAnswer(ctx, sipgo.AnswerOptions{}) }() // its refusal is ACKed
	go func() { _, err := p.Bridge(ctx, chIn, chLK); bridged <- err }()
	ackWith(in, "")
	if err := <-bridged; err == nil {
		t.Fatal("joined without an answer")
	}
	for len(pbx.byes) > 0 {
		<-pbx.byes
	}
	if err := p.Hangup(ctx, chIn); err != nil {
		t.Error(err)
	}
	if err := p.Hangup(ctx, chLK); err != nil {
		t.Error(err)
	}
	select {
	case <-pbx.byes:
	case <-time.After(5 * time.Second):
		t.Error("the PBX got no BYE")
	}
}

// A call in without audio the bridge could pass on is refused before it rings.
func TestUnusableOffer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) { (&fakeRegistrar{}).serve(p, "201", "s3cret") })
	p, events := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)
	in, err := pbx.dc.Invite(ctx, bridgeURI(p, "201"), []byte(strings.Replace(pbxOffer, "RTP/AVP", "RTP/SAVP", 1)), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	err = in.WaitAnswer(ctx, sipgo.AnswerOptions{})
	if res := dialogResponse(err); res == nil || res.StatusCode != 488 {
		t.Errorf("%v", err)
	}
	select {
	case ev := <-events:
		t.Errorf("rang all the same: %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
}
