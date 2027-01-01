package main

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	"gopkg.in/yaml.v3"
)

type UserConfig struct {
	Extension string `yaml:"extension"` // the office extension calls go out as (X-Matrix-Extension)
	Outside   bool   `yaml:"outside"`   // may call numbers outside the office
	// Which numbers this user may call (dialrules.go): allow replaces outside and dialling.allow
	Dialling DialRules `yaml:",inline"`
	// Registration mode: the SIP account the bridge registers for this user (step 1: from the
	// config; the password comes from SIPBRIDGE_SIP_PASSWORD_<EXTENSION>)
	Register *RegisterConfig `yaml:"register"`
}

type RegisterConfig struct {
	Server    string `yaml:"server"`    // host or host:port of the registrar / PBX
	Transport string `yaml:"transport"` // udp (default), tcp, tls
	Username  string `yaml:"username"`  // default: the extension

	password string
}

type Config struct {
	Homeserver struct {
		URL    string `yaml:"url"`
		Domain string `yaml:"domain"`
	} `yaml:"homeserver"`
	AppService struct {
		Listen       string `yaml:"listen"`       // address:port to listen on for Synapse's transactions
		Registration string `yaml:"registration"` // the registration file Synapse also reads
	} `yaml:"appservice"`
	LiveKit struct {
		URL           string `yaml:"url"`            // LiveKit's API, e.g. http://livekit:7880
		APIKey        string `yaml:"api_key"`        // the secret comes from SIPBRIDGE_LIVEKIT_SECRET
		ServiceURL    string `yaml:"service_url"`    // lk-jwt-service, as Synapse advertises it to clients
		OutboundTrunk string `yaml:"outbound_trunk"` // the outbound SIP trunk's name (lk sip outbound list)
		PickupTrunk   string `yaml:"pickup_trunk"`   // registration mode: the trunk to the bridge (default: outbound_trunk)
		RingSeconds   int    `yaml:"ring_seconds"`
	} `yaml:"livekit"`
	// ARI: calls in. Asterisk holds a call for a user's extension in Stasis(<app>, in, <ext>); the
	// bridge rings the user in Element, and on answer has LiveKit dial PickupPrefix+<call number>,
	// which FreePBX's from-livekit sends to Stasis(<app>, pickup, <call number>). Optional: without
	// url, the bridge only makes calls out.
	ARI struct {
		URL          string `yaml:"url"`           // e.g. http://pbx:8088
		User         string `yaml:"user"`          // the password comes from SIPBRIDGE_ARI_PASSWORD
		App          string `yaml:"app"`           // the Stasis application, default sip-bridge
		PickupPrefix string `yaml:"pickup_prefix"` // default *7718
	} `yaml:"ari"`
	// PBX mode: "ari" (Asterisk holds calls in, ARI below) or "register" (the bridge registers SIP
	// accounts and joins calls itself, SIP below; docs/REGISTRATION.md). Default: ari.
	PBX struct {
		Mode string `yaml:"mode"`
	} `yaml:"pbx"`
	SIP struct {
		Listen       string   `yaml:"listen"`        // host:port, UDP and TCP, default 0.0.0.0:5070
		Advertise    string   `yaml:"advertise"`     // host:port in Contact and Via (default: listen)
		TrunkFrom    []string `yaml:"trunk_from"`    // addresses (or networks) livekit-sip's INVITEs come from
		PickupPrefix string   `yaml:"pickup_prefix"` // default "pickup-"
		Expires      int      `yaml:"expires"`       // registration lifetime asked for, default 300 s
		// TLS accounts: the PBX's certificate is checked against the system's CAs and, if set,
		// those in tls_ca (a PEM file: a private CA, or a self-signed PBX's own certificate).
		// tls_insecure: not checked at all (encrypted, but anyone in between can listen).
		TLSCA       string `yaml:"tls_ca"`
		TLSInsecure bool   `yaml:"tls_insecure"`
	} `yaml:"sip"`
	// What anyone may dial, and how much (dialrules.go)
	Dialling  DialRules             `yaml:"dialling"`
	Limits    Limits                `yaml:"limits"`
	Users     map[string]UserConfig `yaml:"users"`
	StatePath string                `yaml:"state_path"`

	// Registration mode's logins through the bot (docs/REGISTRATION.md): who may log in (user IDs,
	// "*:server", "*"), and to which SIP servers (host names, addresses, CIDR networks, "public").
	// The logins are kept in LoginsPath (default: next to state_path), their HA1 encrypted with
	// SIPBRIDGE_CREDENTIALS_KEY; without that key, logins are off.
	LoginsAllowed  []string `yaml:"logins_allowed"`
	ServersAllowed []string `yaml:"servers_allowed"`
	LoginsPath     string   `yaml:"logins_path"`
	// The bot's end-to-end encryption (needs logins on, and the appservice registration's
	// MSC2409/MSC3202/MSC4190 options): its keys in CryptoPath (default: next to state_path)
	BotEncryption  bool   `yaml:"bot_encryption"`
	CryptoPath     string `yaml:"crypto_path"`
	credentialsKey string

	// Digits typed in a phone room during a call are deleted from it once they are sent (they may be
	// a PIN)
	RedactDigits bool `yaml:"redact_digits"`

	ARIOff string `yaml:"-"` // why calls in are off despite ari.url, if they are

	livekitSecret string
	ariPassword   string
}

