package main

import (
	"context"
	"crypto/tls"
	"io"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
	"github.com/rs/zerolog"
)

// SIP flows of registration mode over real UDP on loopback: a fake PBX (registrar with digest
// auth, then the caller), a fake livekit-sip (the pickup leg), and the bridge's sipPBX between them.

var lastPort atomic.Int32

// freePort returns a port that nothing listens on, over UDP and TCP. It's below those that the system
// gives to outgoing connections (and to port 0): tests that run at the same time have many of these, and
// one could take the port before its listener is up.
func freePort(t *testing.T) int {
	t.Helper()
	const first, count = 20000, 12000
	lastPort.CompareAndSwap(0, int32(1+rand.IntN(count)))
	for range count {
		port := first + int(lastPort.Add(1))%count
		addr := "127.0.0.1:" + strconv.Itoa(port)
		udp, err := net.ListenPacket("udp", addr)
		if err != nil {
			continue
		}
		_ = udp.Close()
		tcp, err := net.Listen("tcp", addr)
		if err != nil {
			continue
		}
		_ = tcp.Close()
		return port
	}
	t.Fatal("no free port")
	return 0
}

// sipPeer is one fake party: a UA listening on its own port, placing calls with dialogs and
// accepting BYEs for them.
type sipPeer struct {
	port  int
	ua    *sipgo.UserAgent
	srv   *sipgo.Server
	cli   *sipgo.Client
	dc    *sipgo.DialogClientCache
	ds    *sipgo.DialogServerCache // calls the peer answers (the fake PBX's calls out)
	byes  chan struct{}
	infos chan string // bodies of SIP INFO in a dialog (DTMF)

	tlsConf *tls.Config // set (in a setup func): listens for TLS
}

func newPeer(t *testing.T, ctx context.Context, name string, setup ...func(*sipPeer)) *sipPeer {
	return newPeerOn(t, ctx, name, "udp", setup...)
}

func newPeerOn(t *testing.T, ctx context.Context, name, network string, setup ...func(*sipPeer)) *sipPeer {
	t.Helper()
	p := &sipPeer{port: freePort(t), byes: make(chan struct{}, 4), infos: make(chan string, 16)}
	var err error
	if p.ua, err = sipgo.NewUA(sipgo.WithUserAgent(name), sipgo.WithUserAgentHostname("127.0.0.1")); err != nil {
		t.Fatal(err)
	}
	p.srv, _ = sipgo.NewServer(p.ua)
	p.cli, _ = sipgo.NewClient(p.ua, sipgo.WithClientHostname("127.0.0.1"), sipgo.WithClientPort(p.port))
	p.dc = sipgo.NewDialogClientCache(p.cli, sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: name, Host: "127.0.0.1", Port: p.port}})
	p.ds = sipgo.NewDialogServerCache(p.cli, sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: name, Host: "127.0.0.1", Port: p.port}})
	p.srv.OnBye(func(req *sip.Request, tx sip.ServerTransaction) {
		if err := p.dc.ReadBye(req, tx); err == nil {
			p.byes <- struct{}{}
			return
		}
		if err := p.ds.ReadBye(req, tx); err == nil {
			p.byes <- struct{}{}
		}
	})
	p.srv.OnInfo(func(req *sip.Request, tx sip.ServerTransaction) {
		p.infos <- string(req.Body())
		_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
	})
	p.srv.OnAck(func(req *sip.Request, tx sip.ServerTransaction) { _ = p.ds.ReadAck(req, tx) })
	for _, f := range setup {
		f(p) // handlers before the listener starts
	}
	if p.tlsConf != nil {
		go p.srv.ListenAndServeTLS(ctx, "tls", "127.0.0.1:"+strconv.Itoa(p.port), p.tlsConf)
	} else {
		go p.srv.ListenAndServe(ctx, network, "127.0.0.1:"+strconv.Itoa(p.port))
	}
	t.Cleanup(func() { p.ua.Close() })
	return p
}

type fakeRegistrar struct {
	mu         sync.Mutex
	contacts   []string
	expires    []string
	sources    []string // where each REGISTER came from (a PBX behind NAT sends calls there)
	users      map[string]string
	keepalives []string // sources of OPTIONS
	optionsBy  []string // whom they were from
	refuse     int      // answer REGISTER with this status
	silent     bool     // answer nothing
	minExpires int      // answer 423 to less
	grant      int      // the lifetime it grants (default 60)
}

func (r *fakeRegistrar) set(f func()) { r.mu.Lock(); f(); r.mu.Unlock() }

// registrations is how many REGISTERs it has accepted.
func (r *fakeRegistrar) registrations() int { r.mu.Lock(); defer r.mu.Unlock(); return len(r.contacts) }

