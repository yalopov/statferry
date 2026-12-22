package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCompanionMappingAndStateIsolation(t *testing.T) {
	gatewayDir, companionDir := t.TempDir(), t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(gatewayDir, alias); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(gatewayDir, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	gateway := []Port{{Slot: 5, Role: "wan", CounterSource: "wan-test"}}
	if err := validatePorts(gateway, true); err != nil {
		t.Fatal(err)
	}
	if err := validatePorts(gateway, false); err == nil {
		t.Fatal("gateway-only deployment still needs a LAN mapping")
	}
	if err := validatePorts(append(gateway, Port{Slot: 1, Role: "lan", CounterSource: "bridge-test"}), true); err == nil {
		t.Fatal("companion layout accepted a duplicate LAN accounting layer")
	}
	for _, fixture := range []struct {
		name  string
		dir   string
		ports []LANPort
		valid bool
	}{
		{"distinct sources", companionDir, []LANPort{{Slot: 2, CounterSource: "lan-a"}, {Slot: 8, CounterSource: "lan-b"}}, true},
		{"first LAN position", companionDir, []LANPort{{Slot: 1, CounterSource: "lan-a"}}, true},
		{"combo position", companionDir, []LANPort{{Slot: 9, CounterSource: "lan-a"}}, false},
		{"repeated position", companionDir, []LANPort{{Slot: 2, CounterSource: "lan-a"}, {Slot: 2, CounterSource: "lan-b"}}, false},
		{"repeated LAN source", companionDir, []LANPort{{Slot: 2, CounterSource: "lan-a"}, {Slot: 8, CounterSource: "lan-a"}}, false},
		{"repeated WAN source", companionDir, []LANPort{{Slot: 2, CounterSource: "wan-test"}}, false},
		{"automatic mapping", companionDir, nil, true},
		{"state alias", alias, []LANPort{{Slot: 2, CounterSource: "lan-a"}}, false},
		{"nested state", nested, []LANPort{{Slot: 2, CounterSource: "lan-a"}}, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			cfg := Companion{StateDir: fixture.dir, Ports: fixture.ports}
			if err := cfg.validate(gatewayDir, gateway); (err == nil) != fixture.valid {
				t.Fatalf("validation = %v, want valid=%t", err, fixture.valid)
			}
		})
	}
}

func TestWiredClientScopeValidation(t *testing.T) {
	for _, tc := range []struct {
		settings WiredClients
		valid    bool
	}{
		{WiredClients{Bridge: "bridge-test"}, true},
		{WiredClients{Bridge: "bridge-test", UntaggedVLAN: 4094}, true},
		{WiredClients{}, false},
		{WiredClients{Bridge: "bridge-test\n"}, false},
		{WiredClients{Bridge: "bridge-test", UntaggedVLAN: -1}, false},
		{WiredClients{Bridge: "bridge-test", UntaggedVLAN: 4095}, false},
	} {
		if err := tc.settings.Validate(); (err == nil) != tc.valid {
			t.Errorf("scope %+v validation = %v, want valid=%t", tc.settings, err, tc.valid)
		}
	}
}

func TestLogicalUplinkConfiguration(t *testing.T) {
	gatewayDir := t.TempDir()
	cfg := Companion{
		StateDir:      t.TempDir(),
		Ports:         []LANPort{{Slot: 2, CounterSource: "lan"}},
		LogicalUplink: &LogicalUplink{GatewayMAC: "02:00:00:00:00:01", CompanionMAC: "02:00:00:00:00:02"},
	}
	wan := []Port{{Slot: 5, Role: "wan", CounterSource: "wan"}}
	if err := cfg.validate(gatewayDir, wan); err != nil {
		t.Fatal(err)
	}
	if err := cfg.validate(gatewayDir, []Port{{Slot: 6, Role: "wan", CounterSource: "wan"}}); err == nil {
		t.Fatal("logical uplink reused WAN port")
	}
	for _, mac := range []string{"", cfg.LogicalUplink.GatewayMAC, "03:00:00:00:00:02"} {
		cfg.LogicalUplink.CompanionMAC = mac
		if err := cfg.validate(gatewayDir, wan); err == nil {
			t.Errorf("accepted invalid companion identity %q", mac)
		}
	}
}

func TestAggregationUplink(t *testing.T) {
	c := Companion{Standalone: true, Profile: AggregationProfile, StateDir: t.TempDir(), Ports: []LANPort{{Slot: 1, CounterSource: "a"}, {Slot: 2, CounterSource: "b"}}}
	for _, tc := range []struct{ first, second, valid bool }{{false, false, false}, {true, false, true}, {true, true, false}} {
		c.Ports[0].Uplink, c.Ports[1].Uplink = tc.first, tc.second
		if err := c.validate("", nil); (err == nil) != tc.valid {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}
