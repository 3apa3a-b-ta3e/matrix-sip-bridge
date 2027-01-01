package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
)

// sipPBX is registration mode's side of the PBX (docs/REGISTRATION.md): the bridge registers each
// user's SIP account and is a signalling-only B2BUA for calls in. It implements PBX for the call
// logic in inbound.go, like the ARI client does:
//
//   - an INVITE from the PBX to an account's contact is a call in (StasisStart [in, <extension>]);
//     Ring answers 180, Continue 480 (the PBX then does what it does for an unanswered phone)
//   - an INVITE from livekit-sip (sip.trunk_from) to <pickup_prefix><n> is LiveKit's pickup leg
//     (StasisStart [pickup, <n>])
//   - Bridge answers both legs at once, each with the other's media address (joinSDP), so the audio
//     flows between the PBX and livekit-sip directly
//   - CANCEL or BYE from either side: StasisEnd for that leg; Hangup sends BYE (or a final error
//     response to a leg not answered yet)
type sipPBX struct {
	cfg     *Config
	log     zerolog.Logger
	ua      *sipgo.UserAgent
	srv     *sipgo.Server
	cli     *sipgo.Client // TCP, and requests within calls: rport, connections reused
	udpCli  *sipgo.Client // REGISTER and keepalives over UDP: from the listening socket (set by Run)
	dua     *sipgo.DialogUA
	dcTCP   *sipgo.DialogClientCache // calls out over TCP accounts (and in-call requests)
	dcUDP   *sipgo.DialogClientCache // calls out over UDP accounts: from the listening socket (set by Run)
	emit    func(ARIEvent)
	advHost string
	advPort int
	trunk   []netip.Prefix // livekit-sip's addresses
	// callsFrom: where else calls in come from, besides the accounts' servers (sip.calls_from)
	callsFrom []netip.Prefix
	every     time.Duration // keepalive interval

	mu       sync.Mutex
	legs     map[string]*sipLeg           // by channel ID (the dialog's ID)
	outs     map[string]*outCall          // calls out, by both legs' dialog IDs
	calling  map[*outCall]bool            // all calls out, answered or not
	expected map[string]DialRequest       // calls the bridge asked LiveKit for, by CallID, until their INVITE comes
	acks     map[string]chan *sip.Request // re-INVITEs waiting for their ACK (ackKey)
	accounts map[string]*sipAccount       // by contact user: what the PBX calls back
	trials   map[string]*sipAccount       // logins being tried, by Matrix user (siplogin.go)
	resolve  func(ctx context.Context, host string) ([]string, error)
	// resolveSRV is net.Resolver's LookupSRV: sorted by priority, and at random by weight
	resolveSRV func(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
	runCtx     context.Context // set by Run once the listeners are up; accounts run under it
	allowed    []string        // servers_allowed: checked again whenever a login's server is looked up
	wg         sync.WaitGroup  // the accounts' loops

	// A registration that fails is retried after retryFirst, then after twice as long each time, up
	// to retryMost. The user hears of it once it has been failing for alarmAfter: a PBX that restarts,
	// or a short network failure, is none of their business
	retryFirst, retryMost, alarmAfter time.Duration

	// onStatus hears when an account's registration starts or stops working (the bot tells the
	// user); called without p.mu held
	onStatus func(user string, ok bool, why string)
	// onRefused hears once per login of a call in for it that came from an address it isn't taken from
	onRefused func(user, from string)
}

type sipLeg struct {
	id       string
	d        *sipgo.DialogServerSession
	offer    []byte        // empty: a late offer, the answer in the ACK has the PBX's audio
	ackSDP   []byte        // that answer (sipPBX.mu held)
	secure   bool          // the PBX's call in came over TLS: its SDP (and SRTP keys) was encrypted
	answered bool          // a 2xx is being or was sent
	pickup   bool          // livekit-sip's leg, not the PBX's
	account  *sipAccount   // the PBX's leg: the account called
	media    *media        // once joined: both legs, for requests within them
	final    chan struct{} // closed once a final response went out
	once     sync.Once
}

func (l *sipLeg) finish() { l.once.Do(func() { close(l.final) }) }

type sipAccount struct {
	user      string // the Matrix user
	contact   string // the user part of our Contact: how the PBX's calls find this account
	username  string // the account at the server
	transport string // udp, tcp, tls
	host      string
	port      int
	srv       bool // given without a port: SRV records are looked up (sipserver.go)
	fromLogin bool // made through the bot (else from the config)
	// replaced: another account took over its contact, so it doesn't unregister when it stops
	replaced atomic.Bool

	cancel      context.CancelFunc // stops its loops: it unregisters
	done        chan struct{}      // closed when its registration loop has ended
	again       chan string        // register now, and why (registerAgain)
	registering atomic.Bool        // a REGISTER is under way
	first       chan error         // its first registration's result (a login waits for it)

	mu       sync.Mutex
	cred     SIPCred
	realm    string          // what the server's last challenge asked for
	algo     string          //
	ips      map[string]bool // the server's addresses: calls in are accepted from these only
	dests    []string        // where requests can go, in the order to try
	dest     int             // the one that is used
	viaSRV   bool            // dests come from SRV records
	refused  bool            // onRefused has been told
	ok       bool
	lastErr  string
	until    time.Time
	resolved time.Time
	expires  int // the lifetime to ask for, if the server wanted a longer one than sip.expires
	// The TCP or TLS connection that the last REGISTER went over, and its remote address
	conn     sip.Connection
	connAddr string
}

func (a *sipAccount) name() string { return a.username + "@" + a.host }

// splitServer parses "host", "host:port" or "[v6]:port" (port default 5060, 5061 for TLS).
func splitServer(server, transport string) (string, int, error) {
	host, port := server, 5060
	if transport == "tls" {
		port = 5061
	}
	if h, ps, err := net.SplitHostPort(server); err == nil {
		n, err := strconv.Atoi(ps)
		if err != nil || n < 1 || n > 65535 {
			return "", 0, fmt.Errorf("bad port in %q", server)
		}
		host, port = h, n
	}
	if host == "" || strings.ContainsAny(host, " /@;") {
		return "", 0, fmt.Errorf("not a host name or address: %q", server)
	}
	return host, port, nil
}

// RegStatus is one account's registration, for logs and the bot's status command.
type RegStatus struct {
	User, Account string
	Registered    bool
	Until         time.Time
	Error         string
}

func newSIPPBX(cfg *Config, log zerolog.Logger) (*sipPBX, error) {
	advHost, advPortS, _ := net.SplitHostPort(cfg.SIP.Advertise)
	advPort, _ := strconv.Atoi(advPortS)
	// Like a softphone behind NAT: requests leave from the listening socket (UDP) or over a
	// connection that is reused (TCP), with rport, so the PBX can send calls back the way the
	// REGISTER came, whatever NAT is in between; keepalives hold that path open
	tlsConf, err := sipTLSConfig(cfg.SIP.TLSCA, cfg.SIP.TLSInsecure)
	if err != nil {
		return nil, err
	}
	tlsConf.VerifyConnection = tlsReport(log)
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("matrix-sip-bridge"), sipgo.WithUserAgentHostname(advHost),
		sipgo.WithUserAgenTLSConfig(tlsConf),
		sipgo.WithUserAgentTransportLayerOptions(sip.WithTransportLayerConnectionReuse(true)))
	if err != nil {
		return nil, err
	}
	srv, err := sipgo.NewServer(ua)
	if err != nil {
		return nil, err
	}
	cli, err := sipgo.NewClient(ua, sipgo.WithClientHostname(advHost), sipgo.WithClientPort(advPort), sipgo.WithClientNAT())
	if err != nil {
		return nil, err
	}
	p := &sipPBX{cfg: cfg, log: log, ua: ua, srv: srv, cli: cli, advHost: advHost, advPort: advPort,
		every: keepaliveEvery, retryFirst: 5 * time.Second, retryMost: 5 * time.Minute, alarmAfter: time.Minute,
		onStatus: func(string, bool, string) {}, onRefused: func(string, string) {}, allowed: cfg.ServersAllowed,
		legs: map[string]*sipLeg{}, outs: map[string]*outCall{}, calling: map[*outCall]bool{},
		expected: map[string]DialRequest{}, acks: map[string]chan *sip.Request{},
		accounts: map[string]*sipAccount{}, trials: map[string]*sipAccount{},
		resolve: net.DefaultResolver.LookupHost, resolveSRV: net.DefaultResolver.LookupSRV}
	p.dua = &sipgo.DialogUA{Client: cli, ContactHDR: sip.ContactHeader{
		Address: sip.Uri{Scheme: "sip", User: "matrix-sip-bridge", Host: advHost, Port: advPort}}}
	p.dcTCP = sipgo.NewDialogClientCache(cli, p.dua.ContactHDR)
	if p.trunk, err = parseNetworks(cfg.SIP.TrunkFrom); err != nil {
		return nil, fmt.Errorf("sip.trunk_from: %w", err)
	}
	if p.callsFrom, err = parseNetworks(cfg.SIP.CallsFrom); err != nil {
		return nil, fmt.Errorf("sip.calls_from: %w", err)
	}
	for user, u := range cfg.Users {
		if u.Register == nil {
			continue
		}
		host, port, err := splitServer(u.Register.Server, u.Register.Transport)
		if err != nil {
			return nil, fmt.Errorf("users.%s.register.server: %w", user, err)
		}
		p.accounts[u.Register.Username] = &sipAccount{user: user, contact: u.Register.Username,
			username: u.Register.Username, transport: u.Register.Transport, host: host, port: port, srv: wantsSRV(u.Register.Server),
			cred: SIPCred{Username: u.Register.Username, Password: u.Register.password}}
	}
	srv.OnInvite(p.guard("INVITE", p.onInvite))
	srv.OnAck(p.guard("ACK", p.onAck))
	srv.OnBye(p.guard("BYE", p.onBye))
	srv.OnUpdate(p.guard("UPDATE", p.onReoffer))
	ok := func(req *sip.Request, tx sip.ServerTransaction) {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
	}
	srv.OnOptions(ok)
	// PBXs send NOTIFY to registered contacts (message waiting, unsolicited): acknowledged, unused
	srv.OnNotify(ok)
	return p, nil
}

