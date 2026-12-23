package unifi

import (
	"encoding/json"
	"strconv"
	"time"

	"statferry/internal/config"
	"statferry/internal/identity"
	"statferry/internal/telemetry"
)

const companionPortCount = 10
const companionUplinkSlot = 10
const gatewayUplinkSlot = 6
const companionFirmwareVersion = "2.1.8.971"

type wiredMAC struct {
	MAC    string `json:"mac"`
	Age    int    `json:"age"`
	VLAN   int    `json:"vlan"`
	Static bool   `json:"static"`
	IP     string `json:"ip,omitempty"`
}

func buildCompanionPayload(record identity.Record, key string, ports []config.LANPort, wiredClients bool, started, now time.Time, snapshot func(time.Time) telemetry.Snapshot, peerMAC string) ([]byte, error) {
	return buildSwitchPayload(record, key, ports, wiredClients, started, now, snapshot, peerMAC, config.Companion{})
}
func buildSwitchPayload(record identity.Record, key string, ports []config.LANPort, wiredClients bool, started, now time.Time, snapshot func(time.Time) telemetry.Snapshot, peerMAC string, settings config.Companion) ([]byte, error) {
	fields := informIdentity(record, key, now)
	fields["model_display"], fields["version"] = "Switch Flex 2.5G 8 PoE", companionFirmwareVersion
	fields["hostname"], fields["ip"] = "StatFerry-LAN", "192.0.2.3"
	if settings.ManagementIP != "" {
		fields["ip"] = settings.ManagementIP
	}
	if settings.Hostname != "" {
		fields["hostname"] = settings.Hostname
	}
	aggregation := record.Model == identity.AggregationModel
	count, uplink := companionPortCount, companionUplinkSlot
	if aggregation {
		fields["model_display"], fields["version"] = "Switch Aggregation", "7.2.123.0"
		count, uplink = 8, 0
		for _, port := range ports {
			if port.Uplink {
				uplink = port.Slot
			}
		}
	}
	uptimeSeconds := int64(max(now.Sub(started), 0) / time.Second)
	fields["uptime"] = uptimeSeconds
	if !record.Session.Adopted {
		return json.Marshal(fields)
	}
	fields["name"] = "StatFerry LAN"
	if settings.Hostname != "" {
		fields["name"] = settings.Hostname
	}
	fields["ethernet_table"] = []map[string]any{{"mac": record.MAC, "name": "eth0", "num_port": count}}

	var sources [8]string
	for _, port := range ports {
		sources[port.Slot-1] = port.CounterSource
	}
	var measured telemetry.Snapshot
	if snapshot != nil {
		measured = snapshot(now)
		// Clear a previous reading when this poll has no fresh sensor data.
		fields["has_temperature"] = false
		if measured.Freshness == telemetry.Fresh && measured.DeviceTemperatureC != nil {
			fields["has_temperature"] = true
			fields["general_temperature"] = *measured.DeviceTemperatureC
		}
	}
	if settings.Standalone && measured.Freshness == telemetry.Fresh && measured.Resources != nil {
		populateResourceStats(fields, *measured.Resources, int64(measured.Resources.Uptime/time.Second))
	}
	if !aggregation && measured.Freshness == telemetry.Fresh && measured.PoEBudgetWatts != nil {
		fields["total_max_power"] = *measured.PoEBudgetWatts
	}
	if !aggregation && measured.CompanionLAN != nil {
		sources = *measured.CompanionLAN
	}
	clients := make(map[string][]wiredMAC)
	if wiredClients && measured.Freshness == telemetry.Fresh {
		for _, client := range measured.WiredClients {
			row := wiredMAC{MAC: client.MAC, VLAN: client.VLAN}
			if client.IPv4.Is4() {
				row.IP = client.IPv4.String()
			}
			clients[client.Interface] = append(clients[client.Interface], row)
		}
	}
	portTable := make([]map[string]any, 0, count)
	for slot := 1; slot <= count; slot++ {
		row := map[string]any{
			"ifname": "eth" + strconv.Itoa(slot-1), "name": "Port " + strconv.Itoa(slot),
			"port_idx": slot, "media": "2.5GbE", "is_uplink": slot == uplink,
		}
		switch {
		case aggregation:
			row["media"] = "SFP+"
		// The controller uses separate positions for the RJ45 and SFP+
		// sides of the same combo uplink. Only the SFP+ side is linked.
		case slot == 9:
			row["media"] = "10GbE"
		case slot == companionUplinkSlot:
			row["media"] = "SFP+"
			if peerMAC != "" {
				row["up"] = true
			}
		default:
			row["poe_caps"] = 7
		}
		if slot <= len(sources) && (sources[slot-1] != "" || measured.CompanionLAN != nil) {
			source := sources[slot-1]
			if wiredClients {
				// An empty array explicitly withdraws this port's observations.
				row["mac_table"] = []wiredMAC{}
			}
			if measured.Freshness == telemetry.Fresh {
				if stats, found := measured.Interface(source); found {
					addPortStats(row, stats)
					addPortSTP(row, stats)
					if sfp := stats.SFP; aggregation && sfp != nil && stats.LinkState == telemetry.LinkUp {
						if sfp.RXPowerDBm != nil {
							row["sfp_rxpower"] = *sfp.RXPowerDBm
						}
						if sfp.TXPowerDBm != nil {
							row["sfp_txpower"] = *sfp.TXPowerDBm
						}
						if sfp.TemperatureC != nil {
							row["sfp_temperature"] = *sfp.TemperatureC
						}
						if sfp.Vendor != "" {
							row["sfp_vendor"] = sfp.Vendor
						}
					}
					if stats.LoopProtected && stats.LinkState == telemetry.LinkDown {
						// Observed Loop Protect shutdown, not an instruction
						// to recover the port or a general health score.
						row["error_disabled"], row["error_disabled_reason"] = true, 1
					}
					if !aggregation && stats.PoE != nil {
						if stats.PoE.StandardPoE {
							switch stats.PoE.ConfiguredMode {
							case "auto-on":
								row["poe_mode"] = "auto"
								// UniFi's live Power column substitutes zero for a missing reading.
								// Show it only when delivery and the measurement are both known.
								if stats.PoE.Delivering != nil && *stats.PoE.Delivering && stats.PoE.Watts != nil {
									row["poe_enable"] = true
								}
							case "off":
								row["poe_mode"] = "off"
								if stats.PoE.Delivering == nil || !*stats.PoE.Delivering {
									row["poe_enable"] = false
								}
							}
						}
						if stats.PoE.Delivering != nil {
							row["poe_good"] = *stats.PoE.Delivering
						}
						if stats.PoE.Watts != nil {
							row["poe_power"] = strconv.FormatFloat(*stats.PoE.Watts, 'f', -1, 64)
						}
					}
					if slot != uplink && stats.LinkState == telemetry.LinkUp && len(clients[source]) > 0 {
						row["mac_table"] = clients[source]
					}
				}
			}
		}
		portTable = append(portTable, row)
	}
	if aggregation && uplink > 0 {
		name := "eth" + strconv.Itoa(uplink-1)
		fields["uplink"] = name
		if stats, ok := measured.Interface(sources[uplink-1]); ok && measured.Freshness == telemetry.Fresh {
			row := map[string]any{"name": name, "mac": record.MAC, "num_port": 1}
			addPortStats(row, stats)
			fields["if_table"] = []map[string]any{row}
		}
	}
	if peerMAC != "" {
		// The configured adopted pair shares this RouterOS snapshot.
		if measured.Freshness == telemetry.Fresh && measured.Resources != nil {
			populateResourceStats(fields, *measured.Resources, uptimeSeconds)
		}
		populateLogicalPeer(fields, peerMAC, companionUplinkSlot, gatewayUplinkSlot)
		fields["uplink"] = "eth9"
		fields["if_table"] = []map[string]any{{"name": "eth9", "mac": record.MAC, "num_port": 1, "up": true}}
	}
	for i, source := range sources {
		appendObservedLLDP(fields, measured, now, source, i+1, record.MAC, peerMAC)
	}
	fields["port_table"] = portTable
	return json.Marshal(fields)
}

// UniFi resolves the logical peer from reciprocal LLDP-shaped hints. The
// descriptions identify these as configured links, not physical observations.
func populateLogicalPeer(fields map[string]any, peerMAC string, localSlot, remoteSlot int) {
	fields["lldp_table"] = []map[string]any{{
		"local_port_idx": localSlot, "local_port_name": "eth" + strconv.Itoa(localSlot-1), "is_wired": true,
		"chassis_id": peerMAC, "chassis_descr": "StatFerry logical uplink",
		"port_id": "eth" + strconv.Itoa(remoteSlot-1), "port_descr": "Logical port " + strconv.Itoa(remoteSlot),
	}}
}
