package main

import (
	"strings"
	"testing"

	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
)

func TestSIPCredHA1AnswersLikeThePassword(t *testing.T) {
	for _, algo := range []string{"", "MD5", "SHA-256"} {
		chal := &digest.Challenge{Realm: "asterisk", Nonce: "abc123", Algorithm: algo, QOP: []string{"auth"}}
		pw := SIPCred{Username: "201", Password: "s3cret"}
		hashed, err := pw.withHA1("asterisk", algo)
		if err != nil {
			t.Fatal(err)
		}
		if hashed.Password != "" || hashed.HA1 == "" {
			t.Fatalf("withHA1 kept the password or lost the hash: %+v", hashed)
		}
		// The same cnonce, so both answers can be compared
		want, _ := digest.Digest(chal, digest.Options{Method: "REGISTER", URI: "sip:pbx", Username: "201", Password: "s3cret", Cnonce: "c"})
		got, _ := digest.Digest(chal, digest.Options{Method: "REGISTER", URI: "sip:pbx", Username: "201", A1: hashed.HA1, Cnonce: "c"})
		if want.Response != got.Response {
			t.Errorf("%q: HA1 answer %s, password answer %s", algo, got.Response, want.Response)
		}
		// authorize with the hash produces a parsable answer for that challenge
		v, realm, a, err := hashed.authorize(chal.String(), "REGISTER", "sip:pbx")
		if err != nil || realm != "asterisk" || a != normAlgo(algo) || !strings.Contains(v, `username="201"`) {
			t.Errorf("%q: authorize: %q %q %q %v", algo, v, realm, a, err)
		}
	}
}

func TestSIPCredHA1RealmChanged(t *testing.T) {
	hashed, _ := SIPCred{Username: "201", Password: "x"}.withHA1("old", "MD5")
	chal := &digest.Challenge{Realm: "new", Nonce: "n"}
	if _, _, _, err := hashed.authorize(chal.String(), "REGISTER", "sip:pbx"); err == nil || !strings.Contains(err.Error(), "log in again") {
		t.Fatalf("a new realm should need a new login, got %v", err)
	}
	if _, err := computeHA1("u", "r", "p", "SHA-512"); err == nil {
		t.Fatal("SHA-512 accepted")
	}
}

// A server that offers several algorithms, its favourite first (RFC 8760).
func TestAnswerChallenge(t *testing.T) {
	challenge := func(algos ...string) *sip.Response {
		req := sip.NewRequest(sip.REGISTER, sip.Uri{Scheme: "sip", Host: "pbx"})
		res := sip.NewResponseFromRequest(req, 401, "Unauthorized", nil)
		for _, algo := range algos {
			res.AppendHeader(sip.NewHeader("WWW-Authenticate", (&digest.Challenge{Realm: "pbx", Nonce: "n", Algorithm: algo}).String()))
		}
		return res
	}
	password := SIPCred{Username: "201", Password: "s3cret"}
	md5Login, _ := password.withHA1("pbx", "MD5")
	for _, c := range []struct {
		name string
		cred SIPCred
		res  *sip.Response
		want string // the algorithm, or the error
	}{
		{"the first", password, challenge("SHA-256", "MD5"), "SHA-256"},
		{"a login keeps to its own", md5Login, challenge("SHA-256", "MD5"), "MD5"},
		{"one the bridge knows", password, challenge("SHA-512", "SHA-256", "MD5"), "SHA-256"},
		{"another one only if there is no choice", password, challenge("SHA-512"), "SHA-512"},
		{"none for this login", md5Login, challenge("SHA-256"), "the server now asks for SHA-256, not MD5: log in again"},
		{"no challenge", password, challenge(), "401 without WWW-Authenticate"},
	} {
		answer, realm, algo, err := c.cred.answerChallenge(c.res, "REGISTER", "sip:pbx")
		if err != nil {
			algo = err.Error()
		} else if got, err := digest.ParseCredentials(answer.Value()); err != nil || realm != "pbx" || answer.Name() != "Authorization" || normAlgo(got.Algorithm) != algo {
			t.Errorf("%s: %v %v", c.name, answer, err)
		}
		if algo != c.want {
			t.Errorf("%s: %s, want %s", c.name, algo, c.want)
		}
	}
}