// Run listens (UDP and TCP on sip.listen) and keeps the accounts registered until ctx ends; then
// it unregisters them.
func (p *sipPBX) Run(ctx context.Context) {
	// The listeners outlive ctx until the accounts have unregistered (their replies arrive there)
	lctx, stop := context.WithCancel(context.Background())
	defer stop()
	fail := func(err error) {
		p.log.Error().Err(err).Str("listen", p.cfg.SIP.Listen).Msg("SIP listener failed: not registering")
		<-ctx.Done()
	}
	// UDP: opened here, so the REGISTERs can leave from this very socket. Its own address names it
	// in sipgo's pool ("0.0.0.0" may be "[::]" on a dual-stack host)
	uaddr, err := net.ResolveUDPAddr("udp", p.cfg.SIP.Listen)
	if err != nil {
		fail(err)
		return
	}
	udp, err := net.ListenUDP("udp", uaddr)
	if err != nil {
		fail(err)
		return
	}
	go func() { <-lctx.Done(); _ = udp.Close() }()
	laddr := udp.LocalAddr().String()
	if p.udpCli, err = sipgo.NewClient(p.ua, sipgo.WithClientHostname(p.advHost), sipgo.WithClientPort(p.advPort),
		sipgo.WithClientNAT(), sipgo.WithClientConnectionAddr(laddr)); err != nil {
		fail(err)
		return
	}
	p.dcUDP = sipgo.NewDialogClientCache(p.udpCli, p.dua.ContactHDR)
	go func() { _ = p.srv.ServeUDP(udp) }()
	tcpReady, tcpFailed := make(chan struct{}, 1), make(chan error, 1)
	//lint:ignore SA1029 the key is sipgo's
	tctx := context.WithValue(lctx, sipgo.ListenReadyCtxKey, sipgo.ListenReadyFuncCtxValue(func(string, string) { tcpReady <- struct{}{} }))
	go func() {
		if err := p.srv.ListenAndServe(tctx, "tcp", p.cfg.SIP.Listen); err != nil && lctx.Err() == nil {
			tcpFailed <- err
		}
	}()
	select {
	case <-tcpReady:
	case err := <-tcpFailed:
		fail(err)
		return
	case <-time.After(10 * time.Second):
		fail(fmt.Errorf("TCP listener not ready after 10 s"))
		return
	}
	// Registering before the UDP socket is in the transport's pool would make sipgo bind a second
	// socket to the same port
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if c, _ := p.ua.TransportLayer().GetConnection("udp", laddr); c != nil {
			break
		}
	}
	p.mu.Lock()
	p.runCtx = ctx
	for _, a := range p.accounts {
		p.startLocked(a)
	}
	p.mu.Unlock()
	<-ctx.Done()
	p.wg.Wait() // the accounts have unregistered
}

