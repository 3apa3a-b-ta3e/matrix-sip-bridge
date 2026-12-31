package main

import (
	"context"
	"fmt"
	"net"
	"strings"
)

// Who may log in, and to which SIP servers (docs/REGISTRATION.md, "Who may do what").

// loginAllowed: patterns are user IDs ("@alice:example.com"), whole servers ("*:example.com") or
// everyone ("*"). No patterns: nobody.
func loginAllowed(patterns []string, user string) bool {
	_, server, ok := strings.Cut(user, ":")
	if !ok {
		return false
	}
	for _, p := range patterns {
		switch {
		case p == "*", p == user, strings.HasPrefix(p, "*:") && p[2:] == server:
			return true
		}
	}
	return false
}

// serverAllowed checks a SIP server a user typed against servers_allowed before the bridge sends
// it anything (without the check, a user could make the bridge reach internal services next to
// it). An entry is a host name (that name, whatever it resolves to), an address or a network in
// CIDR form (each of the host's addresses must be in one), or "public" (every address must be a
// public one: not private, loopback, link-local, shared (CGNAT) or unspecified). No entries:
// nothing is allowed.
func serverAllowed(ctx context.Context, entries []string, host string, resolve func(context.Context, string) ([]string, error)) error {
	lower := strings.ToLower(strings.TrimSuffix(host, "."))
	var nets []*net.IPNet
	public := false
	for _, e := range entries {
		e = strings.ToLower(strings.TrimSpace(e))
		switch {
		case e == "public":
			public = true
		case strings.Contains(e, "/"):
			if _, n, err := net.ParseCIDR(e); err == nil {
				nets = append(nets, n)
			}
		case net.ParseIP(e) != nil:
			ip := net.ParseIP(e)
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
		case e == lower:
			return nil // the name itself is listed
		}
	}
	var ips []string
	if net.ParseIP(host) != nil {
		ips = []string{host}
	} else {
		var err error
		if ips, err = resolve(ctx, host); err != nil || len(ips) == 0 {
			return fmt.Errorf("host %s not found", host)
		}
	}
	for _, s := range ips {
		ip := net.ParseIP(s)
		if ip == nil {
			return fmt.Errorf("%s resolved to %q", host, s)
		}
		listed := false
		for _, n := range nets {
			if n.Contains(ip) {
				listed = true
				break
			}
		}
		if !listed && !(public && isPublic(ip)) {
			return fmt.Errorf("SIP server %s (%s) isn't allowed here; ask the administrator", host, ip)
		}
	}
	return nil
}

var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

func isPublic(ip net.IP) bool {
	return !(ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() || cgnat.Contains(ip))
}
