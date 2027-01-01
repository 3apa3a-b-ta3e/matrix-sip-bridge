package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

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
		CallsFrom    []string `yaml:"calls_from"`    // more addresses (or networks) calls in come from than the accounts' servers
		PickupPrefix string   `yaml:"pickup_prefix"` // default "pickup-"
		Expires      int      `yaml:"expires"`       // registration lifetime asked for, default 300 s
		// TLS accounts: the PBX's certificate is checked against the system's CAs and, if set,
		// those in tls_ca (a PEM file: a private CA, or a self-signed PBX's own certificate).
		// tls_insecure: not checked at all (encrypted, but anyone in between can listen).
		TLSCA       string `yaml:"tls_ca"`
		TLSInsecure bool   `yaml:"tls_insecure"`
	} `yaml:"sip"`
	// How callers' numbers, and those typed after call-to, are written here (callerid.go)
	NumberRules []NumberRule `yaml:"number_rules"`
	// Where numbers for Prometheus are served (metrics.go), if set: address:port, path /metrics
	Metrics struct {
		Listen string `yaml:"listen"`
	} `yaml:"metrics"`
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
	puppetToken   string // empty: the bridge can't accept its invitations for the users (puppet.go)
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

// ConfigError is everything that is wrong with the configuration, so that it can be put right at once.
type ConfigError struct {
	Path     string
	Problems []string // in the file
	Missing  []string // in the environment: secrets
}

func (e *ConfigError) Error() string {
	return e.Path + ": " + strings.Join(append(slices.Clone(e.Problems), e.Missing...), "; ")
}

func (e *ConfigError) add(format string, args ...any) {
	e.Problems = append(e.Problems, fmt.Sprintf(format, args...))
}

// check adds err, if there is one; where: the option, unless err names it.
func (e *ConfigError) check(where string, err error) {
	switch {
	case err == nil:
	case where == "":
		e.add("%v", err)
	default:
		e.add("%s: %v", where, err)
	}
}

// LoadConfig reads the config file, fills in defaults and the secrets from the environment, and checks
// it all. Its error is a *ConfigError, unless the file can't be read.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	bad := &ConfigError{Path: path}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true) // a misspelt option would be ignored otherwise
	var types *yaml.TypeError
	switch err := dec.Decode(&c); {
	case err == nil, errors.Is(err, io.EOF): // EOF: an empty file
	case errors.As(err, &types): // the rest of the file has been read
		for _, e := range types.Errors {
			bad.add("%s", unknownField.ReplaceAllString(e, "there is no option $1 here"))
		}
	default:
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.defaults()
	c.environment(bad)
	c.validate(bad)
	if len(bad.Problems)+len(bad.Missing) > 0 {
		sort.Strings(bad.Problems)
		sort.Strings(bad.Missing)
		return nil, bad
	}
	return &c, nil
}

// yaml's "line 5: field server_allowed not found in type main.Config"
var unknownField = regexp.MustCompile(`(?s)field (\S+) not found in type .*`)

func (c *Config) defaults() {
	set := func(p *string, v string) {
		if *p == "" {
			*p = v
		}
	}
	set(&c.PBX.Mode, "ari")
	set(&c.ARI.App, "sip-bridge")
	set(&c.ARI.PickupPrefix, "*7718")
	set(&c.LiveKit.PickupTrunk, c.LiveKit.OutboundTrunk)
	if c.LiveKit.RingSeconds == 0 {
		c.LiveKit.RingSeconds = 45
	}
	set(&c.StatePath, "/data/rooms.json")
	set(&c.CryptoPath, filepath.Join(filepath.Dir(c.StatePath), "crypto.db"))
	set(&c.LoginsPath, filepath.Join(filepath.Dir(c.StatePath), "logins.json"))
	if c.PBX.Mode != "register" {
		return
	}
	set(&c.SIP.Listen, "0.0.0.0:5070")
	set(&c.SIP.Advertise, c.SIP.Listen)
	set(&c.SIP.PickupPrefix, "pickup-")
	if c.SIP.Expires == 0 {
		c.SIP.Expires = 300
	}
	for _, u := range c.Users {
		if u.Register != nil {
			set(&u.Register.Username, u.Extension)
			set(&u.Register.Transport, "udp")
		}
	}
}