// startLocked runs an account's registration, keepalive and watch over its connection (p.mu held, Run's context set).
func (p *sipPBX) startLocked(a *sipAccount) {
	actx, cancel := context.WithCancel(p.runCtx)
	a.cancel, a.done, a.again = cancel, make(chan struct{}), make(chan string, 1)
	p.wg.Add(2)
	go func() { defer p.wg.Done(); defer close(a.done); p.registerLoop(actx, a) }()
	go func() { defer p.wg.Done(); p.keepalive(actx, a) }()
	if a.transport != "udp" {
		p.wg.Go(func() { p.watchConnection(actx, a) })
	}
}

// addAccount adds an account and starts registering it (at once if Run is up, else when it is).
func (p *sipPBX) addAccount(a *sipAccount) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.accounts[a.contact] != nil {
		return fmt.Errorf("an account with contact %s exists already", a.contact)
	}
	p.accounts[a.contact] = a
	if p.runCtx != nil {
		p.startLocked(a)
	}
	return nil
}

// removeAccount stops an account; it returns once the account has unregistered.
func (p *sipPBX) removeAccount(a *sipAccount) {
	p.mu.Lock()
	if p.accounts[a.contact] == a {
		delete(p.accounts, a.contact)
	}
	p.mu.Unlock()
	if a.cancel != nil {
		a.cancel()
		<-a.done
	}
}

