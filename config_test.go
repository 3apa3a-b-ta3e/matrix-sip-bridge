package main

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const baseConfig = `
homeserver: { url: "http://hs:8008", domain: example.com }
appservice: { listen: "0.0.0.0:29350", registration: /config/registration.yaml }
livekit: { url: "http://lk:7880", api_key: k, service_url: "https://rtc/jwt", outbound_trunk: pbx }
`

func loadTestConfig(t *testing.T, extra string) (*Config, error) {
	t.Helper()
	t.Setenv("SIPBRIDGE_LIVEKIT_SECRET", "x")
	path := filepath.Join(t.TempDir(), "config.yaml")
	base := baseConfig
	if strings.Contains(extra, "\nlivekit:") { // the test's own livekit section replaces the base's
		var kept []string
		for _, l := range strings.Split(base, "\n") {
			if !strings.HasPrefix(l, "livekit:") {
				kept = append(kept, l)
			}
		}
		base = strings.Join(kept, "\n")
	}
	if err := os.WriteFile(path, []byte(base+extra), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(path)
}

func TestConfigRegisterMode(t *testing.T) {
	t.Setenv("SIPBRIDGE_SIP_PASSWORD_201", "pw")
	c, err := loadTestConfig(t, `
pbx: { mode: register }
sip: { advertise: "192.0.2.5:5070", trunk_from: ["127.0.0.1"] }
livekit: { url: "http://lk:7880", api_key: k, service_url: "https://rtc/jwt", outbound_trunk: pbx, pickup_trunk: bridge }
users:
  "@a:example.com": { extension: "201", register: { server: "pbx.example.com" } }
`)
	if err != nil {
		t.Fatal(err)
	}
	r := c.Users["@a:example.com"].Register
	if c.SIP.Listen != "0.0.0.0:5070" || c.SIP.Expires != 300 || c.PickupPrefix() != "pickup-" ||
		r.Username != "201" || r.Transport != "udp" || r.password != "pw" || c.LiveKit.PickupTrunk != "bridge" {
		t.Fatalf("defaults: %+v %+v", c.SIP, r)
	}
}

func TestConfigRegisterModeErrors(t *testing.T) {
	for name, tc := range map[string]struct{ extra, want string }{
		"no password": {`
pbx: { mode: register }
sip: { advertise: "192.0.2.5:5070", trunk_from: ["127.0.0.1"] }
users: { "@a:example.com": { extension: "202", register: { server: "pbx" } } }
`, "SIPBRIDGE_SIP_PASSWORD_202"},
		"advertise 0.0.0.0": {`
pbx: { mode: register }
sip: { trunk_from: ["127.0.0.1"] }
users: { "@a:example.com": { extension: "202", register: { server: "pbx" } } }
`, "sip.advertise"},
		"no trunk_from": {`
pbx: { mode: register }
sip: { advertise: "192.0.2.5:5070" }
`, "trunk_from"},
		"bad mode": {"pbx: { mode: magic }\n", "pbx.mode"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadTestConfig(t, tc.extra); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error about %s, got %v", tc.want, err)
			}
		})
	}
	// No accounts in the config: fine if users can log in through the bot
	only := `
pbx: { mode: register }
sip: { advertise: "192.0.2.5:5070", trunk_from: ["127.0.0.1"] }
logins_allowed: ["*:example.com"]
`
	if _, err := loadTestConfig(t, only); err == nil || !strings.Contains(err.Error(), "SIPBRIDGE_CREDENTIALS_KEY") {
		t.Fatalf("no accounts, no key: %v", err)
	}
	t.Setenv("SIPBRIDGE_CREDENTIALS_KEY", "a-long-random-secret-for-tests")
	if _, err := loadTestConfig(t, only); err != nil {
		t.Fatalf("no accounts, logins on: %v", err)
	}
	// ARI mode stays the default, with its pickup prefix
	c, err := loadTestConfig(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.PBX.Mode != "ari" || c.PickupPrefix() != "*7718" || c.LiveKit.PickupTrunk != "pbx" {
		t.Fatalf("ARI defaults: mode %q prefix %q trunk %q", c.PBX.Mode, c.PickupPrefix(), c.LiveKit.PickupTrunk)
	}
}

