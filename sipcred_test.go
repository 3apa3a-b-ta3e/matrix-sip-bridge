package main

import (
	"strings"
	"testing"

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
