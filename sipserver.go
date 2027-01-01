package main

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emiago/sipgo/sip"
	"golang.org/x/net/publicsuffix"
)

// Where an account's SIP server is (docs/REGISTRATION.md, "The server"): its addresses, found through
// SRV records if it was given without a port, which of them the account talks to, and from where
// calls in for it are taken.

// resolvedFor: how long looked up addresses are used.
const resolvedFor = 10 * time.Minute

// serverAddr is one place where a server answers.
type serverAddr struct {
	host string
	port int
}

// wantsSRV: a host name without a port. What the SRV records say about it, if there are any, counts
// more than the default port (RFC 3263).
func wantsSRV(server string) bool {
	_, _, err := net.SplitHostPort(server)
	return err != nil && net.ParseIP(strings.Trim(server, "[]")) == nil
}

// lookupTargets asks DNS for the server's SRV records, in the order to try them. None: nil.
func (p *sipPBX) lookupTargets(ctx context.Context, a *sipAccount) []serverAddr {
	service, proto := "sip", a.transport
	if a.transport == "tls" {
		service, proto = "sips", "tcp"
	}
	_, records, err := p.resolveSRV(ctx, service, proto, a.host)
	if err != nil { // mostly: there are none. A name server that can't do SRV is no reason to fail either
		p.log.Debug().Err(err).Str("host", a.host).Msg("no SRV records")
		return nil
	}
	var out []serverAddr
	for _, r := range records {
		host := strings.TrimSuffix(r.Target, ".")
		if host == "" { // "." says that there is no such service
			continue
		}
		// DNS answers can be forged. Over TLS the certificate shows whether the server is the one that
		// the user named, but it is checked against the target's name: that has to belong to the same owner
		if a.transport == "tls" && !p.cfg.SIP.TLSInsecure && !sameDomain(host, a.host) {
			p.log.Warn().Str("host", a.host).Str("target", host).Msg("an SRV record for TLS points to another domain: not used")
			continue
		}
		out = append(out, serverAddr{host, int(r.Port)})
	}
	return out
}

// sameDomain: both names are in the same registrable domain (example.com, example.co.uk).
func sameDomain(a, b string) bool {
	a, b = strings.ToLower(strings.TrimSuffix(a, ".")), strings.ToLower(strings.TrimSuffix(b, "."))
	if a == b {
		return true
	}
	da, err := publicsuffix.EffectiveTLDPlusOne(a)
	db, err2 := publicsuffix.EffectiveTLDPlusOne(b)
	return err == nil && err2 == nil && da == db
}

// refreshServer keeps the addresses of the account's server up to date: calls in are taken from all of
// them, requests go to one after another until one answers.
func (p *sipPBX) refreshServer(ctx context.Context, a *sipAccount) error {
	a.mu.Lock()
	fresh, known := time.Since(a.resolved) < resolvedFor, len(a.ips) > 0
	a.mu.Unlock()
	if fresh {
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var targets []serverAddr
	if a.srv {
		targets = p.lookupTargets(rctx, a)
	}
	viaSRV := len(targets) > 0
	if !viaSRV {
		targets = []serverAddr{{a.host, a.port}}
	}
	var ips, dests []string
	var failed error
	for _, t := range targets {
		found := []string{t.host}
		if net.ParseIP(t.host) == nil {
			var err error
			if found, err = p.resolve(rctx, t.host); err != nil || len(found) == 0 {
				failed = fmt.Errorf("host %s not found: %v", t.host, err)
				continue
			}
		}
		ips = append(ips, found...)
		if a.transport == "tls" && !p.cfg.SIP.TLSInsecure { // by name, for the certificate check (siptls.go)
			dests = append(dests, net.JoinHostPort(t.host, strconv.Itoa(t.port)))
			continue
		}
		for _, ip := range found {
			dests = append(dests, net.JoinHostPort(ip, strconv.Itoa(t.port)))
		}
	}
	if len(ips) == 0 {
		if known { // the addresses until now will do until the name server answers again
			p.log.Warn().Err(failed).Str("host", a.host).Msg("looking up the server failed: using the addresses it had")
			return nil
		}
		return failed
	}
	if a.fromLogin {
		// A name a user typed may resolve elsewhere later: the addresses are checked again, and
		// requests go to the checked addresses, not to the name (which sipgo would look up again)
		if err := serverAllowed(ctx, p.allowed, a.host, func(context.Context, string) ([]string, error) { return ips, nil }); err != nil {
			return err
		}
	}
	set := map[string]bool{}
	for _, ip := range ips {
		set[ip] = true
	}
	a.mu.Lock()
	now := a.destinationLocked()
	a.ips, a.dests, a.viaSRV, a.resolved = set, dests, viaSRV, time.Now()
	a.dest = max(0, slices.Index(dests, now)) // stays with the one it uses, if that is still there
	a.mu.Unlock()
	return nil
}

// destination is the address that the account's requests go to (see refreshServer).
func (a *sipAccount) destination() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.destinationLocked()
}

func (a *sipAccount) destinationLocked() string {
	if a.dest < len(a.dests) {
		return a.dests[a.dest]
	}
	return net.JoinHostPort(a.host, strconv.Itoa(a.port))
}

// nextDestination has the account's requests go to the server's next address from now on, and returns
// how many there are.
func (a *sipAccount) nextDestination() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.dests) > 0 {
		a.dest = (a.dest + 1) % len(a.dests)
	}
	return len(a.dests)
}

// uri is the server in a request's first line: the name the user gave, without a port if that came
// from the SRV records.
func (a *sipAccount) uri(user string) sip.Uri {
	a.mu.Lock()
	defer a.mu.Unlock()
	u := sip.Uri{Scheme: "sip", User: user, Host: a.host, Port: a.port}
	if a.viaSRV {
		u.Port = 0
	}
	return u
}

// unavailable: this address of the server can't serve us now; another one may.
type unavailable struct{ error }

func (u unavailable) Unwrap() error { return u.error }

// takesFrom: calls in for the account are taken from there: from its server's addresses, over the
// connection it registered on, and from sip.calls_from.
func (p *sipPBX) takesFrom(a *sipAccount, req *sip.Request) bool {
	src := sourceIP(req)
	a.mu.Lock()
	ours := a.ips[src] || a.conn != nil && a.connAddr == req.Source() && strings.EqualFold(req.Transport(), a.transport)
	a.mu.Unlock()
	return ours || inNetworks(p.callsFrom, src)
}

// inNetworks: the address is in one of them.
func inNetworks(nets []netip.Prefix, addr string) bool {
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return false
	}
	ip = ip.Unmap().WithZone("")
	return slices.ContainsFunc(nets, func(n netip.Prefix) bool { return n.Contains(ip) })
}
