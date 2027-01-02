package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The quick start (example/) has to work with this version: its config is one that the bridge takes, the
// addresses that depend on each other match, and .env.example has every variable.
func TestExample(t *testing.T) {
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join("example", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	env := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^([A-Z_]+)=(.*)$`).FindAllStringSubmatch(read(".env.example"), -1) {
		if env[m[1]] = m[2]; m[2] == "" {
			env[m[1]] = strings.Repeat("s", 64)
		}
	}
	used := map[string]bool{}
	variable := regexp.MustCompile(`\$\{([A-Z_]+)(:\?|:-\$\{[A-Z_]+:\?\})?\}`)
	text := variable.ReplaceAllStringFunc(read("docker-compose.yml"), func(v string) string {
		for _, name := range regexp.MustCompile(`[A-Z_]+`).FindAllString(v, -1) {
			if used[name] = true; env[name] == "" {
				t.Errorf("%s isn't in .env.example", name)
			}
		}
		return env[variable.FindStringSubmatch(v)[1]]
	})
	for name := range env {
		if !used[name] {
			t.Errorf("%s in .env.example isn't used", name)
		}
	}

	var compose struct {
		Services map[string]struct {
			Environment map[string]string
			Networks    yaml.Node
		}
		Configs map[string]struct{ Content string }
	}
	if err := yaml.Unmarshal([]byte(text), &compose); err != nil {
		t.Fatal(err)
	}
	content := func(name string) string {
		if compose.Configs[name].Content == "" {
			t.Fatalf("no config %q", name)
		}
		return compose.Configs[name].Content
	}
	address := func(service string) string {
		var networks map[string]struct {
			Address string `yaml:"ipv4_address"`
		}
		node := compose.Services[service].Networks
		if err := node.Decode(&networks); err != nil {
			t.Fatal(err)
		}
		return networks["matrix"].Address
	}

	for name, value := range compose.Services["sip-bridge"].Environment {
		t.Setenv(name, value)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content("sip-bridge")), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.BotEncryption || os.Getenv("SIPBRIDGE_DOUBLE_PUPPET_TOKEN") == "" {
		t.Error("the bot's encryption or double puppeting is off")
	}
	if want := address("sip-bridge") + ":5070"; cfg.SIP.Advertise != want {
		t.Errorf("sip.advertise is %s, the bridge's address %s", cfg.SIP.Advertise, want)
	}
	if want := []string{address("livekit-sip")}; !slices.Equal(cfg.SIP.TrunkFrom, want) {
		t.Errorf("sip.trunk_from is %v, livekit-sip's address %v", cfg.SIP.TrunkFrom, want)
	}

	var trunk struct {
		Trunk struct{ Name, Address string }
	}
	if err := json.Unmarshal([]byte(content("trunk")), &trunk); err != nil {
		t.Fatal(err)
	}
	if trunk.Trunk.Name != cfg.LiveKit.OutboundTrunk || trunk.Trunk.Address != cfg.SIP.Advertise {
		t.Errorf("the trunk is %+v", trunk.Trunk)
	}

	var synapse struct {
		MatrixRTC struct {
			Transports []struct {
				URL string `yaml:"livekit_service_url"`
			}
		} `yaml:"matrix_rtc"`
		Experimental map[string]bool `yaml:"experimental_features"`
	}
	if err := yaml.Unmarshal([]byte(content("synapse")), &synapse); err != nil {
		t.Fatal(err)
	}
	if tr := synapse.MatrixRTC.Transports; len(tr) != 1 || tr[0].URL != cfg.LiveKit.ServiceURL {
		t.Errorf("Synapse's transports are %v, livekit.service_url %s", tr, cfg.LiveKit.ServiceURL)
	}
	for _, f := range []string{"msc2409_to_device_messages_enabled", "msc3202_transaction_extensions", "msc4190_enabled"} {
		if !synapse.Experimental[f] {
			t.Errorf("Synapse needs %s for the bot's encryption", f)
		}
	}
	for _, name := range []string{"sip-bridge-registration", "lk-jwt-registration", "double-puppet-registration", "livekit"} {
		var any map[string]any
		if err := yaml.Unmarshal([]byte(content(name)), &any); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	var element map[string]any
	if err := json.Unmarshal([]byte(content("element")), &element); err != nil {
		t.Error("element:", err)
	}
}
