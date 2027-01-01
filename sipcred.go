package main

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
)

// SIPCred answers a SIP account's digest challenges (RFC 8760): with the password (accounts from
// the config) or with what a login through the bot keeps instead of it (docs/REGISTRATION.md,
// "Credentials"): the realm, the algorithm and HA1 = H(username:realm:password).
type SIPCred struct {
	Username  string
	Password  string // either this
	Realm     string // or these three
	Algorithm string
	HA1       string
}

// normAlgo: the challenge's algorithm, "" meaning MD5.
func normAlgo(a string) string {
	if a == "" {
		return "MD5"
	}
	return strings.ToUpper(a)
}

// computeHA1 is H(username:realm:password) for the algorithms SIP servers use.
func computeHA1(username, realm, password, algorithm string) (string, error) {
	s := username + ":" + realm + ":" + password
	switch normAlgo(algorithm) {
	case "MD5":
		sum := md5.Sum([]byte(s))
		return hex.EncodeToString(sum[:]), nil
	case "SHA-256":
		sum := sha256.Sum256([]byte(s))
		return hex.EncodeToString(sum[:]), nil
	}
	return "", fmt.Errorf("digest algorithm %s isn't supported", algorithm)
}

// authorize builds the Authorization (or Proxy-Authorization) value for a challenge, and says
// which realm and algorithm the server asked for.
func (c SIPCred) authorize(challenge, method, uri string) (value, realm, algorithm string, err error) {
	chal, err := digest.ParseChallenge(challenge)
	if err != nil {
		return "", "", "", fmt.Errorf("the server's challenge: %w", err)
	}
	realm, algorithm = chal.Realm, normAlgo(chal.Algorithm)
	opts := digest.Options{Method: method, URI: uri, Username: c.Username, Password: c.Password}
	if c.Password == "" {
		if realm != c.Realm {
			return "", realm, algorithm, fmt.Errorf("the server's realm is now %q, not %q: log in again", realm, c.Realm)
		}
		if algorithm != normAlgo(c.Algorithm) {
			return "", realm, algorithm, fmt.Errorf("the server now asks for %s, not %s: log in again", algorithm, normAlgo(c.Algorithm))
		}
		opts.A1 = c.HA1
	}
	cred, err := digest.Digest(chal, opts)
	if err != nil {
		return "", realm, algorithm, err
	}
	return cred.String(), realm, algorithm, nil
}

// answerChallenge is the header that answers a 401 or 407, with the realm and algorithm it is for. A server
// may offer several algorithms, each in a header of its own, with its favourite first (RFC 8760): the first
// that the bridge has the credentials for is taken.
func (c SIPCred) answerChallenge(res *sip.Response, method, uri string) (answer sip.Header, realm, algorithm string, err error) {
	chalName, authName := authHeaders(res.StatusCode)
	challenges := res.GetHeaders(chalName)
	if len(challenges) == 0 {
		return nil, "", "", fmt.Errorf("%d without %s", res.StatusCode, chalName)
	}
	// First those of which a login can keep the HA1, then whatever works with the password
	for _, any := range []bool{false, true} {
		for i, h := range challenges {
			value, r, a, err2 := c.authorize(h.Value(), method, uri)
			if i == 0 {
				realm, algorithm, err = r, a, err2
			}
			if _, unusual := computeHA1("", "", "", a); err2 == nil && (any || unusual == nil) {
				return sip.NewHeader(authName, value), r, a, nil
			}
		}
	}
	return nil, realm, algorithm, err
}

// withHA1: the same credential keeping HA1 instead of the password, for a realm and algorithm.
func (c SIPCred) withHA1(realm, algorithm string) (SIPCred, error) {
	ha1, err := computeHA1(c.Username, realm, c.Password, algorithm)
	if err != nil {
		return SIPCred{}, err
	}
	return SIPCred{Username: c.Username, Realm: realm, Algorithm: normAlgo(algorithm), HA1: ha1}, nil
}

// authHeaders are the challenge's and the answer's header names for a 401 or a 407.
func authHeaders(status int) (challenge, answer string) {
	if status == 407 {
		return "Proxy-Authenticate", "Proxy-Authorization"
	}
	return "WWW-Authenticate", "Authorization"
}
