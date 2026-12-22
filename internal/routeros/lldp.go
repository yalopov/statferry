package routeros

import (
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"statferry/internal/config"
	"statferry/internal/telemetry"
)

const lldpProjection = "=.proplist=interface,mac-address,lldp-chassis-id-subtype,lldp-chassis-id,lldp-port-id-subtype,lldp-port-id,lldp-port-description,lldp-system-name,lldp-ttl"

type lldpMapping struct {
	gateway    []config.Port
	identities []string
}

// ObserveLLDPOn binds detailed LLDP observations to existing physical port mappings.
func (c *Collector) ObserveLLDPOn(gateway []config.Port, identities ...string) {
	c.lldp = &lldpMapping{gateway: slices.Clone(gateway), identities: slices.Clone(identities)}
}

type lldpRow struct {
	neighbor telemetry.LLDPNeighbor
	scope    []string
}

func parseLLDP(fields map[string]string, observedAt time.Time) (telemetry.LLDPNeighbor, bool) {
	chassis, ok := clientMAC(fields["lldp-chassis-id"])
	if !ok {
		return telemetry.LLDPNeighbor{}, false
	}
	portID := lldpText(fields["lldp-port-id"], 255)
	if portID == "" {
		return telemetry.LLDPNeighbor{}, false
	}
	switch fields["lldp-chassis-id-subtype"] {
	case "mac-address", "4":
	case "local", "7":
		source, sourceOK := clientMAC(fields["mac-address"])
		remote, remoteOK := clientMAC(portID)
		switch fields["lldp-port-id-subtype"] {
		case "mac-address", "3":
		default:
			return telemetry.LLDPNeighbor{}, false
		}
		// A gateway can advertise its base MAC as the local chassis ID
		// while transmitting from a distinct per-port MAC.
		if !sourceOK || !remoteOK || source != remote {
			return telemetry.LLDPNeighbor{}, false
		}
	default:
		return telemetry.LLDPNeighbor{}, false
	}
	ttl, ok := parseRouterDuration(fields["lldp-ttl"])
	if !ok || ttl <= 0 || ttl > 65535*time.Second {
		return telemetry.LLDPNeighbor{}, false
	}
	return telemetry.LLDPNeighbor{Chassis: chassis, PortID: portID, PortDescription: lldpText(fields["lldp-port-description"], 255), ChassisDescription: lldpText(fields["lldp-system-name"], 255), ValidUntil: observedAt.Add(ttl)}, true
}

func lldpText(value string, limit int) string {
	if len(value) > limit || !utf8.ValidString(value) || strings.TrimSpace(value) == "" || strings.ContainsFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return ""
	}
	return value
}

// Decode only when the RouterOS comma-delimited string has exactly one
// decomposition into current interface names. A name can itself contain commas.
func lldpScope(value string, names map[string]int) []string {
	if len(value) == 0 || len(value) > 1024 {
		return nil
	}
	type path struct {
		count int
		next  int
	}
	paths := make([]path, len(value)+1)
	paths[len(value)].count = 1
	for i := len(value) - 1; i >= 0; i-- {
		if i > 0 && value[i-1] != ',' {
			continue
		}
		for j := i + 1; j <= len(value); j++ {
			if j < len(value) && value[j] != ',' {
				continue
			}
			next := j
			if j < len(value) {
				next++
				if next == len(value) {
					continue
				}
			}
			if n := names[value[i:j]]; n > 0 && paths[next].count > 0 {
				paths[i].count += min(n, 2) * paths[next].count
				paths[i].next = next
				if paths[i].count > 1 {
					paths[i].count = 2
					break
				}
			}
		}
	}
	if paths[0].count != 1 {
		return nil
	}
	var scope []string
	for i := 0; i < len(value); {
		next := paths[i].next
		end := next
		if next < len(value) {
			end--
		}
		scope = append(scope, value[i:end])
		i = next
	}
	return scope
}

type lldpMembership struct{ port, bridge string }

func (s session) lldpBridgeMembership() map[lldpMembership]int {
	if writeSentence(s.conn, "/interface/bridge/port/print", "=.proplist=bridge,interface,disabled,invalid") != nil {
		return nil
	}
	rows := make(map[lldpMembership]int)
	if err := s.readRows(func(row map[string]string) {
		key := lldpMembership{row["interface"], row["bridge"]}
		if flagUnset(row["disabled"]) && flagUnset(row["invalid"]) {
			rows[key]++
		} else {
			rows[key] += 2
		}
	}); err != nil {
		return nil
	}
	return rows
}