// accountsOf lists a Matrix user's accounts.
func (p *sipPBX) accountsOf(user string) []*sipAccount {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*sipAccount
	for _, a := range p.accounts {
		if a.user == user {
			out = append(out, a)
		}
	}
	return out
}

// Status lists the accounts' registrations.
func (p *sipPBX) Status() []RegStatus {
	p.mu.Lock()
	accounts := make([]*sipAccount, 0, len(p.accounts))
	for _, a := range p.accounts {
		accounts = append(accounts, a)
	}
	p.mu.Unlock()
	var out []RegStatus
	for _, a := range accounts {
		out = append(out, a.status())
	}
	return out
}

func (a *sipAccount) status() RegStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	return RegStatus{User: a.user, Account: a.name(), Registered: a.ok && time.Now().Before(a.until),
		Until: a.until, Error: a.lastErr}
}

func (p *sipPBX) registerLoop(ctx context.Context, a *sipAccount) {
	log := p.log.With().Str("account", a.name()).Str("user", a.user).Logger()
	callID := sip.CallIDHeader(uuid.NewString())
	tag := sip.GenerateTagN(16)
	cseq := uint32(1)
	backoff := p.retryFirst
	wasOK, told := false, false
	var failing time.Time // since when; zero: it isn't
	for {
		a.registering.Store(true)
		got, err := p.registerAnywhere(ctx, a, callID, tag, &cseq)
		a.registering.Store(false)
		a.mu.Lock()
		a.ok = err == nil
		if err != nil {
			a.lastErr = err.Error()
		} else {
			a.lastErr, a.until = "", time.Now().Add(got)
		}
		first := a.first
		a.first = nil
		a.mu.Unlock()
		// A login's first answer goes to the login itself (the bot reports it), not to onStatus
		if first != nil {
			first <- err
		}
		if err == nil {
			failing = time.Time{}
		} else if failing.IsZero() {
			failing = time.Now()
		}
		if alarm := err != nil && time.Since(failing) >= p.alarmAfter; ctx.Err() == nil && (alarm && !told || err == nil && told) {
			told = alarm
			why := ""
			if err != nil {
				why = err.Error()
			}
			p.onStatus(a.user, err == nil, why)
		}
		wait := backoff
		switch {
		case ctx.Err() != nil && a.replaced.Load():
			return
		case ctx.Err() != nil:
			uctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = p.register(uctx, a, callID, tag, &cseq, 0)
			cancel()
			log.Info().Msg("unregistered")
			return
		case err != nil:
			log.Warn().Err(err).Dur("retry_in", backoff).Msg("registration failed")
			wasOK = false
			backoff = min(backoff*2, p.retryMost)
		default:
			if !wasOK {
				log.Info().Dur("expires", got).Msg("registered")
			}
			wasOK, backoff = true, p.retryFirst
			wait = got * 4 / 5
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		case why := <-a.again:
			log.Info().Str("why", why).Msg("registering again at once")
		}
	}
}

// registerAgain has the account register now instead of when it's due.
func (a *sipAccount) registerAgain(why string) {
	select {
	case a.again <- why:
	default: // about to anyway
	}
}

// clientFor: UDP accounts talk from the listening socket (what a NAT in between maps and the PBX
// sends calls back to); TCP accounts over a reused connection (a TCP client can't bind the
// listener's port).
func (p *sipPBX) clientFor(a *sipAccount) *sipgo.Client {
	if a.transport == "udp" && p.udpCli != nil {
		return p.udpCli
	}
	return p.cli
}

// keepaliveEvery is shorter than common NAT and conntrack timeouts for UDP (30 s and more).
var keepaliveEvery = 25 * time.Second

// keepalive sends OPTIONS to the account's server, from the same socket as the REGISTER: the traffic
// keeps the NAT mapping (and the TCP connection) that calls in come back through, also while the
// registration is failing. When the way to the server turns out to be gone (a server that answered
// before doesn't any more; for closed connections, see watchConnection), or to be there again, the
// account registers at once: until then, calls in would be lost.
func (p *sipPBX) keepalive(ctx context.Context, a *sipAccount) {
	t := time.NewTicker(p.every)
	defer t.Stop()
	answered, lost := false, false // the last OPTIONS; no answer any more
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		a.mu.Lock()
		resolved := !a.resolved.IsZero() // before that, its server hasn't been checked (serverAllowed)
		a.mu.Unlock()
		if !resolved {
			continue
		}
		if a.transport != "udp" && (a.registering.Load() || len(a.again) > 0) && p.connTo(a.transport, a.destination()) == nil {
			// Both would open a connection of their own: the PBX would send calls in over the
			// registration's, and the bridge would look after the other one
			continue
		}
		req := sip.NewRequest(sip.OPTIONS, a.uri(""))
		// From the account: Asterisk logs requests from names it doesn't know as attempts to break in
		// (and fail2ban counts them)
		from := &sip.FromHeader{Address: sip.Uri{Scheme: "sip", User: a.username, Host: a.host}, Params: sip.NewParams()}
		from.Params.Add("tag", sip.GenerateTagN(16))
		req.AppendHeader(from)
		req.SetTransport(strings.ToUpper(a.transport))
		req.SetDestination(a.destination())
		kctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		res, err := p.clientFor(a).Do(kctx, req)
		cancel()
		if err == nil && res == nil {
			err = errNoResponse
		}
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			p.log.Debug().Err(err).Str("account", a.name()).Msg("keepalive unanswered")
			if answered {
				answered, lost = false, true
				a.registerAgain("the server doesn't answer any more")
			}
		default:
			if answered = true; lost {
				lost = false
				a.registerAgain("the server answers again")
			}
		}
	}
}

