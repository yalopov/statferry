package routeros

import (
	"bufio"
	"maps"
	"net"
	"slices"
	"testing"
	"time"

	"statferry/internal/config"
	"statferry/internal/telemetry"
)

func TestParseDetailedLLDP(t *testing.T) {
	at := time.Unix(123, 0)
	actualLike := map[string]string{"lldp-chassis-id-subtype": "local", "lldp-chassis-id": "02:AB:00:00:01:02", "mac-address": "02-ab-00-00-01-02", "lldp-port-id-subtype": "mac-address", "lldp-port-id": "02:ab:00:00:01:02", "lldp-port-description": "eth0", "lldp-system-name": "Lab access point", "lldp-ttl": "2m"}
	for _, test := range []struct {
		name    string
		changes map[string]string
		valid   bool
	}{
		{"observed AP shape", nil, true},
		{"documented numeric subtypes", map[string]string{"lldp-chassis-id-subtype": "7", "lldp-port-id-subtype": "3"}, true},
		{"explicit MAC chassis with unrelated frame source and opaque port", map[string]string{"lldp-chassis-id-subtype": "4", "mac-address": "02:ab:00:00:01:09", "lldp-port-id-subtype": "local", "lldp-port-id": "switch slot/7"}, true},
		{"local chassis with separate port MAC", map[string]string{"mac-address": "02:ab:00:00:01:07", "lldp-port-id": "02:ab:00:00:01:07"}, true},
		{"local frame mismatch", map[string]string{"mac-address": "02:ab:00:00:01:09"}, false},
		{"local port mismatch", map[string]string{"lldp-port-id": "02:ab:00:00:01:09"}, false},
		{"local requires typed remote MAC", map[string]string{"lldp-port-id-subtype": "local"}, false},
		{"local opaque ID", map[string]string{"lldp-chassis-id": "non-MAC name"}, false},
		{"chassis type mismatch", map[string]string{"lldp-chassis-id-subtype": "interface-name"}, false},
		{"multicast", map[string]string{"lldp-chassis-id": "01:ab:00:00:01:02"}, false},
		{"zero", map[string]string{"lldp-chassis-id": "00:00:00:00:00:00"}, false},
		{"port control", map[string]string{"lldp-port-id": "bad\nport"}, false},
		{"optional description control", map[string]string{"lldp-port-description": "bad\nport"}, true},
		{"zero TTL", map[string]string{"lldp-ttl": "0s"}, false},
		{"missing TTL", map[string]string{"lldp-ttl": ""}, false},
		{"above LLDP wire range", map[string]string{"lldp-ttl": "19h"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := maps.Clone(actualLike)
			maps.Copy(f, test.changes)
			row, ok := parseLLDP(f, at)
			if ok != test.valid {
				t.Fatalf("valid=%t, want %t", ok, test.valid)
			}
			if ok && (row.Chassis != "02:ab:00:00:01:02" || row.PortID != f["lldp-port-id"] || !row.ValidUntil.Equal(at.Add(2*time.Minute)) || row.PortDescription != lldpText(f["lldp-port-description"], 255)) {
				t.Fatalf("%+v", row)
			}
		})
	}
}

func TestDetailedLLDPScope(t *testing.T) {
	for _, test := range []struct {
		name, text string
		names      map[string]int
		want       []string
	}{
		{"member and bridge", "renamed,bridge", map[string]int{"renamed": 1, "bridge": 1}, []string{"renamed", "bridge"}},
		{"bridge before member", "bridge,renamed", map[string]int{"renamed": 1, "bridge": 1}, []string{"bridge", "renamed"}},
		{"literal comma", "edge,west,bridge", map[string]int{"edge,west": 1, "bridge": 1}, []string{"edge,west", "bridge"}},
		{"ambiguous decomposition", "edge,west,bridge", map[string]int{"edge,west": 1, "edge": 1, "west": 1, "bridge": 1}, nil},
		{"full literal conflicts", "edge,bridge", map[string]int{"edge,bridge": 1, "edge": 1, "bridge": 1}, nil},
		{"duplicate current identity", "edge,bridge", map[string]int{"edge": 2, "bridge": 1}, nil},
		{"missing scope", "edge,unknown", map[string]int{"edge": 1}, nil},
		{"trailing comma literal", "edge,", map[string]int{"edge,": 1, "edge": 1}, []string{"edge,"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := lldpScope(test.text, test.names); !slices.Equal(got, test.want) {
				t.Fatalf("%v want %v", got, test.want)
			}
		})
	}
}