func (r *fakeRegistrar) serve(peer *sipPeer, user, password string) {
	r.mu.Lock()
	if r.users == nil {
		r.users = map[string]string{}
	}
	r.users[user] = password
	r.mu.Unlock()
	chal := &digest.Challenge{Realm: "pbx", Nonce: "n0nce", Algorithm: "MD5"}
	peer.srv.OnOptions(func(req *sip.Request, tx sip.ServerTransaction) {
		r.mu.Lock()
		r.keepalives = append(r.keepalives, req.Source())
		r.optionsBy = append(r.optionsBy, req.From().Address.User)
		silent := r.silent
		r.mu.Unlock()
		if silent {
			return
		}
		_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
	})
	peer.srv.OnRegister(func(req *sip.Request, tx sip.ServerTransaction) {
		r.mu.Lock()
		refuse, silent, minExpires, grant := r.refuse, r.silent, r.minExpires, r.grant
		r.mu.Unlock()
		if silent {
			return
		}
		if refuse != 0 {
			_ = tx.Respond(sip.NewResponseFromRequest(req, refuse, "Refused", nil))
			return
		}
		if n, _ := strconv.Atoi(req.GetHeader("Expires").Value()); n > 0 && n < minExpires {
			res := sip.NewResponseFromRequest(req, 423, "Interval Too Brief", nil)
			res.AppendHeader(sip.NewHeader("Min-Expires", strconv.Itoa(minExpires)))
			_ = tx.Respond(res)
			return
		}
		if grant == 0 {
			grant = 60
		}
		auth := req.GetHeader("Authorization")
		if auth == nil {
			res := sip.NewResponseFromRequest(req, 401, "Unauthorized", nil)
			res.AppendHeader(sip.NewHeader("WWW-Authenticate", chal.String()))
			_ = tx.Respond(res)
			return
		}
		creds, err := digest.ParseCredentials(auth.Value())
		if err != nil {
			_ = tx.Respond(sip.NewResponseFromRequest(req, 400, "Bad Authorization", nil))
			return
		}
		r.mu.Lock()
		password, known := r.users[creds.Username]
		r.mu.Unlock()
		want, _ := digest.Digest(chal, digest.Options{Method: "REGISTER", URI: creds.URI, Username: creds.Username, Password: password})
		if !known || want == nil || creds.Response != want.Response {
			_ = tx.Respond(sip.NewResponseFromRequest(req, 403, "Forbidden", nil))
			return
		}
		r.mu.Lock()
		r.contacts = append(r.contacts, req.Contact().Value())
		r.expires = append(r.expires, req.GetHeader("Expires").Value())
		r.sources = append(r.sources, req.Source())
		r.mu.Unlock()
		res := sip.NewResponseFromRequest(req, 200, "OK", nil)
		res.AppendHeader(sip.NewHeader("Contact", req.Contact().Value()+";expires="+strconv.Itoa(grant)))
		_ = tx.Respond(res)
	})
}

func newTestSIPPBX(t *testing.T, ctx context.Context, pbxPort int, password string, listenHost ...string) (*sipPBX, chan ARIEvent) {
	return newTestSIPPBXOn(t, ctx, pbxPort, password, "udp", listenHost...)
}

func newTestSIPPBXOn(t *testing.T, ctx context.Context, pbxPort int, password, transport string, listenHost ...string) (*sipPBX, chan ARIEvent) {
	t.Helper()
	cfg := &Config{Users: map[string]UserConfig{"@u:k": {Extension: "201", Register: &RegisterConfig{
		Server: "127.0.0.1:" + strconv.Itoa(pbxPort), Transport: transport, Username: "201", password: password}}}}
	bridgePort := freePort(t)
	cfg.SIP.Advertise = "127.0.0.1:" + strconv.Itoa(bridgePort)
	cfg.SIP.Listen = cfg.SIP.Advertise
	if len(listenHost) > 0 {
		cfg.SIP.Listen = net.JoinHostPort(listenHost[0], strconv.Itoa(bridgePort))
	}
	cfg.SIP.TrunkFrom = []string{"127.0.0.1"}
	cfg.SIP.PickupPrefix = "pickup-"
	cfg.SIP.Expires = 60
	cfg.PBX.Mode = "register"
	cfg.ServersAllowed = []string{"127.0.0.1"}
	return startTestSIPPBX(t, ctx, cfg, nil)
}

// startTestSIPPBX runs a sipPBX with cfg; before (if set) adjusts it before Run.
func startTestSIPPBX(t *testing.T, ctx context.Context, cfg *Config, before func(*sipPBX)) (*sipPBX, chan ARIEvent) {
	t.Helper()
	p, err := newSIPPBX(cfg, zerolog.New(testLogOut))
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan ARIEvent, 16)
	p.emit = func(ev ARIEvent) { events <- ev }
	if before != nil {
		before(p)
	}
	go p.Run(ctx)
	t.Cleanup(func() { p.ua.Close() })
	return p, events
}