// watchConnection has the account register at once when the connection that its REGISTER went over was
// closed. It doesn't wait for the keepalive, which may be waiting itself for an answer that won't come.
func (p *sipPBX) watchConnection(ctx context.Context, a *sipAccount) {
	t := time.NewTicker(p.every / 5)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		a.mu.Lock()
		if a.conn != nil && p.connTo(a.transport, a.connAddr) != a.conn {
			a.conn = nil
			a.registerAgain("the connection to the server was closed")
		}
		a.mu.Unlock()
	}
}

// connTo is the open connection to an address, nil if there is none.
func (p *sipPBX) connTo(transport, addr string) sip.Connection {
	c, err := p.ua.TransportLayer().GetConnection(transport, addr)
	if err != nil {
		return nil
	}
	_, _ = c.TryClose() // getting it counted one more user of it
	return c
}

// maxMinExpires: a server wanting a registration to last longer than this is refused.
const maxMinExpires = 24 * 3600

// register registers an account (expires 0: unregisters it) and returns the lifetime the server
// granted.
func (p *sipPBX) register(ctx context.Context, a *sipAccount, callID sip.CallIDHeader, tag string, cseq *uint32, expires int) (time.Duration, error) {
	a.mu.Lock()
	if expires > 0 {
		expires = max(expires, a.expires)
	}
	a.mu.Unlock()
	got, err := p.sendRegister(ctx, a, callID, tag, cseq, expires)
	var brief tooBrief
	if expires > 0 && errors.As(err, &brief) && int(brief) > expires && int(brief) <= maxMinExpires {
		a.mu.Lock()
		a.expires = int(brief)
		a.mu.Unlock()
		got, err = p.sendRegister(ctx, a, callID, tag, cseq, int(brief))
	}
	return got, err
}

// registerAnywhere registers at the first of the server's addresses that answers, beginning with the
// one used until now.
func (p *sipPBX) registerAnywhere(ctx context.Context, a *sipAccount, callID sip.CallIDHeader, tag string, cseq *uint32) (time.Duration, error) {
	for tried := 1; ; tried++ {
		at := a.destination()
		got, err := p.register(ctx, a, callID, tag, cseq, p.cfg.SIP.Expires)
		if !errors.As(err, new(unavailable)) || ctx.Err() != nil {
			return got, err
		}
		if n := a.nextDestination(); tried >= n {
			return got, err
		}
		p.log.Warn().Err(err).Str("account", a.name()).Str("address", at).Str("next", a.destination()).Msg("registering at the server's next address")
	}
}

// tooBrief is a 423 answer: the seconds a registration has to last at least.
type tooBrief int

func (t tooBrief) Error() string {
	return fmt.Sprintf("423 the server wants registrations of at least %d s", int(t))
}