// environment reads the secrets.
func (c *Config) environment(bad *ConfigError) {
	need := func(name, what string) string {
		v := os.Getenv(name)
		if v == "" {
			bad.Missing = append(bad.Missing, name+" (environment) is empty: "+what)
		}
		return v
	}
	c.livekitSecret = need("SIPBRIDGE_LIVEKIT_SECRET", "the secret of livekit.api_key")
	if c.ARI.URL != "" {
		c.ariPassword = os.Getenv("SIPBRIDGE_ARI_PASSWORD")
		if c.ARI.User == "" || c.ariPassword == "" {
			// Calls out still work: a missing secret shouldn't take the whole bridge down
			c.ARIOff = "ari.url is set, but ari.user or SIPBRIDGE_ARI_PASSWORD (environment) is empty"
		}
	}
	c.credentialsKey = os.Getenv("SIPBRIDGE_CREDENTIALS_KEY")
	c.puppetToken = os.Getenv("SIPBRIDGE_DOUBLE_PUPPET_TOKEN")
	if c.PBX.Mode != "register" {
		return
	}
	accounts := 0
	for user, u := range c.Users {
		if u.Register != nil {
			accounts++
			u.Register.password = need("SIPBRIDGE_SIP_PASSWORD_"+u.Extension, "users."+user+" registers")
		}
	}
	switch {
	case accounts > 0:
	case len(c.LoginsAllowed) == 0:
		bad.add("pbx.mode is register, but no user has register: set up, and nobody may log in through the bot (logins_allowed)")
	case c.credentialsKey == "":
		need("SIPBRIDGE_CREDENTIALS_KEY", "nobody can log in through the bot, and no user has register: set up")
	}
}

// Ring times: shorter ones are over before anyone can answer, and clients stop ringing after two
// minutes at the latest (MSC4075).
const minRing, maxRing = 5, 120

var (
	userIDRE = regexp.MustCompile(`^@[^:\s]+:[^\s/]+$`)
	domainRE = regexp.MustCompile(`^[A-Za-z0-9.-]+(:[0-9]+)?$`)
	hostRE   = regexp.MustCompile(`^[A-Za-z0-9_]([A-Za-z0-9_.-]*[A-Za-z0-9_.])?$`)
)