func waitEvent(t *testing.T, events chan ARIEvent, typ string) ARIEvent {
	t.Helper()
	select {
	case ev := <-events:
		if ev.Type != typ {
			t.Fatalf("want %s, got %+v", typ, ev)
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatalf("no %s", typ)
	}
	return ARIEvent{}
}

func waitRegistered(t *testing.T, p *sipPBX) {
	t.Helper()
	eventually(t, "registered", func() bool {
		st := p.Status()
		return len(st) == 1 && st[0].Registered
	})
}

// asked: the bridge has asked LiveKit for a call for user to the number; the header livekit-sip's
// INVITE for it has then.
func asked(p *sipPBX, user, number string) sip.Header {
	r := DialRequest{CallID: newCallID(), User: user, To: number, Pickup: strings.HasPrefix(number, "pickup-")}
	p.Expect(r)
	return sip.NewHeader(callIDHeader, r.CallID)
}

func bridgeURI(p *sipPBX, user string) sip.Uri {
	return sip.Uri{Scheme: "sip", User: user, Host: "127.0.0.1", Port: p.advPort}
}

func TestSIPRegisterAndCallIn(t *testing.T) {
	listens := []string{"127.0.0.1", "0.0.0.0"}
	if l, err := net.ListenPacket("udp6", "[::1]:0"); err == nil { // a dual-stack host, as GitHub's runners
		l.Close()
		listens = append(listens, "::")
	}
	for _, listen := range listens {
		t.Run("listen "+listen, func(t *testing.T) { testSIPRegisterAndCallIn(t, listen) })
	}
}

func testSIPRegisterAndCallIn(t *testing.T, listen string) {
	old := keepaliveEvery
	keepaliveEvery = 100 * time.Millisecond
	t.Cleanup(func() { keepaliveEvery = old })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg := &fakeRegistrar{}
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) { reg.serve(p, "201", "s3cret") })
	lk := newPeer(t, ctx, "livekit")
	bctx, stopBridge := context.WithCancel(ctx) // the bridge alone, so the PBX hears it unregister
	p, events := newTestSIPPBX(t, bctx, pbx.port, "s3cret", listen)

	waitRegistered(t, p)
	reg.mu.Lock()
	contact, source := reg.contacts[0], reg.sources[0]
	reg.mu.Unlock()
	if !strings.Contains(contact, "sip:201@127.0.0.1:"+strconv.Itoa(p.advPort)) {
		t.Fatalf("registered contact %q", contact)
	}
	// Behind NAT the PBX only knows where the REGISTER came from: it must be the bridge's own
	// listening socket, or calls sent back there would hit a port nobody reads
	if _, port, _ := net.SplitHostPort(source); port != strconv.Itoa(p.advPort) {
		t.Fatalf("REGISTER came from %s, not from the listening port %d", source, p.advPort)
	}
	eventually(t, "keepalives from the same socket", func() bool {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		return len(reg.keepalives) >= 2 && reg.keepalives[0] == source
	})

	// The PBX calls the account, sending it where the REGISTER came from (rewrite_contact):
	// held, StasisStart [in, 201] with the caller
	from := &sip.FromHeader{DisplayName: "Desk", Address: sip.Uri{Scheme: "sip", User: "4343", Host: "127.0.0.1"}, Params: sip.NewParams()}
	from.Params.Add("tag", sip.GenerateTagN(8))
	to := bridgeURI(p, "201")
	to.Host, _, _ = net.SplitHostPort(source)
	in, err := pbx.dc.Invite(ctx, to, []byte(pbxOffer), from, sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	ev := waitEvent(t, events, "StasisStart")
	if strings.Join(ev.Args, ",") != "in,@u:k" || ev.Channel.Caller.Number != "4343" || ev.Channel.Caller.Name != "Desk" {
		t.Fatalf("call in event: %+v", ev)
	}
	chIn := ev.Channel.ID
	// Listening for the PBX leg's answer before the ring, so its 180 isn't missed
	var ringing bool
	answered := make(chan error, 2)
	go func() {
		answered <- in.WaitAnswer(ctx, sipgo.AnswerOptions{OnResponse: func(res *sip.Response) error {
			if res.StatusCode == 180 {
				ringing = true
			}
			return nil
		}})
	}()
	if err := p.Ring(ctx, chIn); err != nil {
		t.Fatal(err)
	}

	// LiveKit's pickup leg arrives
	out, err := lk.dc.Invite(ctx, bridgeURI(p, "pickup-000042"), []byte(lkOffer), asked(p, "", "pickup-000042"), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	ev = waitEvent(t, events, "StasisStart")
	if strings.Join(ev.Args, ",") != "pickup,000042" {
		t.Fatalf("pickup event: %+v", ev)
	}
	chLK := ev.Channel.ID

	// Joined: each side answered with the other's media address
	go func() { answered <- out.WaitAnswer(ctx, sipgo.AnswerOptions{}) }()
	bridged := make(chan error, 1)
	go func() { _, err := p.Bridge(ctx, chIn, chLK); bridged <- err }()
	for range 2 {
		if err := <-answered; err != nil {
			t.Fatal(err)
		}
	}
	if err := in.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	if err := out.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-bridged; err != nil {
		t.Fatal(err)
	}
	if !ringing {
		t.Error("the PBX never saw 180 Ringing")
	}
	if b := string(in.InviteResponse.Body()); !strings.Contains(b, "c=IN IP4 198.51.100.7") || !strings.Contains(b, "m=audio 10042 ") {
		t.Errorf("the PBX's answer doesn't point at livekit-sip:\n%s", b)
	}
	if b := string(out.InviteResponse.Body()); !strings.Contains(b, "c=IN IP4 192.0.2.10") || !strings.Contains(b, "m=audio 14000 ") {
		t.Errorf("livekit-sip's answer doesn't point at the PBX:\n%s", b)
	}

	// The caller hangs up: StasisEnd for that leg; the bridge then hangs up LiveKit's leg (BYE)
	if err := in.Bye(ctx); err != nil {
		t.Fatal(err)
	}
	if ev := waitEvent(t, events, "StasisEnd"); ev.Channel.ID != chIn {
		t.Fatalf("StasisEnd for %s, want %s", ev.Channel.ID, chIn)
	}
	if err := p.Hangup(ctx, chLK); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lk.byes:
	case <-time.After(5 * time.Second):
		t.Fatal("livekit-sip got no BYE")
	}

	// Shutting down unregisters (Expires: 0)
	stopBridge()
	eventually(t, "unregistered", func() bool {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		return len(reg.expires) > 0 && reg.expires[len(reg.expires)-1] == "0"
	})
}