// Everything that is wrong is reported at once, with its place.
func TestConfigProblems(t *testing.T) {
	t.Setenv("SIPBRIDGE_LIVEKIT_SECRET", "")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`
homeserver: { url: "hs:8008", domain: "https://example.com" }
appservice: { listen: "29350", registration: /config/registration.yaml }
livekit: { url: "ws://lk:7880", api_key: k, service_url: "rtc/jwt", outbound_trunk: pbx, ring_seconds: -5, ringseconds: 3 }
pbx: { mode: register }
sip: { advertise: "192.0.2.5", trunk_from: ["livekit-sip"], expires: 5 }
dialling: { deny: ["("] }
limits: { max_concurrent: -1 }
server_allowed: [ public ]
servers_allowed: [ public, pbx.example.com, 192.0.2.1, 10.0.0.0/8, 10.0.0.0/99, "pbx.example.com:5060", "sip:pbx" ]
logins_allowed: [ "*", "*:example.com", "@a:example.com", example.com, "*:", "@a" ]
users:
  alice: { extension: 201, outside: perhaps }
  "@b:example.com": { extension: "1", register: { transport: sctp } }
  "@c:example.com": { extension: "203", register: { server: pbx, username: x } }
  "@d:example.com": { extension: "203", register: { server: pbx, username: x } }
`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadConfig(path)
	var bad *ConfigError
	if !errors.As(err, &bad) {
		t.Fatalf("got %v", err)
	}
	for _, want := range []string{
		"there is no option server_allowed here", "there is no option ringseconds here", "cannot unmarshal !!str `perhaps` into bool",
		`homeserver.url: "hs:8008" isn't a URL`, "homeserver.domain is the part after the colon", "appservice.listen: must be address:port",
		`livekit.service_url: "rtc/jwt" isn't a URL`, "livekit.ring_seconds must be from 5 to 120, not -5",
		"sip.advertise: must be address:port", `sip.trunk_from: "livekit-sip" is neither`, "sip.expires must be from 30",
		`dialling.deny: "("`, "limits.max_concurrent can't be negative",
		`servers_allowed: "10.0.0.0/99"`, `servers_allowed: "pbx.example.com:5060"`, `servers_allowed: "sip:pbx"`,
		`logins_allowed: "example.com"`, `logins_allowed: "*:"`, `logins_allowed: "@a"`,
		`users: "alice" isn't a user ID`, "users.@b:example.com.extension must be 2-6 digits",
		"users.@b:example.com.register.server is missing", `users.@b:example.com.register.transport is udp, tcp or tls, not "sctp"`,
		"users @c:example.com and @d:example.com have the same extension 203", "two users register as x",
	} {
		n := 0
		for _, p := range bad.Problems {
			if strings.Contains(p, want) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("reported %d times: %s", n, want)
		}
	}
	if len(bad.Problems) != 25 || len(bad.Missing) != 4 {
		t.Errorf("%d problems, %d secrets missing:\n%s\n%s", len(bad.Problems), len(bad.Missing), strings.Join(bad.Problems, "\n"), strings.Join(bad.Missing, "\n"))
	}

	// -check-config: missing secrets alone are no failure, as the file may be checked elsewhere
	for _, tc := range []struct {
		err  error
		code int
		want string
	}{
		{nil, 0, "c.yaml: fine\n"},
		{&ConfigError{Missing: []string{"X is empty"}}, 0, "not checked: X is empty\nc.yaml: fine\n"},
		{&ConfigError{Problems: []string{"a", "b"}, Missing: []string{"X"}}, 1, "c.yaml: a\nc.yaml: b\nnot checked: X\n"},
		{errors.New("no such file"), 1, "no such file\n"},
	} {
		var out strings.Builder
		if code := reportConfig(&out, "c.yaml", tc.err); code != tc.code || out.String() != tc.want {
			t.Errorf("%v: %d %q", tc.err, code, out.String())
		}
	}
}

// The examples in the documents have no option the bridge doesn't know, and no value it refuses.
func TestConfigExamples(t *testing.T) {
	t.Setenv("SIPBRIDGE_LIVEKIT_SECRET", "x")
	t.Setenv("SIPBRIDGE_CREDENTIALS_KEY", "a-long-random-secret-for-tests")
	t.Setenv("SIPBRIDGE_SIP_PASSWORD_201", "x")
	n := 0
	for _, doc := range []string{"README.md", "docs/REGISTRATION.md", "docs/DESIGN.md"} {
		text, err := os.ReadFile(doc)
		if os.IsNotExist(err) {
			t.Skip("the documents aren't here (the image's build)")
		} else if err != nil {
			t.Fatal(err)
		}
		for _, block := range regexp.MustCompile("(?s)```yaml\n(.*?)```").FindAllStringSubmatch(string(text), -1) {
			if !regexp.MustCompile(`(?m)^(homeserver|livekit|pbx|sip|users|logins_allowed|dialling|limits|servers_allowed):`).MatchString(block[1]) {
				continue // another program's
			}
			n++
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(block[1]), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadConfig(path)
			var bad *ConfigError
			if err != nil && !errors.As(err, &bad) {
				t.Errorf("%s: %v\n%s", doc, err, block[1])
			} else if err != nil {
				for _, p := range bad.Problems {
					if !strings.Contains(p, "is missing") && !strings.Contains(p, "is needed") && !strings.Contains(p, "no user has register") { // a part of a config
						t.Errorf("%s: %s", doc, p)
					}
				}
			}
		}
	}
	if n < 4 {
		t.Errorf("only %d examples found", n)
	}
}
