package unifi

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"statferry/internal/config"
	"statferry/internal/identity"
	"statferry/internal/telemetry"
)

func TestCompanionPortMeasurements(t *testing.T) {
	now := time.Unix(100, 0)
	tracker, err := telemetry.NewTracker(3 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var mappings []config.LANPort
	var before, after []telemetry.Interface
	for slot := 1; slot <= 8; slot++ {
		name := "lan-" + strconv.Itoa(slot)
		mappings = append(mappings, config.LANPort{Slot: slot, CounterSource: name})
		before = append(before, telemetry.Interface{Name: name, RXBytes: uint64(slot) * 100, TXBytes: uint64(slot) * 200})
		if slot != 8 {
			row := telemetry.Interface{Name: name, LinkState: telemetry.LinkUp, RXBytes: uint64(slot) * 110, TXBytes: uint64(slot) * 220}
			if slot == 2 {
				row.LinkSpeedMbps = 100
			}
			if slot == 3 {
				row.LinkDuplex = telemetry.DuplexFull
			}
			if slot == 4 {
				row.LinkDuplex = telemetry.DuplexHalf
			}
			after = append(after, row)
		}
	}
	tracker.Observe(telemetry.Sample{ObservedAt: now.Add(-time.Second), Interfaces: before})
	tracker.Observe(telemetry.Sample{ObservedAt: now, Interfaces: after})
	record := identity.Record{Model: identity.CompanionModel, Session: identity.Session{Adopted: true}}
	for _, elapsed := range []time.Duration{0, 4 * time.Second} {
		payload, err := buildCompanionPayload(record, adoptedKey, mappings, false, now, now.Add(elapsed), tracker.Snapshot, "")
		if err != nil {
			t.Fatal(err)
		}
		fields := decodePayload(t, payload)
		for _, key := range []string{"lldp_table", "uplink", "if_table", "network_table", "system-stats"} {
			if _, found := fields[key]; found {
				t.Errorf("companion reported unmeasured %s", key)
			}
		}
		ports := fields["port_table"].([]any)
		if len(ports) != 10 {
			t.Fatalf("expected eight LAN positions and two combo media positions, got %d", len(ports))
		}
		for i, raw := range ports {
			row := raw.(map[string]any)
			slot := i + 1
			media := "2.5GbE"
			switch slot {
			case 9:
				media = "10GbE"
			case 10:
				media = "SFP+"
			}
			if row["port_idx"] != json.Number(strconv.Itoa(slot)) || row["is_uplink"] != (slot == 10) || row["media"] != media {
				t.Fatalf("incorrect model layout at position %d", slot)
			}
			var wantSpeed any
			if elapsed == 0 && slot == 2 {
				wantSpeed = json.Number("100")
			}
			var wantDuplex any
			if elapsed == 0 {
				switch slot {
				case 3:
					wantDuplex = true
				case 4:
					wantDuplex = false
				}
			}
			duplex, present := row["full_duplex"]
			if row["speed"] != wantSpeed || duplex != wantDuplex || present != (wantDuplex != nil) || row["poe_enable"] != nil {
				t.Fatalf("unexpected physical state for slot %d: speed=%v duplex=%v", slot, row["speed"], duplex)
			}
			if _, exists := row["mac_table"]; exists {
				t.Fatal("reported clients without opt-in")
			}
			if elapsed != 0 || slot >= 8 {
				if row["rx_bytes"] != nil || row["tx_bytes"] != nil || row["rx_rate"] != nil || row["tx_rate"] != nil || row["up"] != nil {
					t.Fatalf("reported unavailable counters or link for position %d", slot)
				}
			} else if row["rx_bytes"] != json.Number(strconv.Itoa(slot*110)) || row["tx_bytes"] != json.Number(strconv.Itoa(slot*220)) ||
				row["rx_rate"] != json.Number(strconv.Itoa(slot*80)) || row["tx_rate"] != json.Number(strconv.Itoa(slot*160)) || row["up"] != true {
				t.Fatalf("incorrect measurement for position %d", slot)
			}
		}
	}
}

func TestCompanionWiredClientUpdates(t *testing.T) {
	now := time.Unix(100, 0)
	tracker, err := telemetry.NewTracker(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	mappings := []config.LANPort{{Slot: 2, CounterSource: "lan-a"}, {Slot: 3, CounterSource: "lan-b"}}
	record := identity.Record{Model: identity.CompanionModel, Session: identity.Session{Adopted: true}}
	sample := telemetry.Sample{
		ObservedAt: now,
		Interfaces: []telemetry.Interface{{Name: "lan-a", LinkState: telemetry.LinkUp}, {Name: "lan-b", LinkState: telemetry.LinkDown}},
		WiredClients: []telemetry.WiredClient{
			{MAC: "02:00:00:00:00:24", Interface: "lan-a", VLAN: 10},
			{MAC: "02:00:00:00:00:25", Interface: "lan-b", VLAN: 20},
			{MAC: "02:00:00:00:00:26", Interface: "unmapped", VLAN: 30},
		},
	}
	tracker.Observe(sample)
	for _, tc := range []struct {
		name   string
		at     time.Time
		update []telemetry.WiredClient
		slot   int
	}{
		{name: "fresh up port", at: now, slot: 2},
		{name: "move to second up port", at: now.Add(time.Second), slot: 3, update: []telemetry.WiredClient{
			{MAC: "02:00:00:00:00:24", Interface: "lan-b", VLAN: 10},
		}},
		{name: "new sample without clients", at: now.Add(2 * time.Second), update: []telemetry.WiredClient{}},
		{name: "reappears", at: now.Add(3 * time.Second), slot: 2, update: []telemetry.WiredClient{
			{MAC: "02:00:00:00:00:24", Interface: "lan-a", VLAN: 10},
		}},
		{name: "stale", at: now.Add(6 * time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.update != nil {
				sample.Interfaces[1].LinkState = telemetry.LinkUp
				sample.ObservedAt, sample.WiredClients = tc.at, tc.update
				tracker.Observe(sample)
			}
			payload, err := buildCompanionPayload(record, adoptedKey, mappings, true, now, tc.at, tracker.Snapshot, "")
			if err != nil {
				t.Fatal(err)
			}
			for i, raw := range decodePayload(t, payload)["port_table"].([]any) {
				row := raw.(map[string]any)
				if i == 1 || i == 2 {
					clients, ok := row["mac_table"].([]any)
					want := 0
					if i+1 == tc.slot {
						want = 1
					}
					if !ok || len(clients) != want {
						t.Fatalf("wrong client array on port %d: %v", i+1, row["mac_table"])
					}
					if len(clients) == 1 {
						client := clients[0].(map[string]any)
						if client["mac"] != "02:00:00:00:00:24" || client["vlan"] != json.Number("10") || client["age"] != json.Number("0") || client["static"] != false {
							t.Fatalf("incorrect MAC table wire fields: %v", client)
						}
					}
				} else if _, exists := row["mac_table"]; exists {
					t.Fatalf("sent clients on reserved or unconfigured port %d", i+1)
				}
			}
		})
	}
}

func TestCompanionSharedResources(t *testing.T) {
	now := time.Unix(100, 0)
	const gatewayMAC = "02:00:00:00:00:01"
	resources := &telemetry.Resources{CPUPercent: 6, MemoryTotalBytes: 100, MemoryFreeBytes: 84, Uptime: time.Minute}
	for _, tc := range []struct {
		name     string
		adopted  bool
		peer     string
		snapshot telemetry.Snapshot
		want     bool
	}{
		{"matched and fresh", true, gatewayMAC, telemetry.Snapshot{Freshness: telemetry.Fresh, Resources: resources}, true},
		{"no matched peer", true, "", telemetry.Snapshot{Freshness: telemetry.Fresh, Resources: resources}, false},
		{"unadopted", false, gatewayMAC, telemetry.Snapshot{Freshness: telemetry.Fresh, Resources: resources}, false},
		{"stale", true, gatewayMAC, telemetry.Snapshot{Freshness: telemetry.Stale, Resources: resources}, false},
		{"missing resources", true, gatewayMAC, telemetry.Snapshot{Freshness: telemetry.Fresh}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := identity.Record{Model: identity.CompanionModel, Session: identity.Session{Adopted: tc.adopted}}
			reads := 0
			payload, err := buildCompanionPayload(record, adoptedKey, nil, false, now, now, func(time.Time) telemetry.Snapshot {
				reads++
				return tc.snapshot
			}, tc.peer)
			if err != nil {
				t.Fatal(err)
			}
			wantReads := 0
			if tc.adopted {
				wantReads = 1
			}
			if reads != wantReads {
				t.Fatalf("read snapshot %d times, want %d", reads, wantReads)
			}
			fields := decodePayload(t, payload)
			if !tc.want {
				if fields["sys_stats"] != nil || fields["system-stats"] != nil {
					t.Fatal("reported resources without a fresh measurement from the matched pair")
				}
				return
			}
			summary, _ := fields["system-stats"].(map[string]any)
			stats, _ := fields["sys_stats"].(map[string]any)
			if summary["cpu"] != "6" || summary["mem"] != "16" ||
				stats["cpu"] != json.Number("6") || stats["mem_used"] != json.Number("16") ||
				stats["mem_total"] != json.Number("100") || summary["uptime"] != "0" ||
				fields["uptime"] != json.Number("0") {
				t.Fatalf("incorrect shared resources: %v, %v", summary, stats)
			}
		})
	}
}

// Verify that explicit zero and false survive JSON serialization, while
// missing or stale readings omit live fields. Only LAN positions advertise PoE.
func TestCompanionPoETelemetry(t *testing.T) {
	now := time.Unix(100, 0)
	tracker, err := telemetry.NewTracker(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	delivering, idle := true, false
	watts, zero := 1.6, 0.0
	observations := []*telemetry.PoEObservation{
		{Delivering: &delivering, Watts: &watts},
		{Delivering: &idle, Watts: &zero},
		{Delivering: &idle},
		{Watts: &watts},
		{StandardPoE: true, ConfiguredMode: "auto-on", Delivering: &delivering, Watts: &zero},
		{StandardPoE: true, ConfiguredMode: "off"},
		{StandardPoE: true, ConfiguredMode: "forced-on", Delivering: &delivering, Watts: &watts},
	}
	var ports []config.LANPort
	var interfaces []telemetry.Interface
	for i, observation := range observations {
		name := "lan-" + strconv.Itoa(i+2)
		ports = append(ports, config.LANPort{Slot: i + 2, CounterSource: name})
		interfaces = append(interfaces, telemetry.Interface{Name: name, PoE: observation})
	}
	budget := uint32(71)
	tracker.Observe(telemetry.Sample{ObservedAt: now, Interfaces: interfaces, PoEBudgetWatts: &budget})
	record := identity.Record{Model: identity.CompanionModel, Session: identity.Session{Adopted: true}}
	for _, elapsed := range []time.Duration{0, 2 * time.Second} {
		payload, err := buildCompanionPayload(record, adoptedKey, ports, false, now, now.Add(elapsed), tracker.Snapshot, "")
		if err != nil {
			t.Fatal(err)
		}
		fields := decodePayload(t, payload)
		gotBudget, present := fields["total_max_power"]
		if (elapsed == 0 && gotBudget != json.Number("71")) || (elapsed != 0 && present) {
			t.Errorf("unexpected PoE budget at %v: %v", elapsed, gotBudget)
		}
		for i, raw := range fields["port_table"].([]any) {
			row := raw.(map[string]any)
			var good, power, capability, mode, enabled any
			if i < 8 {
				capability = json.Number("7")
			}
			if elapsed == 0 {
				switch i + 1 {
				case 2:
					good, power = true, "1.6"
				case 3:
					good, power = false, "0"
				case 4:
					good = false
				case 5:
					power = "1.6"
				case 6:
					good, power, mode, enabled = true, "0", "auto", true
				case 7:
					mode, enabled = "off", false
				case 8:
					good, power = true, "1.6"
				}
			}
			if row["poe_good"] != good || row["poe_power"] != power || row["poe_enable"] != enabled || row["poe_mode"] != mode || row["poe_caps"] != capability {
				t.Errorf("unexpected PoE fields on slot %d at %v: %v", i+1, elapsed, row)
			}
		}
	}
}

func TestAggregationLayout(t *testing.T) {
	now := time.Unix(100, 0)
	r := identity.Record{Model: identity.AggregationModel, Session: identity.Session{Adopted: true}}
	ports := []config.LANPort{{Slot: 3, CounterSource: "sfptest", Uplink: true}}
	data, err := buildCompanionPayload(r, adoptedKey, ports, true, now, now, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var msg struct {
		Model, Uplink string
		Ports         []map[string]any `json:"port_table"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Model != "USL8A" || msg.Uplink != "eth2" || len(msg.Ports) != 8 {
		t.Fatal(string(data))
	}
	for i, row := range msg.Ports {
		if row["is_uplink"] != (i == 2) || row["media"] != "SFP+" || row["poe_caps"] != nil || row["up"] != nil {
			t.Fatal(row)
		}
	}
}

func TestAggregationFiltersUpstreamClients(t *testing.T) {
	now := time.Unix(100, 0)
	tracker, err := telemetry.NewTracker(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	tracker.Observe(telemetry.Sample{
		ObservedAt: now,
		Interfaces: []telemetry.Interface{
			{Name: "upstream", LinkState: telemetry.LinkUp, LinkSpeedMbps: 10000, RXBytes: 123},
			{Name: "downstream", LinkState: telemetry.LinkUp, LinkSpeedMbps: 10000},
		},
		WiredClients: []telemetry.WiredClient{
			{MAC: "02:00:00:00:00:01", Interface: "upstream", VLAN: 10},
			{MAC: "02:00:00:00:00:02", Interface: "downstream", VLAN: 20},
		},
	})
	ports := []config.LANPort{{Slot: 1, CounterSource: "upstream", Uplink: true}, {Slot: 8, CounterSource: "downstream"}}
	record := identity.Record{Model: identity.AggregationModel, Session: identity.Session{Adopted: true}}
	data, err := buildCompanionPayload(record, adoptedKey, ports, true, now, now, tracker.Snapshot, "")
	if err != nil {
		t.Fatal(err)
	}
	var msg struct {
		Ports []struct {
			Speed   int        `json:"speed"`
			RX      uint64     `json:"rx_bytes"`
			Clients []wiredMAC `json:"mac_table"`
		} `json:"port_table"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		t.Fatal(err)
	}
	if len(msg.Ports) != 8 {
		t.Fatal("expected eight ports")
	}
	up, down := msg.Ports[0], msg.Ports[7]
	if up.RX != 123 || up.Speed != 10000 || up.Clients == nil || len(up.Clients) != 0 || len(down.Clients) != 1 || down.Clients[0].VLAN != 20 {
		t.Fatalf("uplink %+v downstream %+v", up, down)
	}
}

func TestStandaloneMetadata(t *testing.T) {
	now := time.Now()
	cfg := config.Companion{Standalone: true, ManagementIP: "192.0.2.45", Hostname: "lab-switch"}
	record := identity.Record{Model: identity.AggregationModel, Session: identity.Session{Adopted: true}}
	snapshot := func(time.Time) telemetry.Snapshot {
		return telemetry.Snapshot{Freshness: telemetry.Fresh, Resources: &telemetry.Resources{CPUPercent: 12, MemoryTotalBytes: 1024, MemoryFreeBytes: 512}}
	}
	data, err := buildSwitchPayload(record, adoptedKey, nil, false, now, now, snapshot, "", cfg)
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if json.Unmarshal(data, &result) != nil || result["ip"] != cfg.ManagementIP || result["hostname"] != cfg.Hostname || result["system-stats"] == nil {
		t.Fatal("missing metadata")
	}
}