// sendRegister sends one REGISTER, answering a digest challenge.
func (p *sipPBX) sendRegister(ctx context.Context, a *sipAccount, callID sip.CallIDHeader, tag string, cseq *uint32, expires int) (time.Duration, error) {
	if err := p.refreshServer(ctx, a); err != nil {
		return 0, err
	}
	aor := sip.Uri{Scheme: "sip", User: a.username, Host: a.host}
	req := sip.NewRequest(sip.REGISTER, a.uri(""))
	from := &sip.FromHeader{Address: aor, Params: sip.NewParams()}
	from.Params.Add("tag", tag)
	contact := &sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: a.contact, Host: p.advHost, Port: p.advPort}}
	if a.transport != "udp" {
		contact.Address.UriParams = sip.NewParams()
		contact.Address.UriParams.Add("transport", a.transport)
	}
	cid := callID
	for _, h := range []sip.Header{from, &sip.ToHeader{Address: aor}, &cid,
		&sip.CSeqHeader{SeqNo: *cseq, MethodName: sip.REGISTER}, contact, sip.NewHeader("Expires", strconv.Itoa(expires))} {
		req.AppendHeader(h)
	}
	req.SetTransport(strings.ToUpper(a.transport))
	req.SetDestination(a.destination())
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cli := p.clientFor(a)
	res, err := cli.Do(rctx, req)
	if err == nil && res == nil { // sipgo: the transaction ended without a response (shutdown)
		err = errNoResponse
	}
	if err == nil && (res.StatusCode == 401 || res.StatusCode == 407) {
		// The bridge answers the challenge itself: a login keeps HA1, not the password, and
		// sipgo's helpers want the password
		a.mu.Lock()
		cred := a.cred
		a.mu.Unlock()
		answer, realm, algo, aerr := cred.answerChallenge(res, "REGISTER", req.Recipient.Addr())
		a.mu.Lock()
		a.realm, a.algo = realm, algo
		a.mu.Unlock()
		if aerr != nil {
			*cseq = req.CSeq().SeqNo + 1
			return 0, aerr
		}
		req = req.Clone()
		req.RemoveHeader("Via")
		req.CSeq().SeqNo++
		req.AppendHeader(answer)
		res, err = cli.Do(rctx, req, sipgo.ClientRequestAddVia)
		if err == nil && res == nil {
			err = errNoResponse
		}
	}
	*cseq = req.CSeq().SeqNo + 1
	if err != nil {
		return 0, unavailable{fmt.Errorf("no answer from %s: %w", a.host, err)}
	}
	switch {
	case res.StatusCode == 401 || res.StatusCode == 403 || res.StatusCode == 407:
		return 0, fmt.Errorf("wrong username or password (%d %s)", res.StatusCode, res.Reason)
	case res.StatusCode == 423 && res.GetHeader("Min-Expires") != nil:
		n, _ := strconv.Atoi(strings.TrimSpace(res.GetHeader("Min-Expires").Value()))
		return 0, tooBrief(n)
	case res.StatusCode == 503:
		return 0, unavailable{fmt.Errorf("503 %s", res.Reason)}
	case res.StatusCode != 200:
		return 0, fmt.Errorf("%d %s", res.StatusCode, res.Reason)
	}
	if a.transport != "udp" {
		conn := p.connTo(a.transport, res.Source())
		a.mu.Lock()
		a.conn, a.connAddr = conn, res.Source()
		a.mu.Unlock()
	}
	return grantedExpiry(res, a.contact, expires), nil
}

// grantedExpiry: the expires of our Contact in the 200 (servers may shorten it), else the
// Expires header, else what was asked for.
func grantedExpiry(res *sip.Response, user string, asked int) time.Duration {
	secs := asked
	if h := res.GetHeader("Expires"); h != nil {
		if n, err := strconv.Atoi(strings.TrimSpace(h.Value())); err == nil {
			secs = n
		}
	}
	for _, h := range res.GetHeaders("Contact") {
		v := h.Value()
		if !strings.Contains(v, "sip:"+user+"@") {
			continue
		}
		if i := strings.Index(strings.ToLower(v), "expires="); i >= 0 {
			num := v[i+len("expires="):]
			if j := strings.IndexAny(num, ";,> "); j >= 0 {
				num = num[:j]
			}
			if n, err := strconv.Atoi(num); err == nil {
				secs = n
			}
		}
	}
	return time.Duration(max(secs, 10)) * time.Second // not less: it's refreshed before it's over
}

func sourceIP(req *sip.Request) string {
	host, _, err := net.SplitHostPort(req.Source())
	if err != nil {
		return req.Source()
	}
	return host
}

// guard keeps a panic in handling one request (sipgo's CANCEL can dereference a missing
// response, v1.7.4) from taking the whole bridge down: it's logged, and that call is lost.
func (p *sipPBX) guard(what string, h func(*sip.Request, sip.ServerTransaction)) func(*sip.Request, sip.ServerTransaction) {
	return func(req *sip.Request, tx sip.ServerTransaction) {
		defer func() {
			if r := recover(); r != nil {
				p.log.Error().Str("request", what).Interface("panic", r).Str("stack", string(debug.Stack())).Msg("handling a SIP request failed")
			}
		}()
		h(req, tx)
	}
}

// fromTrunk: an address livekit-sip's INVITEs may come from.
func (p *sipPBX) fromTrunk(src string) bool { return inNetworks(p.trunk, src) }