func (c *Config) validate(bad *ConfigError) {
	for name, v := range map[string]string{
		"homeserver.url": c.Homeserver.URL, "homeserver.domain": c.Homeserver.Domain,
		"appservice.listen": c.AppService.Listen, "appservice.registration": c.AppService.Registration,
		"livekit.url": c.LiveKit.URL, "livekit.api_key": c.LiveKit.APIKey,
		"livekit.service_url": c.LiveKit.ServiceURL, "livekit.outbound_trunk": c.LiveKit.OutboundTrunk,
	} {
		if v == "" {
			bad.add("%s is missing", name)
		}
	}
	bad.check("homeserver.url", checkURL(c.Homeserver.URL, "http", "https"))
	bad.check("livekit.url", checkURL(c.LiveKit.URL, "http", "https", "ws", "wss"))
	bad.check("livekit.service_url", checkURL(c.LiveKit.ServiceURL, "http", "https"))
	bad.check("ari.url", checkURL(c.ARI.URL, "http", "https"))
	if d := c.Homeserver.Domain; d != "" && !domainRE.MatchString(d) {
		bad.add("homeserver.domain is the part after the colon in user IDs, like example.com, not %q", d)
	}
	if c.AppService.Listen != "" {
		bad.check("appservice.listen", checkHostPort(c.AppService.Listen))
	}
	if c.Metrics.Listen != "" {
		bad.check("metrics.listen", checkHostPort(c.Metrics.Listen))
	}
	if r := c.LiveKit.RingSeconds; r < minRing || r > maxRing {
		bad.add("livekit.ring_seconds must be from %d to %d, not %d", minRing, maxRing, r)
	}
	bad.check("", c.Dialling.compile("dialling"))
	bad.check("", c.Limits.check())
	for i := range c.NumberRules {
		bad.check("number_rules", c.NumberRules[i].compile())
	}
	for _, p := range c.LoginsAllowed {
		if server, whole := strings.CutPrefix(p, "*:"); p != "*" && !userIDRE.MatchString(p) && !(whole && domainRE.MatchString(server)) {
			bad.add(`logins_allowed: %q is neither a user ID nor "*:<server>" nor "*"`, p)
		}
	}
	for _, e := range c.ServersAllowed {
		_, notNet := parseNetworks([]string{e})
		if e != "public" && notNet != nil && (strings.Contains(e, "/") || !hostRE.MatchString(e)) {
			bad.add(`servers_allowed: %q is neither a host name (without a port) nor an address nor a network like 192.0.2.0/24 nor "public"`, e)
		}
	}
	extensions := map[string]string{}
	for _, user := range slices.Sorted(maps.Keys(c.Users)) {
		u := c.Users[user]
		if !userIDRE.MatchString(user) {
			bad.add("users: %q isn't a user ID like @alice:example.com", user)
		}
		bad.check("", u.Dialling.compile("users."+user))
		c.Users[user] = u
		if !extRE.MatchString(u.Extension) {
			bad.add("users.%s.extension must be 2-6 digits", user)
		} else if other, dup := extensions[u.Extension]; dup {
			bad.add("users %s and %s have the same extension %s", other, user, u.Extension)
		}
		extensions[u.Extension] = user
	}
	switch c.PBX.Mode {
	case "ari":
	case "register":
		c.validateRegister(bad)
	default:
		bad.add("pbx.mode must be ari or register, not %q", c.PBX.Mode)
	}
}

func (c *Config) validateRegister(bad *ConfigError) {
	bad.check("sip.listen", checkHostPort(c.SIP.Listen))
	bad.check("sip.advertise", checkHostPort(c.SIP.Advertise))
	if h, _, _ := net.SplitHostPort(c.SIP.Advertise); h == "0.0.0.0" || h == "::" {
		bad.add("sip.advertise must be an address the PBX can reach, not %s", h)
	}
	if len(c.SIP.TrunkFrom) == 0 {
		bad.add("sip.trunk_from is needed: where livekit-sip's INVITEs come from")
	}
	_, err := parseNetworks(c.SIP.TrunkFrom)
	bad.check("sip.trunk_from", err)
	_, err = parseNetworks(c.SIP.CallsFrom)
	bad.check("sip.calls_from", err)
	if c.SIP.Expires < 30 || c.SIP.Expires > 86400 {
		bad.add("sip.expires must be from 30 to 86400 seconds, not %d", c.SIP.Expires)
	}
	usernames := map[string]bool{}
	for _, user := range slices.Sorted(maps.Keys(c.Users)) {
		r := c.Users[user].Register
		if r == nil {
			continue
		}
		if r.Server == "" {
			bad.add("users.%s.register.server is missing", user)
		}
		if r.Transport != "udp" && r.Transport != "tcp" && r.Transport != "tls" {
			bad.add("users.%s.register.transport is udp, tcp or tls, not %q", user, r.Transport)
		}
		if usernames[r.Username] {
			bad.add("two users register as %s", r.Username)
		}
		usernames[r.Username] = true
	}
}

// checkURL: raw is empty (something else says so if it is needed) or a URL with a host.
func checkURL(raw string, schemes ...string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || !slices.Contains(schemes, u.Scheme) {
		return fmt.Errorf("%q isn't a URL like %s://host:port", raw, schemes[0])
	}
	return nil
}

func checkHostPort(s string) error {
	_, port, err := net.SplitHostPort(s)
	if err != nil {
		return fmt.Errorf("must be address:port, like 0.0.0.0:5070, not %q", s)
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return fmt.Errorf("%q isn't a port", port)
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
