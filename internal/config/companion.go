package config

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"statferry/internal/identity"
)

const AggregationProfile = "usw-aggregation"

// Companion enables an independently adopted device on the same controller.
type Companion struct {
	ManagementIP  string         `yaml:"management_ip"`
	Hostname      string         `yaml:"hostname"`
	CRS309Uplink  int            `yaml:"crs309_uplink"`
	MetricsListen string         `yaml:"metrics_listen"`
	Profile       string         `yaml:"profile"`
	Standalone    bool           `yaml:"standalone"`
	MAC           string         `yaml:"mac"`
	StateDir      string         `yaml:"state_dir"`
	Ports         []LANPort      `yaml:"ports"`
	WiredClients  *WiredClients  `yaml:"wired_clients"`
	LogicalUplink *LogicalUplink `yaml:"logical_uplink"`
}

// LogicalUplink selects the exact adopted pair for the logical SFP+ link.
type LogicalUplink struct {
	GatewayMAC   string `yaml:"gateway_mac"`
	CompanionMAC string `yaml:"companion_mac"`
}

type LANPort struct {
	Uplink        bool   `yaml:"uplink"`
	Slot          int    `yaml:"slot"`
	CounterSource string `yaml:"counter_source"`
}

// WiredClients selects the bridge and, optionally, the VLAN for untagged FDB rows.
type WiredClients struct {
	Bridge       string `yaml:"bridge"`
	UntaggedVLAN int    `yaml:"untagged_vlan"`
}

func (c Companion) validate(gatewayDir string, gatewayPorts []Port) error {
	return c.validateWithDirectoryCheck(gatewayDir, gatewayPorts, writableDirectory)
}

func (c Companion) validateWithDirectoryCheck(gatewayDir string, gatewayPorts []Port, directoryCheck func(string) bool) error {
	if !filepath.IsAbs(c.StateDir) || filepath.Clean(c.StateDir) == string(filepath.Separator) {
		return errors.New("companion.state_dir must be an absolute path to a dedicated directory")
	}
	if !c.Standalone && !separateStateDirectories(gatewayDir, c.StateDir) {
		return errors.New("unifi.state_dir and companion.state_dir must be separate existing directories")
	}
	if !directoryCheck(c.StateDir) {
		return errors.New("companion.state_dir must be an existing writable directory")
	}
	sources := make(map[string]bool, len(gatewayPorts)+len(c.Ports))
	for _, port := range gatewayPorts {
		if c.LogicalUplink != nil && port.Slot == 6 {
			return errors.New("companion.logical_uplink requires gateway port 6 to be free of WAN mappings")
		}
		sources[port.CounterSource] = true
	}
	if c.Profile != "" && (c.Profile != AggregationProfile || !c.Standalone) {
		return errors.New("companion.profile only supports usw-aggregation in standalone mode")
	}
	if !c.Standalone && (c.ManagementIP != "" || c.Hostname != "" || c.MetricsListen != "") {
		return errors.New("switch metadata and metrics require standalone mode")
	}
	if c.ManagementIP != "" {
		ip, err := netip.ParseAddr(c.ManagementIP)
		if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
			return errors.New("companion.management_ip requires a unicast IPv4 address")
		}
	}
	if c.Hostname != "" && (!validHost(c.Hostname) || strings.Contains(c.Hostname, ".")) {
		return errors.New("companion.hostname requires a single DNS label")
	}
	if c.MetricsListen != "" {
		addr, err := netip.ParseAddrPort(c.MetricsListen)
		if err != nil || addr.Port() == 0 || addr.Addr().IsMulticast() {
			return errors.New("companion.metrics_listen requires a bind IP and port")
		}
	}
	if c.CRS309Uplink != 0 && (c.Profile != AggregationProfile || len(c.Ports) != 0 || c.CRS309Uplink < 1 || c.CRS309Uplink > 8) {
		return errors.New("crs309_uplink requires usw-aggregation, a slot from 1 to 8 and no explicit ports")
	}
	uplinks := 0
	var slots [9]bool
	for _, port := range c.Ports {
		if port.Slot < 1 || port.Slot > 8 || slots[port.Slot] {
			return errors.New("companion.ports.slot must be unique and between 1 and 8")
		}
		if !validCounterSource(port.CounterSource) || sources[port.CounterSource] {
			return errors.New("companion.ports.counter_source must be a valid interface name and unique across both devices")
		}
		if port.Uplink {
			uplinks++
		}
		slots[port.Slot], sources[port.CounterSource] = true, true
	}
	if c.Profile == AggregationProfile && c.CRS309Uplink == 0 && uplinks != 1 {
		return errors.New("usw-aggregation requires one mapped uplink")
	}
	if c.Profile == "" && uplinks != 0 {
		return errors.New("physical uplink requires usw-aggregation")
	}
	if c.MAC != "" && !identity.ValidCompanionMAC(c.MAC) {
		return errors.New("companion.mac must be a canonical nonzero unicast MAC address")
	}
	if link := c.LogicalUplink; link != nil {
		if c.MAC != "" && c.MAC != link.CompanionMAC {
			return errors.New("companion.logical_uplink.companion_mac must match companion.mac")
		}
		if !validUplinkMAC(link.GatewayMAC) || (c.MAC == "" && !validUplinkMAC(link.CompanionMAC)) || link.GatewayMAC == link.CompanionMAC {
			return errors.New("companion.logical_uplink requires distinct canonical unicast MAC addresses (locally administered unless companion.mac is set for the companion)")
		}
	}
	if c.WiredClients != nil {
		return c.WiredClients.validate(!c.Standalone && len(gatewayPorts) == 0)
	}
	return nil
}

func (c WiredClients) Validate() error {
	return c.validate(false)
}

func (c WiredClients) validate(autoBridge bool) error {
	if !(autoBridge && c.Bridge == "") && !validCounterSource(c.Bridge) {
		return errors.New("companion.wired_clients.bridge must be a valid bridge name")
	}
	if c.UntaggedVLAN < 0 || c.UntaggedVLAN > 4094 {
		return errors.New("companion.wired_clients.untagged_vlan must be zero or a VLAN ID from 1 to 4094")
	}
	return nil
}

func separateStateDirectories(first, second string) bool {
	first, err := filepath.EvalSymlinks(first)
	if err != nil {
		return false
	}
	second, err = filepath.EvalSymlinks(second)
	if err != nil {
		return false
	}
	a, aErr := os.Stat(first)
	b, bErr := os.Stat(second)
	if aErr != nil || bErr != nil || !a.IsDir() || !b.IsDir() || os.SameFile(a, b) {
		return false
	}
	sep := string(filepath.Separator)
	return !strings.HasPrefix(first, second+sep) && !strings.HasPrefix(second, first+sep)
}

func validUplinkMAC(value string) bool {
	mac, err := net.ParseMAC(value)
	return err == nil && len(mac) == 6 && mac[0]&3 == 2 && mac.String() == value
}
