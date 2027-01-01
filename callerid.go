package main

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/emiago/sipgo/sip"
)

// Who is calling (registration mode), and how numbers are written (both modes): docs/REGISTRATION.md,
// "The caller's number".

// callerID is the caller's number and name in an INVITE from an account's server. Providers and PBXs
// often have the number in P-Asserted-Identity or Remote-Party-ID, and something else in From. A caller
// who wants to stay anonymous does, whatever those say.
func callerID(req *sip.Request) (number, name string) {
	if f := req.From(); f != nil {
		number, name = f.Address.User, f.DisplayName
	}
	for _, h := range req.GetHeaders("Privacy") {
		for _, v := range strings.Split(strings.ToLower(h.Value()), ";") {
			if v = strings.TrimSpace(v); v == "id" || v == "user" || v == "header" {
				return "", ""
			}
		}
	}
	for _, header := range []string{"P-Asserted-Identity", "Remote-Party-ID"} {
		for _, h := range req.GetHeaders(header) {
			for _, v := range splitOutside(h.Value(), ',') {
				id := parseIdentity(v)
				if p := id.params["party"]; p != "" && p != "calling" {
					continue // who is called
				}
				if p := id.params["privacy"]; p != "" && p != "off" {
					return "", ""
				}
				if _, err := GhostLocalpart(cleanNumber(id.user)); err != nil {
					continue // a name, not a number
				}
				if id.name == "" && name != number { // From's name, unless it's only the number there
					id.name = name
				}
				return id.user, id.name
			}
		}
	}
	return number, name
}

type identity struct {
	name, user string
	params     map[string]string // after the address, in lower case
}

// parseIdentity reads `"Name" <sip:+15551234@host;user=phone>;party=calling`, or a bare URI.
func parseIdentity(s string) (id identity) {
	id.params = map[string]string{}
	s = strings.TrimSpace(s)
	uri, rest := s, ""
	if before, after, ok := cutOutside(s, '<'); ok {
		id.name = strings.TrimSpace(before)
		if n := len(id.name); n >= 2 && id.name[0] == '"' && id.name[n-1] == '"' {
			id.name = regexp.MustCompile(`\\(.)`).ReplaceAllString(id.name[1:n-1], "$1")
		}
		uri, rest, _ = strings.Cut(after, ">")
	}
	for _, p := range strings.Split(rest, ";") {
		if k, v, ok := strings.Cut(p, "="); ok {
			id.params[strings.ToLower(strings.TrimSpace(k))] = strings.ToLower(strings.Trim(strings.TrimSpace(v), `"`))
		}
	}
	scheme, addr, _ := strings.Cut(uri, ":")
	switch strings.ToLower(scheme) {
	case "tel":
		id.user = addr
	case "sip", "sips":
		id.user, _, _ = strings.Cut(addr, "@")
	}
	id.user, _, _ = strings.Cut(id.user, ";") // parameters of the number
	return id
}

// cutOutside is strings.Cut at a character outside quotes.
func cutOutside(s string, sep byte) (before, after string, found bool) {
	quoted := false
	for i := 0; i < len(s); i++ {
		switch {
		case quoted && s[i] == '\\':
			i++
		case s[i] == '"':
			quoted = !quoted
		case s[i] == sep && !quoted:
			return s[:i], s[i+1:], true
		}
	}
	return s, "", false
}

func splitOutside(s string, sep byte) (out []string) {
	for more := true; more; {
		var part string
		part, s, more = cutOutside(s, sep)
		out = append(out, part)
	}
	return out
}

// NumberRule rewrites a number: From is a regular expression that has to match all of it, as it came
// but without spaces, dashes and brackets (a + is kept); To is what becomes of it ($1: the first group).
type NumberRule struct {
	From string `yaml:"from"`
	To   string `yaml:"to"`

	from *regexp.Regexp
}

func (r *NumberRule) compile() error {
	if r.From == "" || r.To == "" {
		return fmt.Errorf("each needs from and to")
	}
	var err error
	if r.from, err = regexp.Compile(`^(?:` + r.From + `)$`); err != nil {
		return fmt.Errorf("%q: %w", r.From, err)
	}
	return nil
}

// number is a number as the bridge writes it: cleaned, and rewritten by the first rule that fits, if
// that gives a number. So the same phone has one room, whichever way its number comes, and calling back
// dials what the PBX understands.
func (c *Config) number(s string) string {
	s = cleanNumber(s)
	for _, r := range c.NumberRules {
		if m := r.from.FindStringSubmatchIndex(s); m != nil {
			if to := string(r.from.ExpandString(nil, r.To, s, m)); dialRE.MatchString(strings.TrimPrefix(to, "+")) {
				return to
			}
			return s
		}
	}
	return s
}