func TestSIPCallInCancelledAndRejected(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) { (&fakeRegistrar{}).serve(p, "201", "s3cret") })
	p, events := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)

	// Unknown account: 404, no event
	sess, err := pbx.dc.Invite(ctx, bridgeURI(p, "999"), []byte(pbxOffer))
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.WaitAnswer(ctx, sipgo.AnswerOptions{}); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("unknown account: %v", err)
	}

	// The caller gives up while ringing: CANCEL -> StasisEnd
	cctx, ccancel := context.WithCancel(ctx)
	sess, err = pbx.dc.Invite(cctx, bridgeURI(p, "201"), []byte(pbxOffer))
	if err != nil {
		t.Fatal(err)
	}
	ev := waitEvent(t, events, "StasisStart")
	_ = p.Ring(ctx, ev.Channel.ID)
	go func() { _ = sess.WaitAnswer(cctx, sipgo.AnswerOptions{}) }()
	time.Sleep(200 * time.Millisecond)
	ccancel() // WaitAnswer sends CANCEL
	if end := waitEvent(t, events, "StasisEnd"); end.Channel.ID != ev.Channel.ID {
		t.Fatalf("StasisEnd for the wrong leg: %+v", end)
	}

	// Not taken in Element: Continue -> 480 for the PBX
	sess, err = pbx.dc.Invite(ctx, bridgeURI(p, "201"), []byte(pbxOffer))
	if err != nil {
		t.Fatal(err)
	}
	ev = waitEvent(t, events, "StasisStart")
	res := make(chan error, 1)
	go func() { res <- sess.WaitAnswer(ctx, sipgo.AnswerOptions{}) }()
	if err := p.Continue(ctx, ev.Channel.ID); err != nil {
		t.Fatal(err)
	}
	if err := <-res; err == nil || !strings.Contains(err.Error(), "480") {
		t.Fatalf("after Continue the PBX got %v, want 480", err)
	}
}

func TestSIPWrongPassword(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) { (&fakeRegistrar{}).serve(p, "201", "s3cret") })
	p, _ := newTestSIPPBX(t, ctx, pbx.port, "wrong")
	eventually(t, "a registration error", func() bool {
		st := p.Status()
		return len(st) == 1 && strings.Contains(st[0].Error, "wrong username or password")
	})
	if p.Status()[0].Registered {
		t.Fatal("registered with a wrong password")
	}
}

func TestSIPRegisterOverTCP(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg := &fakeRegistrar{}
	pbx := newPeerOn(t, ctx, "pbx", "tcp", func(p *sipPeer) { reg.serve(p, "201", "s3cret") })
	p, _ := newTestSIPPBXOn(t, ctx, pbx.port, "s3cret", "tcp")
	waitRegistered(t, p)
	reg.mu.Lock()
	contact := reg.contacts[0]
	reg.mu.Unlock()
	if !strings.Contains(contact, "transport=tcp") {
		t.Fatalf("TCP account registered contact %q", contact)
	}
}

// fakePBXCalls answers calls placed on it like a PBX: a digest challenge first, then 180 and 200
// with pbxOffer's media; the number "486" is busy. dialled gets each authenticated INVITE.
func fakePBXCalls(peer *sipPeer, user, password string, dialled chan *sip.Request, cancelled chan struct{}) {
	chal := &digest.Challenge{Realm: "pbx", Nonce: "inv1te", Algorithm: "MD5"}
	peer.srv.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
		auth := req.GetHeader("Authorization")
		if auth == nil {
			res := sip.NewResponseFromRequest(req, 401, "Unauthorized", nil)
			res.AppendHeader(sip.NewHeader("WWW-Authenticate", chal.String()))
			_ = tx.Respond(res)
			return
		}
		creds, err := digest.ParseCredentials(auth.Value())
		want, _ := digest.Digest(chal, digest.Options{Method: "INVITE", URI: creds.URI, Username: user, Password: password})
		if err != nil || want == nil || creds.Response != want.Response {
			_ = tx.Respond(sip.NewResponseFromRequest(req, 403, "Forbidden", nil))
			return
		}
		dialled <- req
		d, err := peer.ds.ReadInvite(req, tx)
		if err != nil {
			return
		}
		if req.Recipient.User == "486" {
			_ = d.Respond(486, "Busy Here", nil)
			return
		}
		if req.Recipient.User == "777" { // rings until cancelled
			tx.OnCancel(func(*sip.Request) { cancelled <- struct{}{} })
			_ = d.Respond(180, "Ringing", nil)
			<-tx.Done()
			return
		}
		sdpHdr := sip.NewHeader("Content-Type", "application/sdp")
		switch req.Recipient.User {
		case "183": // early media, then answered
			_ = d.Respond(183, "Session Progress", []byte(pbxOffer), sdpHdr)
			time.Sleep(300 * time.Millisecond)
			_ = d.RespondSDP([]byte(pbxOffer))
			return
		case "183486": // early media ("the number is busy"), then busy
			_ = d.Respond(183, "Session Progress", []byte(pbxOffer), sdpHdr)
			time.Sleep(300 * time.Millisecond)
			_ = d.Respond(486, "Busy Here", nil)
			return
		case "183777": // early media until cancelled
			tx.OnCancel(func(*sip.Request) { cancelled <- struct{}{} })
			_ = d.Respond(183, "Session Progress", []byte(pbxOffer), sdpHdr)
			<-tx.Done()
			return
		case "savp": // SRTP required: only RTP/SAVP is acceptable
			if !strings.Contains(string(req.Body()), "RTP/SAVP") {
				_ = d.Respond(488, "Not Acceptable Here", nil)
				return
			}
		}
		_ = d.Respond(180, "Ringing", nil)
		time.Sleep(50 * time.Millisecond)
		_ = d.RespondSDP([]byte(pbxOffer))
	})
}