func (c *Collector) collectLLDP(s session, sample telemetry.Sample, names map[string]int, inventory []PhysicalPort) []telemetry.LLDPNeighbor {
	if c.lldp == nil {
		return nil
	}
	var flex [8]string
	if sample.CompanionLAN != nil {
		flex = *sample.CompanionLAN
	} else if c.companion != nil {
		for _, p := range c.companion.ports {
			flex[p.Slot-1] = p.CounterSource
		}
	}
	var sources []string
	for _, p := range c.lldp.gateway {
		if p.Role == "lan" {
			sources = append(sources, p.CounterSource)
		}
	}
	for _, source := range flex {
		if source != "" {
			sources = append(sources, source)
		}
	}
	if len(sources) == 0 {
		return nil
	}
	observedAt := time.Now()
	if writeSentence(s.conn, "/ip/neighbor/lldp/print", lldpProjection) != nil {
		return nil
	}
	var rows []lldpRow
	needsMembership := false
	if err := s.readTelemetryRows(func(fields map[string]string) {
		neighbor, ok := parseLLDP(fields, observedAt)
		source, _ := clientMAC(fields["mac-address"])
		if !ok || slices.Contains(c.lldp.identities, neighbor.Chassis) || slices.Contains(c.lldp.identities, source) {
			return
		}
		scope := lldpScope(fields["interface"], names)
		if len(scope) == 0 || !slices.ContainsFunc(scope, func(name string) bool { return slices.Contains(sources, name) }) {
			return
		}
		rows = append(rows, lldpRow{neighbor, scope})
		needsMembership = needsMembership || len(scope) > 1
	}, true); err != nil || len(rows) == 0 {
		return nil
	}
	if inventory == nil {
		var err error
		inventory, err = s.ethernetInventory("=.proplist=.id,name,default-name,running,disabled")
		if err != nil {
			return nil
		}
	}
	physical := make(map[string]PhysicalPort, len(inventory))
	byDefault := make(map[string]string, len(inventory))
	for _, port := range inventory {
		physical[port.Name] = port
		if !port.IdentityAmbiguous {
			byDefault[port.DefaultName] = port.Name
		}
	}
	// Count WAN and LAN claims too. Alias claims can conflict with a current
	// name even though only exactly mapped current names are eligible to publish.
	claims := map[string]int{}
	claim := func(source string) {
		if names[source] == 0 && byDefault[source] != "" {
			source = byDefault[source]
		}
		if source != "" {
			claims[source]++
		}
	}
	for _, p := range c.lldp.gateway {
		claim(p.CounterSource)
	}
	for _, source := range flex {
		claim(source)
	}
	up := map[string]bool{}
	for _, iface := range sample.Interfaces {
		port, ok := physical[iface.Name]
		if ok && !port.IdentityAmbiguous && port.LinkState == "up" && names[iface.Name] == 1 && claims[iface.Name] == 1 && iface.LinkState == telemetry.LinkUp && slices.Contains(sources, iface.Name) {
			up[iface.Name] = true
		}
	}
	var memberships map[lldpMembership]int
	if needsMembership && len(up) > 0 {
		memberships = s.lldpBridgeMembership()
	}
	if s.failed != nil && *s.failed {
		return nil
	}
	return resolveLLDP(rows, physical, up, memberships)
}

func resolveLLDP(rows []lldpRow, physical map[string]PhysicalPort, up map[string]bool, memberships map[lldpMembership]int) []telemetry.LLDPNeighbor {
	byPort := map[string]telemetry.LLDPNeighbor{}
	conflicts := map[string]bool{}
	byChassis := map[string]string{}
	shared := map[string]bool{}
	for _, row := range rows {
		var ingress string
		for _, name := range row.scope {
			if _, ok := physical[name]; ok {
				if ingress != "" {
					ingress = ""
					break
				}
				ingress = name
			}
		}
		if !up[ingress] {
			continue
		}
		seen := map[string]bool{}
		valid := true
		for _, name := range row.scope {
			if seen[name] || (name != ingress && memberships[lldpMembership{ingress, name}] != 1) {
				valid = false
				break
			}
			seen[name] = true
		}
		if !valid {
			continue
		}
		row.neighbor.Interface = ingress
		if old, exists := byPort[ingress]; exists && old != row.neighbor {
			conflicts[ingress] = true
		}
		byPort[ingress] = row.neighbor
		if other, exists := byChassis[row.neighbor.Chassis]; exists && other != ingress {
			shared[row.neighbor.Chassis] = true
		}
		byChassis[row.neighbor.Chassis] = ingress
	}
	var out []telemetry.LLDPNeighbor
	for port, row := range byPort {
		if !conflicts[port] && !shared[row.Chassis] {
			out = append(out, row)
		}
	}
	slices.SortFunc(out, func(a, b telemetry.LLDPNeighbor) int { return strings.Compare(a.Interface, b.Interface) })
	return out
}
