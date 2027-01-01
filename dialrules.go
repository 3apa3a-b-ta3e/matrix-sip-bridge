package main

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// What may be dialled, and how much (README.md, "What may be dialled"). The PBX's own routes are
// the real limit; these keep a compromised Matrix account or a client bug from using all of them.

// DialRules are patterns (regular expressions) over the number as it is dialled: digits, with a
// leading * for feature codes, no +. An allow pattern has to match the whole number; a deny
// pattern matches anywhere in it unless it is anchored, so that a careless one refuses too much
// rather than too little.
type DialRules struct {
	Allow []string `yaml:"allow"`
	Deny  []string `yaml:"deny"`

	allow, deny []*regexp.Regexp
}

func (r *DialRules) compile(where string) error {
	r.allow, r.deny = nil, nil
	for _, p := range r.Allow {
		re, err := regexp.Compile(`^(?:` + p + `)$`)
		if err != nil {
			return fmt.Errorf("%s.allow: %q: %w", where, p, err)
		}
		r.allow = append(r.allow, re)
	}
	for _, p := range r.Deny {
		re, err := regexp.Compile(p)
		if err != nil {
			return fmt.Errorf("%s.deny: %q: %w", where, p, err)
		}
		if re.MatchString("") {
			return fmt.Errorf("%s.deny: %q matches every number", where, p)
		}
		r.deny = append(r.deny, re)
	}
	return nil
}

func matchesAny(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

// refusal says why u may not call dial ("": they may). In this order: the bridge's own pickup
// numbers never; a deny pattern (everyone's or the user's) refuses; the user's allow patterns, if
// there are any, decide alone; otherwise everyone's allow patterns, if any, have to match, and
// outside numbers need `outside: true`.
func (c *Config) refusal(u UserConfig, dial string) string {
	no := fmt.Sprintf("Calls to %s aren't allowed here.", dial)
	switch {
	case c.PickupPrefix() != "" && strings.HasPrefix(dial, c.PickupPrefix()):
		return no
	case matchesAny(c.Dialling.deny, dial), matchesAny(u.Dialling.deny, dial):
		return no
	case len(u.Dialling.allow) > 0:
		if matchesAny(u.Dialling.allow, dial) {
			return ""
		}
		return no
	case len(c.Dialling.allow) > 0 && !matchesAny(c.Dialling.allow, dial):
		return no
	case IsExternal(dial) && !u.Outside:
		return extensionsOnly(dial)
	}
	return ""
}

// Limits on calls. Not set: the default; 0: no limit.
type Limits struct {
	MaxConcurrent *int `yaml:"max_concurrent"` // calls at the same time, per user (default 2)
	MaxPerHour    *int `yaml:"max_per_hour"`   // calls out started in an hour, per user (default 60)
	MaxTotal      *int `yaml:"max_total"`      // calls at the same time, all users (default: no limit)
	MaxMinutes    *int `yaml:"max_minutes"`    // the length of a call, both ways (default 240)
}

func limit(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}

func (l Limits) concurrent() int { return limit(l.MaxConcurrent, 2) }
func (l Limits) perHour() int    { return limit(l.MaxPerHour, 60) }
func (l Limits) total() int      { return limit(l.MaxTotal, 0) }

// callLength is how long a call may last (0: no limit).
func (l Limits) callLength() time.Duration {
	return time.Duration(limit(l.MaxMinutes, 240)) * time.Minute
}

func (l Limits) check() error {
	for name, p := range map[string]*int{"max_concurrent": l.MaxConcurrent, "max_per_hour": l.MaxPerHour,
		"max_total": l.MaxTotal, "max_minutes": l.MaxMinutes} {
		if p != nil && *p < 0 {
			return fmt.Errorf("limits.%s can't be negative (0: no limit)", name)
		}
	}
	return nil
}

// overLimitLocked says which limit a new call out by user would break ("": none), and counts the
// call if none (b.mu held). Calls in that are only ringing don't count.
func (b *Bridge) overLimitLocked(user string) string {
	l, now := b.cfg.Limits, b.now()
	mine, all := 0, 0
	for _, c := range b.calls {
		if c.inbound && c.state == ringing {
			continue
		}
		all++
		if c.user == user {
			mine++
		}
	}
	recent := b.recent[user][:0]
	for _, t := range b.recent[user] {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	b.recent[user] = recent
	switch {
	case l.concurrent() > 0 && mine >= l.concurrent():
		return fmt.Sprintf("you have %d calls already, the most allowed at the same time", mine)
	case l.total() > 0 && all >= l.total():
		return "all lines are in use; try again later"
	case l.perHour() > 0 && len(recent) >= l.perHour():
		return fmt.Sprintf("you have made %d calls in the last hour, the most allowed", len(recent))
	}
	b.recent[user] = append(recent, now)
	return ""
}