func TestDetailedLLDPResolution(t *testing.T) {
	a := lldpRow{telemetry.LLDPNeighbor{Chassis: "02:00:00:00:00:01", PortID: "port-1"}, []string{"edge1", "bridge"}}
	b := lldpRow{telemetry.LLDPNeighbor{Chassis: "02:00:00:00:00:02", PortID: "port-1"}, []string{"edge2"}}
	up := map[string]bool{"edge1": true, "edge2": true}
	physical := map[string]PhysicalPort{"edge1": {}, "edge2": {}, "down": {}}
	members := map[lldpMembership]int{{"edge1", "bridge"}: 1}
	cross := a
	cross.scope = []string{"edge2"}
	conflict := a
	conflict.neighbor.PortID = "port-9"
	twoPhysical := a
	twoPhysical.scope = []string{"edge1", "down"}
	down := a
	down.scope = []string{"down"}
	bridgeOnly := a
	bridgeOnly.scope = []string{"bridge"}
	for _, test := range []struct {
		name        string
		rows        []lldpRow
		memberships map[lldpMembership]int
		want        []string
	}{
		{"confirmed and singleton", []lldpRow{b, a, a}, members, []string{"edge1", "edge2"}},
		{"without membership", []lldpRow{a, b}, nil, []string{"edge2"}},
		{"duplicate membership ambiguous", []lldpRow{a}, map[lldpMembership]int{{"edge1", "bridge"}: 2}, nil},
		{"same chassis on two ports", []lldpRow{a, cross}, members, nil},
		{"conflict same port", []lldpRow{a, conflict, b}, members, []string{"edge2"}},
		{"two physical even when one down", []lldpRow{twoPhysical}, members, nil},
		{"down or bridge-only", []lldpRow{down, bridgeOnly}, members, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := resolveLLDP(test.rows, physical, up, test.memberships)
			var ports []string
			for _, row := range got {
				ports = append(ports, row.Interface)
			}
			if !slices.Equal(ports, test.want) {
				t.Fatalf("%v want %v", ports, test.want)
			}
		})
	}
}

func TestOptionalDetailedLLDPDoesNotBreakNormalPoll(t *testing.T) {
	for _, phase := range []string{"observed", "rejected", "incomplete", "empty", "alias conflict", "self frame"} {
		t.Run(phase, func(t *testing.T) {
			collector := fixtureCollector(t, true, func(conn net.Conn) {
				r := bufio.NewReader(conn)
				if !expect(t, r, "/login", "=name=monitor", "=password=fixture value  ") || !replyWith(t, conn, "!done") ||
					!expect(t, r, "/system/resource/print", resourceProjection) || !replyWith(t, conn, "!re", "=uptime=1m", "=total-memory=100", "=free-memory=80", "=cpu-load=1") || !replyWith(t, conn, "!done") ||
					!expect(t, r, "/interface/print", "=stats=", interfaceProjection) || !replyWith(t, conn, "!re", "=name=renamed,edge", "=running=true", "=rx-byte=4", "=tx-byte=6") || !replyWith(t, conn, "!re", "=name=fixture-bridge", "=running=true", "=rx-byte=1", "=tx-byte=2") || !replyWith(t, conn, "!done") ||
					!expect(t, r, "/ip/neighbor/lldp/print", lldpProjection) {
					return
				}
				if phase == "empty" {
					replyWith(t, conn, "!done")
					return
				}
				if phase == "rejected" {
					replyWith(t, conn, "!trap", "=message=fixture unavailable")
					replyWith(t, conn, "!done")
					return
				}
				source := "02:00:00:00:00:24"
				if phase == "self frame" {
					source = "02:00:00:00:00:01"
				}
				if !replyWith(t, conn, "!re", "=interface=renamed,edge,fixture-bridge", "=lldp-chassis-id-subtype=mac-address", "=lldp-chassis-id=02:00:00:00:00:24", "=mac-address="+source, "=lldp-port-id=fixture remote", "=lldp-ttl=2m") {
					return
				}
				if phase == "incomplete" {
					return
				}
				if !replyWith(t, conn, "!done") || phase == "self frame" {
					return
				}
				if !expect(t, r, "/interface/ethernet/print", "=.proplist=.id,name,default-name,running,disabled") || !replyWith(t, conn, "!re", "=.id=*1", "=name=renamed,edge", "=default-name=ether1", "=running=true") || !replyWith(t, conn, "!done") || phase == "alias conflict" {
					return
				}
				if !expect(t, r, "/interface/bridge/port/print", "=.proplist=bridge,interface,disabled,invalid") || !replyWith(t, conn, "!re", "=bridge=fixture-bridge", "=interface=renamed,edge") {
					return
				}
				replyWith(t, conn, "!done")
			})
			ports := []config.Port{{Role: "lan", Slot: 1, CounterSource: "renamed,edge"}}
			if phase == "alias conflict" {
				ports = append(ports, config.Port{Role: "wan", Slot: 5, CounterSource: "ether1"})
			}
			collector.ObserveLLDPOn(ports, "02:00:00:00:00:01")
			sample, err := collector.Poll(t.Context())
			defer collector.Close()
			if err != nil || len(sample.Interfaces) != 2 || sample.Resources == nil || sample.Interfaces[0].RXBytes != 4 {
				t.Fatalf("base poll: %v %+v", err, sample)
			}
			if phase == "observed" {
				if len(sample.LLDPNeighbors) != 1 || sample.LLDPNeighbors[0].Interface != "renamed,edge" {
					t.Fatalf("%+v", sample.LLDPNeighbors)
				}
			} else if len(sample.LLDPNeighbors) != 0 {
				t.Fatalf("unexpected neighbors: %+v", sample.LLDPNeighbors)
			}
		})
	}
}