func TestSIPCallOut(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg := &fakeRegistrar{}
	dialled, cancelled := make(chan *sip.Request, 4), make(chan struct{}, 1)
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) {
		reg.serve(p, "201", "s3cret")
		fakePBXCalls(p, "201", "s3cret", dialled, cancelled)
	})
	lk := newPeer(t, ctx, "livekit")
	p, _ := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)

	// LiveKit places a call to 5551234 for the Matrix user
	// livekit-sip offers SRTP (its trunk's media_encryption ALLOW); over UDP the keys are left out
	out, err := lk.dc.Invite(ctx, bridgeURI(p, "5551234"), []byte(lkOfferSRTP), asked(p, "@u:k", "5551234"), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	var ringing bool
	if err := out.WaitAnswer(ctx, sipgo.AnswerOptions{OnResponse: func(r *sip.Response) error {
		ringing = ringing || r.StatusCode == 180
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	if err := out.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	req := <-dialled
	// The PBX saw a call from the account to the number, with livekit-sip's offer without its keys
	if req.Recipient.User != "5551234" || req.From().Address.User != "201" || string(req.Body()) != string(offerToPBX([]byte(lkOfferSRTP), false)) {
		t.Fatalf("PBX got %s from %s, body:\n%s", req.Recipient.String(), req.From().Address.String(), req.Body())
	}
	if !ringing {
		t.Error("livekit-sip never saw 180 Ringing")
	}
	if string(out.InviteResponse.Body()) != pbxOffer {
		t.Errorf("livekit-sip got another answer than the PBX's:\n%s", out.InviteResponse.Body())
	}

	// LiveKit hangs up: the PBX gets BYE
	if err := out.Bye(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-pbx.byes:
	case <-time.After(5 * time.Second):
		t.Fatal("the PBX got no BYE")
	}

	// Busy: the PBX's 486 reaches livekit-sip
	busy, err := lk.dc.Invite(ctx, bridgeURI(p, "486"), []byte(lkOffer), asked(p, "@u:k", "486"), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	if err := busy.WaitAnswer(ctx, sipgo.AnswerOptions{}); err == nil || !strings.Contains(err.Error(), "486") {
		t.Fatalf("busy call: %v, want 486", err)
	}
	<-dialled

	// LiveKit gives up while the phone rings (the user left): the PBX's call is cancelled
	cctx, ccancel := context.WithCancel(ctx)
	ring, err := lk.dc.Invite(cctx, bridgeURI(p, "777"), []byte(lkOffer), asked(p, "@u:k", "777"), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = ring.WaitAnswer(cctx, sipgo.AnswerOptions{}) }()
	<-dialled
	time.Sleep(100 * time.Millisecond)
	ccancel() // WaitAnswer sends CANCEL
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the PBX's ringing call wasn't cancelled")
	}

	// No account for the user: refused, nothing dialled
	nobody, err := lk.dc.Invite(ctx, bridgeURI(p, "5551234"), []byte(lkOffer), asked(p, "@nobody:k", "5551234"))
	if err != nil {
		t.Fatal(err)
	}
	if err := nobody.WaitAnswer(ctx, sipgo.AnswerOptions{}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("user without an account: %v, want 403", err)
	}
}

// livekit-sip hanging up as it answers: sipgo reads each request in its own goroutine, so its BYE
// can be read before its ACK (TestSIPCallOut hit that now and then). Here the BYE is sent with no
// ACK at all: the call is still ended on the PBX, not mistaken for an answer livekit-sip refused.
func TestSIPCallOutByeBeforeAck(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg := &fakeRegistrar{}
	dialled, cancelled := make(chan *sip.Request, 4), make(chan struct{}, 1)
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) {
		reg.serve(p, "201", "s3cret")
		fakePBXCalls(p, "201", "s3cret", dialled, cancelled)
	})
	lk := newPeer(t, ctx, "livekit")
	p, _ := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)

	out, err := lk.dc.Invite(ctx, bridgeURI(p, "5551234"), []byte(lkOffer), asked(p, "@u:k", "5551234"), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	if err := out.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatal(err)
	}
	<-dialled
	// out.Bye refuses an unconfirmed dialog: the BYE goes through the dialog as a plain request
	res, err := out.Do(ctx, sip.NewRequest(sip.BYE, out.InviteResponse.Contact().Address))
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("BYE: %v %v", res, err)
	}
	select {
	case <-pbx.byes:
	case <-time.After(5 * time.Second):
		t.Fatal("the PBX got no BYE")
	}
	select {
	case <-lk.byes:
		t.Error("the bridge hung up on livekit-sip, which had hung up already")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestSIPCallOutPBXHangsUp(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dialled := make(chan *sip.Request, 2)
	var pbxCall *sipgo.DialogServerSession
	var mu sync.Mutex
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) {
		(&fakeRegistrar{}).serve(p, "201", "s3cret")
		chal := &digest.Challenge{Realm: "pbx", Nonce: "n", Algorithm: "MD5"}
		p.srv.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
			if req.GetHeader("Authorization") == nil {
				res := sip.NewResponseFromRequest(req, 401, "Unauthorized", nil)
				res.AppendHeader(sip.NewHeader("WWW-Authenticate", chal.String()))
				_ = tx.Respond(res)
				return
			}
			d, _ := p.ds.ReadInvite(req, tx)
			mu.Lock()
			pbxCall = d
			mu.Unlock()
			dialled <- req
			_ = d.RespondSDP([]byte(pbxOffer))
		})
	})
	lk := newPeer(t, ctx, "livekit")
	p, _ := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)
	out, err := lk.dc.Invite(ctx, bridgeURI(p, "5551234"), []byte(lkOffer), asked(p, "@u:k", "5551234"))
	if err != nil {
		t.Fatal(err)
	}
	if err := out.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = out.Ack(ctx)
	<-dialled
	time.Sleep(200 * time.Millisecond) // the bridge has answered livekit-sip and got its ACK
	mu.Lock()
	d := pbxCall
	mu.Unlock()
	if err := d.Bye(ctx); err != nil { // the far end hangs up
		t.Fatal(err)
	}
	select {
	case <-lk.byes:
	case <-time.After(5 * time.Second):
		t.Fatal("livekit-sip got no BYE")
	}
}

