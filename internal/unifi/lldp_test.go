package unifi

import (
	"encoding/json"
	"testing"
	"time"

	"statferry/internal/config"
	"statferry/internal/identity"
	"statferry/internal/telemetry"
)

func TestMeasuredLLDPWithdrawalAndLogicalPeer(t *testing.T) {
	now := time.Unix(14000, 0)
	tracker, err := telemetry.NewTracker(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	self, peer := "02:00:00:00:00:01", "02:00:00:00:00:02"
	actual := telemetry.LLDPNeighbor{Interface: "lan", Chassis: "02:00:00:00:00:03", PortID: "remote's opaque slot/7", PortDescription: "observed", ValidUntil: now.Add(time.Second)}
	reserved := actual
	reserved.Interface = "logical-slot"
	reserved.Chassis = "02:00:00:00:00:04"
	wan := actual
	wan.Interface = "wan"
	wan.Chassis = "02:00:00:00:00:05"
	own := actual
	own.Interface = "self"
	own.Chassis = self
	down := actual
	down.Interface = "down"
	down.Chassis = "02:00:00:00:00:06"
	interfaces := []telemetry.Interface{{Name: "lan", LinkState: telemetry.LinkUp}, {Name: "logical-slot", LinkState: telemetry.LinkUp}, {Name: "wan", LinkState: telemetry.LinkUp}, {Name: "self", LinkState: telemetry.LinkUp}, {Name: "down", LinkState: telemetry.LinkDown}}
	sample := telemetry.Sample{ObservedAt: now, Interfaces: interfaces, LLDPNeighbors: []telemetry.LLDPNeighbor{actual, reserved, wan, own, down}, WiredClients: []telemetry.WiredClient{{MAC: "02:00:00:00:00:06", Interface: "lan", VLAN: 1}}}
	tracker.Observe(sample)
	record := identity.Record{MAC: self, Session: identity.Session{Adopted: true}}
	types := map[string]struct {
		logical int
		render  func(time.Time) ([]byte, error)
	}{
		"gateway": {6, func(t time.Time) ([]byte, error) {
			return buildGatewayPayload(record, adoptedKey, []config.Port{{Slot: 1, Role: "lan", CounterSource: "lan"}, {Slot: 6, Role: "lan", CounterSource: "logical-slot"}, {Slot: 7, Role: "wan", CounterSource: "wan"}, {Slot: 2, Role: "lan", CounterSource: "self"}, {Slot: 3, Role: "lan", CounterSource: "down"}}, now, t, tracker.Snapshot, peer, true, false)
		}},
		"flex": {10, func(t time.Time) ([]byte, error) {
			return buildCompanionPayload(record, adoptedKey, []config.LANPort{{Slot: 1, CounterSource: "lan"}, {Slot: 2, CounterSource: "self"}, {Slot: 3, CounterSource: "down"}}, true, now, t, tracker.Snapshot, peer)
		}},
	}
	check := func(at time.Time, count int, fdb bool) {
		t.Helper()
		for name, tt := range types {
			body, err := tt.render(at)
			if err != nil {
				t.Fatal(err)
			}
			p := decodePayload(t, body)
			rows := p["lldp_table"].([]any)
			if len(rows) != count {
				t.Fatalf("%s LLDP rows: %v", name, rows)
			}
			logical := rows[0].(map[string]any)
			expectedLogical := "10"
			if tt.logical == 6 {
				expectedLogical = "6"
			}
			if logical["local_port_idx"] != json.Number(expectedLogical) || logical["chassis_id"] != peer {
				t.Fatalf("%s logical peer: %v", name, logical)
			}
			if count == 2 {
				row := rows[1].(map[string]any)
				if row["local_port_idx"] != json.Number("1") || row["local_port_name"] != "eth0" || row["port_id"] != actual.PortID || row["chassis_id"] != actual.Chassis || row["port_descr"] != "observed" || row["is_wired"] != true {
					t.Fatalf("%s observed LLDP: %v", name, row)
				}
			}
			if name == "flex" && fdb {
				slot := p["port_table"].([]any)[0].(map[string]any)
				if rows, ok := slot["mac_table"].([]any); !ok || len(rows) != 1 {
					t.Fatalf("LLDP affected FDB: %v", slot)
				}
			}
		}
	}
	check(now, 2, true)
	check(now.Add(time.Second), 1, true) // Advertised TTL caps local validity.
	sample.LLDPNeighbors[0].ValidUntil = now.Add(time.Minute)
	sample.ObservedAt = now.Add(2 * time.Second)
	tracker.Observe(sample)
	check(sample.ObservedAt, 2, true)
	check(now.Add(8*time.Second), 1, false) // Snapshot freshness is a separate cap.
	sample.ObservedAt = now.Add(10 * time.Second)
	sample.LLDPNeighbors = nil
	tracker.Observe(sample)
	check(sample.ObservedAt, 1, true) // Empty or rejected optional poll withdraws LLDP only.
}

func TestAggregationMeasuredUplink(t *testing.T) {
	now := time.Unix(100, 0)
	tracker, err := telemetry.NewTracker(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	tracker.Observe(telemetry.Sample{ObservedAt: now, Interfaces: []telemetry.Interface{{Name: "fiber", LinkState: telemetry.LinkUp, LinkSpeedMbps: 10000}}, LLDPNeighbors: []telemetry.LLDPNeighbor{{Interface: "fiber", Chassis: "02:00:00:00:01:01", PortID: "02:00:00:00:01:06", ValidUntil: now.Add(time.Minute)}}})
	record := identity.Record{Model: identity.AggregationModel, Session: identity.Session{Adopted: true}}
	ports := []config.LANPort{{Slot: 3, CounterSource: "fiber", Uplink: true}}
	for _, elapsed := range []time.Duration{0, 3 * time.Second} {
		data, err := buildCompanionPayload(record, adoptedKey, ports, false, now, now.Add(elapsed), tracker.Snapshot, "")
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			Interfaces []map[string]any `json:"if_table"`
			Peers      []map[string]any `json:"lldp_table"`
		}
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		if elapsed > 0 {
			if len(m.Interfaces)+len(m.Peers) != 0 {
				t.Fatal("stale uplink measurements")
			}
			continue
		}
		if len(m.Interfaces) != 1 || m.Interfaces[0]["name"] != "eth2" || m.Interfaces[0]["speed"] != float64(10000) || len(m.Peers) != 1 || m.Peers[0]["local_port_idx"] != float64(3) {
			t.Fatalf("unexpected uplink: %+v", m)
		}
	}
}
