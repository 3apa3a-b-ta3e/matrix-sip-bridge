package main

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// Ghosts stand for phone numbers: @sip_<number>:<domain>. Matrix user IDs can't hold '*' or '+',
// so the number is digits only (E.164 without '+', or an office extension), and a leading "star"
// stands for '*' (FreePBX feature codes: @sip_star43 dials *43, the echo test).
const ghostPrefix = "sip_"

var dialRE = regexp.MustCompile(`^(\*?)([0-9]{2,20})$`)
var localpartRE = regexp.MustCompile(`^sip_(star)?([0-9]{2,20})$`)

// DialString returns what LiveKit dials on FreePBX for a ghost's localpart.
func DialString(localpart string) (string, bool) {
	m := localpartRE.FindStringSubmatch(localpart)
	if m == nil {
		return "", false
	}
	if m[1] != "" {
		return "*" + m[2], true
	}
	return m[2], true
}

// GhostLocalpart is DialString's inverse.
func GhostLocalpart(dial string) (string, error) {
	m := dialRE.FindStringSubmatch(strings.TrimPrefix(dial, "+"))
	if m == nil {
		return "", fmt.Errorf("not a number this bridge can dial: %q", dial)
	}
	if m[1] != "" {
		return ghostPrefix + "star" + m[2], nil
	}
	return ghostPrefix + m[2], nil
}

// cleanNumber takes a number as people write it ("+1 (555) 123-45-67", "tel:...") down to what
// GhostLocalpart reads.
func cleanNumber(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 4 && strings.EqualFold(s[:4], "tel:") {
		s = s[4:]
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.Is(unicode.Pd, r) || strings.ContainsRune("().", r) {
			return -1 // spaces (no-break ones too), dashes of any kind, brackets, dots
		}
		return r
	}, s)
}

// IsExternal tells office extensions (up to 6 digits, or feature codes) from outside numbers,
// which only users with `outside: true` may call.
func IsExternal(dial string) bool {
	return !strings.HasPrefix(dial, "*") && len(dial) > 6
}