var testLogOut io.Writer = io.Discard

func TestSIPLogin(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg := &fakeRegistrar{}
	dialled := make(chan *sip.Request, 2)
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) {
		reg.serve(p, "201", "s3cret")
		reg.serve(p, "301", "v3ry")
		fakePBXCalls(p, "301", "v3ry", dialled, make(chan struct{}, 1))
	})
	lk := newPeer(t, ctx, "livekit")
	p, _ := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)
	server := "127.0.0.1:" + strconv.Itoa(pbx.port)

	// A configured user can't add a login
	if _, err := p.Login(ctx, "@u:k", server, "udp", "301", "v3ry"); err == nil || !strings.Contains(err.Error(), "administrator") {
		t.Fatalf("login for a configured user: %v", err)
	}
	// A wrong password: refused, nothing left behind
	if _, err := p.Login(ctx, "@v:k", server, "udp", "301", "nope"); err == nil || !strings.Contains(err.Error(), "wrong username or password") {
		t.Fatalf("wrong password: %v", err)
	}
	if p.HasLogin("@v:k") {
		t.Fatal("a failed login stayed")
	}

	// The right one: registered, and what's kept is HA1 for the server's realm, not the password
	cred, err := p.Login(ctx, "@v:k", server, "udp", "301", "v3ry")
	if err != nil {
		t.Fatal(err)
	}
	if cred.Password != "" || cred.HA1 == "" || cred.Realm != "pbx" || cred.Algorithm != "MD5" {
		t.Fatalf("kept credential: %+v", cred)
	}
	st, ok, conf := p.StatusOf("@v:k")
	if !ok || conf || !st.Registered {
		t.Fatalf("status after login: %+v %v %v", st, ok, conf)
	}
	reg.mu.Lock()
	last := reg.contacts[len(reg.contacts)-1]
	reg.mu.Unlock()
	if !strings.Contains(last, "sip:"+loginContact("@v:k", "127.0.0.1", "301")+"@") {
		t.Fatalf("login's contact %q", last)
	}

	// Registering again works with HA1 alone (as every refresh and every restart does)
	a := p.loginOf("@v:k")
	a.mu.Lock()
	if a.cred.Password != "" {
		t.Fatal("the running account still holds the password")
	}
	a.mu.Unlock()
	cseq := uint32(100)
	if _, err := p.register(ctx, a, sip.CallIDHeader("again"), "t", &cseq, 60); err != nil {
		t.Fatalf("re-register with HA1: %v", err)
	}

	// A call out from the login: the PBX's INVITE challenge answered with HA1 too
	out, err := lk.dc.Invite(ctx, bridgeURI(p, "5551234"), []byte(lkOffer), asked(p, "@v:k", "5551234"), sip.NewHeader("Content-Type", "application/sdp"))
	if err != nil {
		t.Fatal(err)
	}
	if err := out.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatalf("call out with HA1: %v", err)
	}
	_ = out.Ack(ctx)
	if req := <-dialled; req.From().Address.User != "301" {
		t.Fatalf("call out from %s", req.From().Address.String())
	}
	_ = out.Bye(ctx)

	// Logout: unregistered (Expires: 0), gone
	if !p.Logout("@v:k") || p.HasLogin("@v:k") {
		t.Fatal("logout")
	}
	reg.mu.Lock()
	lastExp := reg.expires[len(reg.expires)-1]
	reg.mu.Unlock()
	if lastExp != "0" {
		t.Fatalf("no unregister on logout, last Expires %s", lastExp)
	}
	if p.Logout("@v:k") {
		t.Fatal("logout twice")
	}
}

func TestSIPCallOutEarlyMedia(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg := &fakeRegistrar{}
	dialled, cancelled := make(chan *sip.Request, 8), make(chan struct{}, 1)
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) {
		reg.serve(p, "201", "s3cret")
		fakePBXCalls(p, "201", "s3cret", dialled, cancelled)
	})
	lk := newPeer(t, ctx, "livekit")
	p, _ := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)
	sdpHdr := sip.NewHeader("Content-Type", "application/sdp")

	// 183 with SDP: livekit-sip's leg is answered with it at once, before the PBX answers
	start := time.Now()
	out, err := lk.dc.Invite(ctx, bridgeURI(p, "183"), []byte(lkOffer), asked(p, "@u:k", "183"), sdpHdr)
	if err != nil {
		t.Fatal(err)
	}
	if err := out.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 250*time.Millisecond || string(out.InviteResponse.Body()) != pbxOffer {
		t.Fatalf("answered after %v with:\n%s", time.Since(start), out.InviteResponse.Body())
	}
	_ = out.Ack(ctx)
	<-dialled
	// The PBX answers (300 ms later); then livekit-sip hangs up: the PBX gets BYE
	eventually(t, "the PBX's answer", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		oc := p.outs[out.ID]
		return oc != nil && oc.pbx != nil
	})
	if err := out.Bye(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-pbx.byes:
	case <-time.After(5 * time.Second):
		t.Fatal("the PBX got no BYE")
	}

	// Early media, then busy: livekit-sip's answered leg is hung up
	busy, err := lk.dc.Invite(ctx, bridgeURI(p, "183486"), []byte(lkOffer), asked(p, "@u:k", "183486"), sdpHdr)
	if err != nil {
		t.Fatal(err)
	}
	if err := busy.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = busy.Ack(ctx)
	<-dialled
	select {
	case <-lk.byes:
	case <-time.After(5 * time.Second):
		t.Fatal("livekit-sip's leg wasn't hung up after the PBX's 486")
	}

	// Early media, then livekit-sip hangs up: the PBX's INVITE is cancelled
	early, err := lk.dc.Invite(ctx, bridgeURI(p, "183777"), []byte(lkOffer), asked(p, "@u:k", "183777"), sdpHdr)
	if err != nil {
		t.Fatal(err)
	}
	if err := early.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = early.Ack(ctx)
	<-dialled
	if err := early.Bye(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the PBX's INVITE wasn't cancelled")
	}
}