// PickupPrefix is what LiveKit dials (before the call number) for the pickup leg of a call in.
func (c *Config) PickupPrefix() string {
	if c.PBX.Mode == "register" {
		return c.SIP.PickupPrefix
	}
	return c.ARI.PickupPrefix
}

// UserByExtension is the Matrix user an office extension's calls go to.
func (c *Config) UserByExtension(ext string) (string, bool) {
	for user, u := range c.Users {
		if u.Extension == ext {
			return user, true
		}
	}
	return "", false
}

var extRE = regexp.MustCompile(`^[0-9]{2,6}$`)

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.livekitSecret = os.Getenv("SIPBRIDGE_LIVEKIT_SECRET")
	if c.LiveKit.RingSeconds == 0 {
		c.LiveKit.RingSeconds = 45
	}
	if c.ARI.App == "" {
		c.ARI.App = "sip-bridge"
	}
	if c.ARI.PickupPrefix == "" {
		c.ARI.PickupPrefix = "*7718"
	}
	if c.ARI.URL != "" {
		c.ariPassword = os.Getenv("SIPBRIDGE_ARI_PASSWORD")
		if c.ARI.User == "" || c.ariPassword == "" {
			// Calls out still work: a missing secret shouldn't take the whole bridge down
			c.ARIOff = "ari.url is set, but ari.user or SIPBRIDGE_ARI_PASSWORD (environment) is empty"
			c.ARI.URL = ""
		}
	}
	c.credentialsKey = os.Getenv("SIPBRIDGE_CREDENTIALS_KEY")
	switch c.PBX.Mode {
	case "", "ari":
		c.PBX.Mode = "ari"
	case "register":
		if err := c.loadRegister(path); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%s: pbx.mode must be ari or register", path)
	}
	if c.LiveKit.PickupTrunk == "" {
		c.LiveKit.PickupTrunk = c.LiveKit.OutboundTrunk
	}
	if c.StatePath == "" {
		c.StatePath = "/data/rooms.json"
	}
	if c.CryptoPath == "" {
		c.CryptoPath = filepath.Join(filepath.Dir(c.StatePath), "crypto.db")
	}
	if c.LoginsPath == "" {
		c.LoginsPath = filepath.Join(filepath.Dir(c.StatePath), "logins.json")
	}
	for name, v := range map[string]string{
		"homeserver.url": c.Homeserver.URL, "homeserver.domain": c.Homeserver.Domain,
		"appservice.listen": c.AppService.Listen, "appservice.registration": c.AppService.Registration,
		"livekit.url": c.LiveKit.URL, "livekit.api_key": c.LiveKit.APIKey,
		"livekit.service_url": c.LiveKit.ServiceURL, "livekit.outbound_trunk": c.LiveKit.OutboundTrunk,
		"SIPBRIDGE_LIVEKIT_SECRET (environment)": c.livekitSecret,
	} {
		if v == "" {
			return nil, fmt.Errorf("%s: %s is missing", path, name)
		}
	}
	if _, port, err := net.SplitHostPort(c.AppService.Listen); err != nil {
		return nil, fmt.Errorf("%s: appservice.listen must be address:port, like 0.0.0.0:29350, not %q", path, c.AppService.Listen)
	} else if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return nil, fmt.Errorf("%s: appservice.listen: %q isn't a port", path, port)
	}
	if err := c.Dialling.compile("dialling"); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.Limits.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for user, u := range c.Users {
		if err := u.Dialling.compile("users." + user); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		c.Users[user] = u
	}
	seen := map[string]string{}
	for user, u := range c.Users {
		if !extRE.MatchString(u.Extension) {
			return nil, fmt.Errorf("%s: users.%s.extension must be 2-6 digits", path, user)
		}
		if other, dup := seen[u.Extension]; dup {
			return nil, fmt.Errorf("%s: users %s and %s have the same extension %s", path, other, user, u.Extension)
		}
		seen[u.Extension] = user
	}
	return &c, nil
}

