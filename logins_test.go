package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoginsKeepHA1EncryptedAndPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logins.json")
	l, err := LoadLogins(path, "a-long-random-secret-for-tests")
	if err != nil {
		t.Fatal(err)
	}
	cred := SIPCred{Username: "301", Realm: "asterisk", Algorithm: "MD5", HA1: "0123456789abcdef0123456789abcdef"}
	if err := l.Put("@v:k", "pbx.example.com:5060", "udp", cred); err != nil {
		t.Fatal(err)
	}
	if err := l.Put("@v:k", "pbx", "udp", SIPCred{Username: "301", Password: "x"}); err == nil {
		t.Fatal("a password was accepted for storing")
	}
	_ = l.SetRoom("@v:k", "!room:k")

	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), cred.HA1) {
		t.Fatal("HA1 stored in the clear")
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("logins file mode %v", st.Mode().Perm())
	}

	again, err := LoadLogins(path, "a-long-random-secret-for-tests")
	if err != nil {
		t.Fatal(err)
	}
	rec, got, ok, err := again.Get("@v:k")
	if err != nil || !ok || got != cred || rec.Server != "pbx.example.com:5060" || again.Room("@v:k") != "!room:k" {
		t.Fatalf("reloaded: %+v %+v %v %v", rec, got, ok, err)
	}

	// Another key can't read it; a record moved to another user can't be read either
	other, _ := LoadLogins(path, "another-long-random-secret")
	if _, _, _, err := other.Get("@v:k"); err == nil {
		t.Fatal("read with another key")
	}
	again.mu.Lock()
	again.f.Logins["@w:k"] = again.f.Logins["@v:k"]
	again.mu.Unlock()
	if _, _, _, err := again.Get("@w:k"); err == nil {
		t.Fatal("a record moved to another user was readable")
	}
	if _, err := LoadLogins(path, "short"); err == nil {
		t.Fatal("a short key accepted")
	}
}

func TestLoginAllowed(t *testing.T) {
	for _, tc := range []struct {
		patterns []string
		user     string
		want     bool
	}{
		{nil, "@a:example.com", false},
		{[]string{"*"}, "@a:example.com", true},
		{[]string{"*:example.com"}, "@a:example.com", true},
		{[]string{"*:example.com"}, "@a:evil.com", false},
		{[]string{"@a:example.com"}, "@a:example.com", true},
		{[]string{"@a:example.com"}, "@b:example.com", false},
	} {
		if got := loginAllowed(tc.patterns, tc.user); got != tc.want {
			t.Errorf("%v %s: %v", tc.patterns, tc.user, got)
		}
	}
}

func TestServerAllowed(t *testing.T) {
	ctx := context.Background()
	dns := map[string][]string{
		"pbx.example.com": {"203.0.113.10"},
		"inside.example":  {"10.1.2.3"},
		"sneaky.example":  {"203.0.113.11", "127.0.0.1"},
		"office.example":  {"192.168.1.20"},
	}
	resolve := func(_ context.Context, h string) ([]string, error) {
		if ips, ok := dns[h]; ok {
			return ips, nil
		}
		return nil, errors.New("NXDOMAIN")
	}
	for _, tc := range []struct {
		entries []string
		host    string
		ok      bool
	}{
		{nil, "pbx.example.com", false},
		{[]string{"public"}, "pbx.example.com", true},
		{[]string{"public"}, "inside.example", false},
		{[]string{"public"}, "sneaky.example", false}, // one address is loopback
		{[]string{"public"}, "100.64.1.1", false},     // CGNAT
		{[]string{"public"}, "nowhere.example", false},
		{[]string{"192.168.1.20"}, "192.168.1.20", true},
		{[]string{"192.168.1.20"}, "office.example", true},
		{[]string{"192.168.0.0/16"}, "192.168.1.20", true},
		{[]string{"192.168.0.0/16"}, "10.1.2.3", false},
		{[]string{"inside.example"}, "INSIDE.example", true}, // a listed name, whatever it resolves to
	} {
		err := serverAllowed(ctx, tc.entries, tc.host, resolve)
		if (err == nil) != tc.ok {
			t.Errorf("%v %s: %v", tc.entries, tc.host, err)
		}
	}
}