func (p *sipPBX) onInvite(req *sip.Request, tx sip.ServerTransaction) {
	if inDialog(req) {
		p.onReoffer(req, tx)
		return
	}
	src, user := sourceIP(req), req.Recipient.User
	var args []string
	var account *sipAccount
	secure, pickup := false, false
	if p.fromTrunk(src) && (req.GetHeader(callIDHeader) != nil || strings.HasPrefix(user, p.cfg.SIP.PickupPrefix)) {
		// livekit-sip's: only a call this bridge has just asked LiveKit for, whoever else can send
		// from that address
		r, ok := p.takeExpected(req)
		if !ok {
			p.log.Warn().Str("from", src).Str("to", user).Msg("INVITE for a call the bridge didn't ask LiveKit for: refused")
			_ = tx.Respond(sip.NewResponseFromRequest(req, 403, "Forbidden", nil))
			return
		}
		if !r.Pickup { // a call out (sipout.go)
			p.callOut(req, tx, r)
			return
		}
		pickup = true
		args = []string{"pickup", strings.TrimPrefix(user, p.cfg.SIP.PickupPrefix)}
	} else {
		p.mu.Lock()
		a := p.accounts[user]
		p.mu.Unlock()
		if a == nil || !p.takesFrom(a, req) { // the same answer either way: it doesn't tell which accounts exist
			if a != nil {
				p.log.Warn().Str("from", src).Str("account", a.name()).Msg("INVITE for an account from an address that isn't its server's nor in sip.calls_from: refused")
				a.mu.Lock()
				tell := a.fromLogin && !a.refused // a login's contact isn't guessed by scanners, as an extension is
				a.refused = a.refused || tell
				a.mu.Unlock()
				if tell {
					p.onRefused(a.user, src)
				}
			}
			_ = tx.Respond(sip.NewResponseFromRequest(req, 404, "Not Found", nil))
			return
		}
		account = a
		args = []string{"in", a.user}
		secure = a.transport == "tls" && strings.EqualFold(req.Transport(), "TLS")
	}
	// A call that can't get any audio is refused before it rings. Without an offer, the PBX wants one
	// from the bridge (late offer: lateOffer)
	offer := req.Body()
	if len(offer) > 0 || pickup {
		offer = usableAudio(offer, secure || pickup)
		if err := checkOffer(offer, secure || pickup); err != nil {
			p.log.Warn().Err(err).Str("from", src).Strs("args", args).Msg("INVITE without audio the bridge could pass on: refused")
			_ = tx.Respond(sip.NewResponseFromRequest(req, 488, "Not Acceptable Here", nil))
			return
		}
	}
	d, err := p.dua.ReadInvite(req, tx)
	if err != nil {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 400, err.Error(), nil))
		return
	}
	leg := &sipLeg{id: d.ID, d: d, offer: offer, secure: secure, pickup: pickup, account: account, final: make(chan struct{})}
	p.mu.Lock()
	p.legs[leg.id] = leg
	p.mu.Unlock()
	_ = d.Respond(100, "Trying", nil)
	tx.OnCancel(func(*sip.Request) { go p.gone(leg) })

	ev := ARIEvent{Type: "StasisStart", Args: args}
	ev.Channel.ID = leg.id
	ev.Channel.Name = "SIP/" + req.Source()
	ev.Channel.Caller.Number, ev.Channel.Caller.Name = callerID(req)
	p.log.Info().Str("channel", leg.id).Strs("args", args).Str("from", src).Msg("INVITE")
	p.emit(ev)

	// The transaction ends when this returns: hold it until a final response went out
	select {
	case <-leg.final:
	case <-tx.Done():
		p.mu.Lock()
		answered := leg.answered
		p.mu.Unlock()
		if answered { // a 2xx ends the INVITE transaction (RFC 6026): the dialog goes on
			<-leg.final
		} else {
			p.gone(leg)
		}
	}
}

func (p *sipPBX) legOf(req *sip.Request) *sipLeg {
	id, err := sip.DialogIDFromRequestUAS(req)
	if err != nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.legs[id]
}

func (p *sipPBX) onAck(req *sip.Request, tx sip.ServerTransaction) {
	if p.takeACK(req) || p.outByeOrAck(req, tx) {
		return
	}
	if leg := p.legOf(req); leg != nil {
		p.mu.Lock()
		if len(leg.offer) == 0 && leg.ackSDP == nil {
			leg.ackSDP = req.Body()
		}
		p.mu.Unlock()
		_ = leg.d.ReadAck(req, tx)
	}
}

func (p *sipPBX) onBye(req *sip.Request, tx sip.ServerTransaction) {
	if p.outByeOrAck(req, tx) {
		return
	}
	leg := p.legOf(req)
	if leg == nil {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil))
		return
	}
	_ = leg.d.ReadBye(req, tx)
	p.gone(leg)
}

// gone: the other side ended the leg (CANCEL, BYE, or the transaction died).
func (p *sipPBX) gone(leg *sipLeg) {
	if p.forget(leg.id) == nil {
		return
	}
	p.ended(leg)
}

func (p *sipPBX) ended(leg *sipLeg) {
	leg.finish()
	var ev ARIEvent
	ev.Type = "StasisEnd"
	ev.Channel.ID = leg.id
	p.emit(ev)
}

func (p *sipPBX) forget(id string) *sipLeg {
	p.mu.Lock()
	defer p.mu.Unlock()
	leg := p.legs[id]
	delete(p.legs, id)
	return leg
}

func (p *sipPBX) leg(ch string) (*sipLeg, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if leg := p.legs[ch]; leg != nil {
		return leg, nil
	}
	return nil, fmt.Errorf("no SIP leg %s", ch)
}

