package main

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/rs/zerolog"
)

// dns is a fake name server.
type dns struct {
	srv   map[string][]*net.SRV // by "_service._proto.name"
	hosts map[string][]string
}

func (d dns) use(p *sipPBX) {
	p.resolveSRV = func(_ context.Context, service, proto, name string) (string, []*net.SRV, error) {
		if r := d.srv["_"+service+"._"+proto+"."+name]; r != nil {
			return "", r, nil
		}
		return "", nil, errors.New("no such host")
	}
	p.resolve = func(_ context.Context, host string) ([]string, error) {
		if ips := d.hosts[host]; ips != nil {
			return ips, nil
		}
		return nil, errors.New("no such host")
	}
}

func TestServerLookup(t *testing.T) {
	d := dns{
		srv: map[string][]*net.SRV{
			"_sip._udp.example.com":       {{Target: "a.provider.net.", Port: 5070}, {Target: "gone.provider.net.", Port: 5060}, {Target: "b.provider.net.", Port: 5060}},
			"_sips._tcp.example.com":      {{Target: "evil.test.", Port: 5061}, {Target: "sip.example.com.", Port: 5071}},
			"_sips._tcp.pbx.example.com":  {{Target: "evil.test.", Port: 5061}},
			"_sip._tcp.example.com":       {{Target: ".", Port: 0}},
			"_sip._udp.with.example.com":  {{Target: "evil.test.", Port: 1}},
			"_sip._udp.login.example.com": {{Target: "a.provider.net.", Port: 5060}, {Target: "evil.test.", Port: 5060}},
		},
		hosts: map[string][]string{
			"a.provider.net": {"192.0.2.1", "192.0.2.2"}, "b.provider.net": {"192.0.2.3"}, "evil.test": {"203.0.113.9"},
			"example.com": {"192.0.2.10"}, "sip.example.com": {"192.0.2.11"}, "pbx.example.com": {"192.0.2.12"}, "with.example.com": {"192.0.2.13"},
		},
	}
	p := &sipPBX{cfg: &Config{}, log: zerolog.New(io.Discard), allowed: []string{"192.0.2.0/24"}}
	d.use(p)
	for name, tc := range map[string]struct {
		server, transport string
		login, insecure   bool
		dests, ips, uri   string // or an error
	}{
		"SRV, in order, without a target that isn't found": {server: "example.com", transport: "udp",
			dests: "192.0.2.1:5070 192.0.2.2:5070 192.0.2.3:5060", ips: "192.0.2.1 192.0.2.2 192.0.2.3", uri: "sip:201@example.com"},
		"TLS: by name, and not to another domain": {server: "example.com", transport: "tls",
			dests: "sip.example.com:5071", ips: "192.0.2.11", uri: "sip:201@example.com"},
		"TLS, all targets elsewhere: the host itself": {server: "pbx.example.com", transport: "tls",
			dests: "pbx.example.com:5061", ips: "192.0.2.12", uri: "sip:201@pbx.example.com:5061"},
		"TLS unchecked: any target": {server: "pbx.example.com", transport: "tls", insecure: true,
			dests: "203.0.113.9:5061", ips: "203.0.113.9", uri: "sip:201@pbx.example.com"},
		"no such service": {server: "example.com", transport: "tcp",
			dests: "192.0.2.10:5060", ips: "192.0.2.10", uri: "sip:201@example.com:5060"},
		"a port: no SRV": {server: "with.example.com:5080", transport: "udp",
			dests: "192.0.2.13:5080", ips: "192.0.2.13", uri: "sip:201@with.example.com:5080"},
		"an address": {server: "192.0.2.7", transport: "udp",
			dests: "192.0.2.7:5060", ips: "192.0.2.7", uri: "sip:201@192.0.2.7:5060"},
		"a login: every target has to be allowed": {server: "login.example.com", transport: "udp", login: true, dests: "error"},
		"a login": {server: "example.com", transport: "udp", login: true,
			dests: "192.0.2.1:5070 192.0.2.2:5070 192.0.2.3:5060", ips: "192.0.2.1 192.0.2.2 192.0.2.3", uri: "sip:201@example.com"},
	} {
		host, port, err := splitServer(tc.server, tc.transport)
		if err != nil {
			t.Fatal(err)
		}
		p.cfg.SIP.TLSInsecure = tc.insecure
		a := &sipAccount{host: host, port: port, transport: tc.transport, srv: wantsSRV(tc.server), fromLogin: tc.login}
		if err := p.refreshServer(context.Background(), a); err != nil {
			if tc.dests != "error" {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		var ips []string
		for ip := range a.ips {
			ips = append(ips, ip)
		}
		slices.Sort(ips)
		uri := a.uri("201")
		if got := strings.Join(a.dests, " "); got != tc.dests || strings.Join(ips, " ") != tc.ips || uri.String() != tc.uri {
			t.Errorf("%s:\n %s, %s, %s\nwant\n %s, %s, %s", name, got, ips, uri.String(), tc.dests, tc.ips, tc.uri)
		}
	}
}

func TestWantsSRV(t *testing.T) {
	for server, want := range map[string]bool{"pbx.example.com": true, "pbx.example.com:5060": false, "192.0.2.1": false, "192.0.2.1:5060": false, "2001:db8::1": false, "[2001:db8::1]": false, "[2001:db8::1]:5060": false} {
		if wantsSRV(server) != want {
			t.Errorf("%s: %v", server, !want)
		}
	}
	for _, tc := range []struct {
		a, b string
		want bool
	}{{"sip.example.com", "example.com", true}, {"edge.example.com.", "SIP.example.com", true}, {"example.com", "example.com", true},
		{"evil.co.uk", "provider.co.uk", false}, {"example.com.evil.test", "example.com", false}, {"pbx", "pbx", true}, {"pbx", "other", false}} {
		if sameDomain(tc.a, tc.b) != tc.want {
			t.Errorf("%s %s: %v", tc.a, tc.b, !tc.want)
		}
	}
}

// Two servers behind SRV records: the account registers at the second when the first refuses, stays
// there, and is called from either.
func TestServerFailover(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first, second := &fakeRegistrar{refuse: 503}, &fakeRegistrar{}
	p1 := newPeer(t, ctx, "first", func(p *sipPeer) { first.serve(p, "201", "pw") })
	p2 := newPeer(t, ctx, "second", func(p *sipPeer) { second.serve(p, "201", "pw") })
	cfg := &Config{Users: map[string]UserConfig{"@u:k": {Extension: "201", Register: &RegisterConfig{Server: "example.com", Transport: "udp", Username: "201", password: "pw"}}}}
	cfg.SIP.Listen = "127.0.0.1:" + strconv.Itoa(freePort(t))
	cfg.SIP.Advertise, cfg.SIP.TrunkFrom, cfg.SIP.PickupPrefix, cfg.SIP.Expires = cfg.SIP.Listen, []string{"192.0.2.99"}, "pickup-", 60
	p, events := startTestSIPPBX(t, ctx, cfg, func(p *sipPBX) {
		p.retryFirst = time.Hour
		dns{srv: map[string][]*net.SRV{"_sip._udp.example.com": {{Target: "one.test.", Port: uint16(p1.port)}, {Target: "two.test.", Port: uint16(p2.port)}}},
			hosts: map[string][]string{"one.test": {"127.0.0.1"}, "two.test": {"127.0.0.1"}}}.use(p)
	})
	waitRegistered(t, p)
	if first.registrations() != 0 || second.registrations() != 1 {
		t.Fatalf("registered at the first %d times, at the second %d", first.registrations(), second.registrations())
	}
	first.set(func() { first.refuse = 0 })
	a := p.accountsOf("@u:k")[0]
	a.mu.Lock()
	a.resolved = time.Now().Add(-time.Hour) // looked up again: still the second
	a.mu.Unlock()
	a.registerAgain("test")
	eventually(t, "registered again", func() bool { return second.registrations() == 2 })
	if first.registrations() != 0 {
		t.Fatal("went back to the first server")
	}
	second.set(func() { second.refuse = 503 })
	a.registerAgain("test")
	eventually(t, "registered at the first", func() bool { return first.registrations() == 1 })
	go func() { _, _ = p2.dc.Invite(ctx, bridgeURI(p, "201"), []byte(pbxOffer)) }()
	waitEvent(t, events, "StasisStart")
}

// Calls in from elsewhere: refused, and the user of a login told once; taken from sip.calls_from, and
// over the connection the account registered on.
func TestCallsFromElsewhere(t *testing.T) {
	t.Parallel()
	n, err := parseNetworks([]string{"198.51.100.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	p := &sipPBX{cfg: &Config{}, callsFrom: n}
	invite := func(source, transport string) *sip.Request {
		r := sip.NewRequest(sip.INVITE, sip.Uri{User: "201", Host: "192.0.2.5"})
		r.SetSource(source)
		r.SetTransport(transport)
		return r
	}
	a := &sipAccount{transport: "tls", ips: map[string]bool{"192.0.2.1": true}, connAddr: "203.0.113.4:5061", conn: &sip.TCPConnection{}}
	for _, tc := range []struct {
		source, transport string
		want              bool
	}{
		{"192.0.2.1:5060", "UDP", true}, {"198.51.100.20:5060", "UDP", true}, {"203.0.113.4:5061", "TLS", true},
		{"203.0.113.4:5061", "UDP", false}, {"203.0.113.4:40000", "TLS", false}, {"203.0.113.5:5061", "TLS", false},
	} {
		if got := p.takesFrom(a, invite(tc.source, tc.transport)); got != tc.want {
			t.Errorf("%s %s: %v", tc.source, tc.transport, got)
		}
	}
	a.conn = nil // closed
	if p.takesFrom(a, invite("203.0.113.4:5061", "TLS")) {
		t.Error("taken from an address whose connection is closed")
	}

	// Who is told: the user of a login, once; for an account from the config, only the log
	for _, login := range []bool{false, true} {
		told := make(chan string, 4)
		sp, _ := startRegistered(t, &fakeRegistrar{}, "udp", func(p *sipPBX) {
			p.trunk, p.onRefused = nil, func(user, from string) { told <- user + " " + from }
			p.accountsOf("@u:k")[0].fromLogin = login
			p.allowed = []string{"127.0.0.1"}
		})
		waitRegistered(t, sp)
		acc := sp.accountsOf("@u:k")[0]
		acc.mu.Lock()
		acc.ips = map[string]bool{"192.0.2.1": true}
		acc.mu.Unlock()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		other := newPeer(t, ctx, "other")
		for range 2 {
			if got := status(t, ctx, other, bridgeURI(sp, "201")); got != 404 {
				t.Fatalf("taken: %d", got)
			}
		}
		if !login && len(told) != 0 || login && (len(told) != 1 || <-told != "@u:k 127.0.0.1") {
			t.Fatalf("login %v: told %d times", login, len(told))
		}
	}
}