// A login that fails leaves the user's earlier one alone; one that works takes its place.
func TestSIPSecondLogin(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg := &fakeRegistrar{}
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) {
		reg.serve(p, "201", "s3cret")
		reg.serve(p, "301", "v3ry")
		reg.serve(p, "302", "l0ng")
	})
	p, events := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)
	server := "127.0.0.1:" + strconv.Itoa(pbx.port)
	if _, err := p.Login(ctx, "@v:k", server, "udp", "301", "v3ry"); err != nil {
		t.Fatal(err)
	}
	registrations := func(contact string) (last string, unregistered int) {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		for i, c := range reg.contacts {
			if strings.Contains(c, contact) {
				last = reg.expires[i]
				if last == "0" {
					unregistered++
				}
			}
		}
		return last, unregistered
	}
	first := loginContact("@v:k", "127.0.0.1", "301")
	works := func(what, contact string) {
		t.Helper()
		if st, ok, _ := p.StatusOf("@v:k"); !ok || !st.Registered {
			t.Fatalf("%s: status %+v", what, st)
		}
		if last, _ := registrations(contact); last != "60" {
			t.Fatalf("%s: the last REGISTER for it had Expires %q", what, last)
		}
		sess, err := pbx.dc.Invite(ctx, bridgeURI(p, contact), []byte(pbxOffer))
		if err != nil {
			t.Fatal(err)
		}
		ev := waitEvent(t, events, "StasisStart")
		if strings.Join(ev.Args, ",") != "in,@v:k" {
			t.Fatalf("%s: %v", what, ev.Args)
		}
		go func() { _ = sess.WaitAnswer(ctx, sipgo.AnswerOptions{}) }()
		_ = p.Continue(ctx, ev.Channel.ID)
	}
	works("first login", first)

	// The same account with a wrong password, and another one
	for _, username := range []string{"301", "302"} {
		if _, err := p.Login(ctx, "@v:k", server, "udp", username, "typo"); err == nil {
			t.Fatal("a wrong password was accepted")
		}
		works("after a failed login as "+username, first)
	}
	// The same account again: its registration isn't taken away by the old one stopping
	if _, err := p.Login(ctx, "@v:k", server, "udp", "301", "v3ry"); err != nil {
		t.Fatal(err)
	}
	works("same account again", first)
	if _, n := registrations(first); n != 0 {
		t.Fatalf("unregistered %d times", n)
	}
	// Another account: the first is unregistered
	if _, err := p.Login(ctx, "@v:k", server, "udp", "302", "l0ng"); err != nil {
		t.Fatal(err)
	}
	works("another account", loginContact("@v:k", "127.0.0.1", "302"))
	if last, _ := registrations(first); last != "0" || len(p.accountsOf("@v:k")) != 1 {
		t.Fatalf("the earlier account is still there (last Expires %s, %d accounts)", last, len(p.accountsOf("@v:k")))
	}
}

func status(t *testing.T, ctx context.Context, from *sipPeer, to sip.Uri, headers ...sip.Header) int {
	t.Helper()
	sess, err := from.dc.Invite(ctx, to, []byte(lkOffer), append(headers, sip.NewHeader("Content-Type", "application/sdp"))...)
	if err != nil {
		t.Fatal(err)
	}
	res := dialogResponse(sess.WaitAnswer(ctx, sipgo.AnswerOptions{}))
	if res == nil {
		return 200
	}
	return res.StatusCode
}