func (c *Config) loadRegister(path string) error {
	if c.SIP.Listen == "" {
		c.SIP.Listen = "0.0.0.0:5070"
	}
	if c.SIP.Advertise == "" {
		c.SIP.Advertise = c.SIP.Listen
	}
	if c.SIP.PickupPrefix == "" {
		c.SIP.PickupPrefix = "pickup-"
	}
	if c.SIP.Expires == 0 {
		c.SIP.Expires = 300
	}
	for _, hp := range []string{c.SIP.Listen, c.SIP.Advertise} {
		if _, _, err := net.SplitHostPort(hp); err != nil {
			return fmt.Errorf("%s: sip.listen and sip.advertise are host:port (%q)", path, hp)
		}
	}
	if h, _, _ := net.SplitHostPort(c.SIP.Advertise); h == "0.0.0.0" || h == "::" {
		return fmt.Errorf("%s: sip.advertise must be an address the PBX can reach, not %s", path, h)
	}
	if len(c.SIP.TrunkFrom) == 0 {
		return fmt.Errorf("%s: sip.trunk_from is needed: where livekit-sip's INVITEs come from", path)
	}
	if _, err := parseNetworks(c.SIP.TrunkFrom); err != nil {
		return fmt.Errorf("%s: sip.trunk_from: %w", path, err)
	}
	usernames := map[string]bool{}
	for user, u := range c.Users {
		r := u.Register
		if r == nil {
			continue
		}
		if r.Server == "" {
			return fmt.Errorf("%s: users.%s.register.server is missing", path, user)
		}
		if r.Username == "" {
			r.Username = u.Extension
		}
		switch r.Transport {
		case "":
			r.Transport = "udp"
		case "udp", "tcp", "tls":
		default:
			return fmt.Errorf("%s: users.%s.register.transport is udp, tcp or tls", path, user)
		}
		if usernames[r.Username] {
			return fmt.Errorf("%s: two users register as %s", path, r.Username)
		}
		usernames[r.Username] = true
		env := "SIPBRIDGE_SIP_PASSWORD_" + u.Extension
		if r.password = os.Getenv(env); r.password == "" {
			return fmt.Errorf("%s: users.%s registers, but %s (environment) is empty", path, user, env)
		}
	}
	if len(usernames) == 0 && (len(c.LoginsAllowed) == 0 || c.credentialsKey == "") {
		return fmt.Errorf("%s: pbx.mode is register, but no user has register: set up, and logins through the bot are off (logins_allowed, SIPBRIDGE_CREDENTIALS_KEY)", path)
	}
	return nil
}

// parseNetworks reads addresses and CIDR networks.
func parseNetworks(list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range list {
		if ip, err := netip.ParseAddr(s); err == nil {
			ip = ip.Unmap()
			out = append(out, netip.PrefixFrom(ip, ip.BitLen()))
			continue
		}
		n, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("%q is neither an address nor a network like 192.0.2.0/24", s)
		}
		out = append(out, n.Masked())
	}
	return out, nil
}
