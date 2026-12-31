package main

import (
	"os"
	"path/filepath"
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
	if _, err := loadTestConfig(t, only); err == nil || !strings.Contains(err.Error(), "logins through the bot are off") {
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