// Coming from livekit-sip's address isn't enough: the bridge must have asked for that very call.
func TestSIPInvitesNotAskedFor(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dialled := make(chan *sip.Request, 4)
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) {
		(&fakeRegistrar{}).serve(p, "201", "s3cret")
		fakePBXCalls(p, "201", "s3cret", dialled, make(chan struct{}, 1))
	})
	lk := newPeer(t, ctx, "livekit")
	p, events := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)
	call := asked(p, "@u:k", "5551234")
	for name, h := range map[string]sip.Header{
		"a made-up call":              sip.NewHeader(callIDHeader, "0123456789abcdef"),
		"an asked call, other number": call,
	} {
		if got := status(t, ctx, lk, bridgeURI(p, "900123"), h); got != 403 {
			t.Errorf("%s: %d, want 403", name, got)
		}
	}
	if got := status(t, ctx, lk, bridgeURI(p, "900123"), sip.NewHeader("X-Matrix-User", "@u:k")); got != 404 {
		t.Errorf("only a user's name: %d, want 404", got)
	}
	if got := status(t, ctx, lk, bridgeURI(p, "pickup-000042")); got != 403 {
		t.Errorf("a pickup nobody asked for: %d, want 403", got)
	}
	select {
	case r := <-dialled:
		t.Fatalf("dialled %s", r.Recipient.String())
	case ev := <-events:
		t.Fatalf("event %+v", ev)
	default:
	}
	if got := status(t, ctx, lk, bridgeURI(p, "5551234"), call); got != 200 {
		t.Fatalf("the call asked for: %d", got)
	}
	if got := status(t, ctx, lk, bridgeURI(p, "5551234"), call); got != 403 {
		t.Fatalf("the same once more: %d, want 403", got)
	}
	// An account called from an address that isn't its server looks like one that doesn't exist
	for _, a := range p.accountsOf("@u:k") {
		a.mu.Lock()
		a.ips = map[string]bool{"192.0.2.1": true}
		a.mu.Unlock()
	}
	known, unknown := status(t, ctx, pbx, bridgeURI(p, "201")), status(t, ctx, pbx, bridgeURI(p, "999"))
	if known != 404 || unknown != 404 {
		t.Fatalf("known account %d, unknown %d", known, unknown)
	}
}

func TestTrunkFrom(t *testing.T) {
	n, err := parseNetworks([]string{"192.0.2.7", "10.1.0.0/16", "2001:db8::/32"})
	if err != nil {
		t.Fatal(err)
	}
	p := &sipPBX{trunk: n}
	for src, want := range map[string]bool{"192.0.2.7": true, "::ffff:192.0.2.7": true, "192.0.2.8": false, "10.1.200.3": true, "10.2.0.1": false, "2001:db8::5": true, "": false} {
		if got := p.fromTrunk(src); got != want {
			t.Errorf("%q: %v, want %v", src, got, want)
		}
	}
	for _, bad := range []string{"livekit-sip", "192.0.2.7:5060", "10.0.0.0/99", ""} {
		if _, err := parseNetworks([]string{bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Calls LiveKit doesn't hang up are hung up by the bridge, on both sides; a PBX that challenges
// the BYE gets its answer.
func TestSIPBridgeHangsUp(t *testing.T) {
	old := hangUpAfter
	hangUpAfter = 100 * time.Millisecond
	t.Cleanup(func() { hangUpAfter = old })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dialled, cancelled, byes := make(chan *sip.Request, 4), make(chan struct{}, 1), make(chan bool, 4)
	pbx := newPeer(t, ctx, "pbx", func(p *sipPeer) {
		(&fakeRegistrar{}).serve(p, "201", "s3cret")
		fakePBXCalls(p, "201", "s3cret", dialled, cancelled)
		chal := &digest.Challenge{Realm: "pbx", Nonce: "bye", Algorithm: "MD5"}
		p.srv.OnBye(func(req *sip.Request, tx sip.ServerTransaction) {
			if req.GetHeader("Authorization") == nil {
				res := sip.NewResponseFromRequest(req, 401, "Unauthorized", nil)
				res.AppendHeader(sip.NewHeader("WWW-Authenticate", chal.String()))
				_ = tx.Respond(res)
				return
			}
			creds, err := digest.ParseCredentials(req.GetHeader("Authorization").Value())
			want, _ := digest.Digest(chal, digest.Options{Method: "BYE", URI: creds.URI, Username: "201", Password: "s3cret"})
			byes <- err == nil && want != nil && creds.Response == want.Response
			_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
		})
	})
	lk := newPeer(t, ctx, "livekit")
	p, _ := newTestSIPPBX(t, ctx, pbx.port, "s3cret")
	waitRegistered(t, p)

	answered := func() string {
		h := asked(p, "@u:k", "5551234")
		out, err := lk.dc.Invite(ctx, bridgeURI(p, "5551234"), []byte(lkOffer), h, sip.NewHeader("Content-Type", "application/sdp"))
		if err != nil {
			t.Fatal(err)
		}
		if err := out.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
			t.Fatal(err)
		}
		_ = out.Ack(ctx)
		return h.Value()
	}
	hungUp := func(what string) {
		t.Helper()
		select {
		case ok := <-byes:
			if !ok {
				t.Fatalf("%s: the BYE's credentials are wrong", what)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the PBX got no BYE", what)
		}
		select {
		case <-lk.byes:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: livekit-sip got no BYE", what)
		}
	}
	p.EndCallOut("another call") // nothing to do
	p.EndCallOut(answered())
	hungUp("EndCallOut")

	answered()
	ringing := make(chan int, 1)
	h := asked(p, "@u:k", "777") // rings until cancelled
	go func() { ringing <- status(t, ctx, lk, bridgeURI(p, "777"), h) }()
	for range 3 {
		<-dialled
	}
	time.Sleep(50 * time.Millisecond)
	actx, acancel := context.WithTimeout(ctx, 5*time.Second)
	defer acancel()
	p.HangUpAll(actx)
	if actx.Err() != nil {
		t.Fatal("HangUpAll didn't finish")
	}
	hungUp("HangUpAll")
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the ringing call wasn't cancelled")
	}
	if got := <-ringing; got != 480 {
		t.Fatalf("livekit-sip's ringing call got %d, want 480", got)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.calling)+len(p.outs)+len(p.expected) != 0 {
		t.Fatalf("left over: %v %v %v", p.calling, p.outs, p.expected)
	}
}