func (p *sipPBX) Ring(_ context.Context, ch string) error {
	leg, err := p.leg(ch)
	if err != nil {
		return err
	}
	return leg.d.Respond(180, "Ringing", nil)
}

// Answer: nothing on its own; Bridge answers both legs together.
func (p *sipPBX) Answer(context.Context, string) error { return nil }

// Continue: the call wasn't taken in Element. 480 lets the PBX go on as for an unanswered phone.
func (p *sipPBX) Continue(_ context.Context, ch string) error {
	return p.reject(ch, 480, "Temporarily Unavailable")
}

func (p *sipPBX) Hangup(ctx context.Context, ch string) error {
	leg, err := p.leg(ch)
	if err != nil {
		return err
	}
	p.mu.Lock()
	answered, m := leg.answered, leg.media
	p.mu.Unlock()
	if !answered {
		return p.reject(ch, 480, "Temporarily Unavailable")
	}
	p.forget(ch)
	bctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	switch {
	case m == nil:
		return leg.d.Bye(bctx)
	case leg.pickup:
		return m.lk.bye(bctx)
	}
	return m.pbx.bye(bctx)
}

func (p *sipPBX) reject(ch string, code int, reason string) error {
	leg := p.forget(ch)
	if leg == nil {
		return fmt.Errorf("no SIP leg %s", ch)
	}
	defer leg.finish()
	return leg.d.Respond(code, reason, nil)
}

// Bridge answers the caller's leg (a) and LiveKit's leg (b) with each other's media address.
func (p *sipPBX) Bridge(_ context.Context, channels ...string) (string, error) {
	if len(channels) != 2 {
		return "", fmt.Errorf("bridge: want 2 channels, got %d", len(channels))
	}
	a, err := p.leg(channels[0])
	if err != nil {
		return "", err
	}
	b, err := p.leg(channels[1])
	if err != nil {
		return "", err
	}
	if len(a.offer) == 0 {
		return p.lateOffer(a, b)
	}
	toA, toB, err := joinSDP(a.offer, b.offer, a.secure)
	if err != nil {
		_ = p.reject(a.id, 488, "Not Acceptable Here")
		_ = p.reject(b.id, 488, "Not Acceptable Here")
		return "", err
	}
	p.log.Info().Bool("srtp", joinedSRTP(toA)).Msg("call in joined")
	m := p.mediaIn(a, b, toA, a.offer, toB, toA)
	p.mu.Lock()
	a.answered, b.answered = true, true
	a.media, b.media = m, m
	p.mu.Unlock()
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, x := range []struct {
		leg *sipLeg
		sdp []byte
	}{{a, toA}, {b, toB}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer x.leg.finish()
			errs[i] = x.leg.d.RespondSDP(x.sdp) // returns once ACKed
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return "", err
		}
	}
	return "sip:" + a.id, nil
}

// mediaIn is the media of a call in: what each leg was sent and sent itself, and the answer that settled
// the codec and key.
func (p *sipPBX) mediaIn(a, b *sipLeg, toA, fromA, toB, answer []byte) *media {
	return newMedia(p.serverSide("PBX", a.d, a.account, toA, fromA), p.serverSide("livekit-sip", b.d, nil, toB, b.offer), answer, p.log,
		func() { // both legs, and the call logic hears of it
			for _, leg := range []*sipLeg{a, b} {
				_ = p.Hangup(context.Background(), leg.id)
				p.ended(leg)
			}
		})
}

// lateOffer answers a call in that came without an offer: the PBX gets livekit-sip's, as for a call out,
// and livekit-sip then gets the answer that comes in the PBX's ACK. An error leaves hanging up to the
// caller.
func (p *sipPBX) lateOffer(a, b *sipLeg) (string, error) {
	offer := offerToPBX(b.offer, a.secure)
	p.mu.Lock()
	a.answered = true
	p.mu.Unlock()
	defer a.finish()
	if err := a.d.RespondSDP(offer); err != nil { // returns once ACKed
		return "", err
	}
	p.mu.Lock()
	answer := a.ackSDP
	p.mu.Unlock()
	if _, err := parseOffer(answer); err != nil {
		return "", fmt.Errorf("the PBX's ACK to the bridge's offer: %w", err)
	}
	p.log.Info().Bool("srtp", joinedSRTP(answer)).Msg("call in without an offer joined")
	m := p.mediaIn(a, b, offer, answer, answer, answer)
	p.mu.Lock()
	b.answered = true
	a.media, b.media = m, m
	p.mu.Unlock()
	defer b.finish()
	if err := b.d.RespondSDP(answer); err != nil {
		return "", err
	}
	return "sip:" + a.id, nil
}

// DestroyBridge: nothing to destroy, the legs are joined by their SDP only.
func (p *sipPBX) DestroyBridge(context.Context, string) error { return nil }
