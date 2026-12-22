package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	wire "github.com/jamesbraid/unifi-emu/inform"

	"statferry/internal/config"
	"statferry/internal/identity"
)

func TestMeasuredCompanionUsesOnePollAndIndependentSessions(t *testing.T) {
	const gatewayKey = "0123456789abcdef0123456789abcdef"
	const companionKey = "fedcba9876543210fedcba9876543210"
	const clientMAC = "02:00:00:00:00:24"
	const downstreamMAC = "02:00:00:00:00:25"
	const downstreamPort = "Lab Switch Uplink"
	dir, cfg := configFixture(t)
	companionDir := filepath.Join(dir, "companion-state")
	if err := os.Mkdir(companionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	portName := func(slot int) string {
		if slot == 4 {
			return downstreamPort
		}
		return fmt.Sprintf("lan-test-%d", slot)
	}
	var polls atomic.Int32
	router, ca := routerTLSFixture(t, func(conn net.Conn) {
		poll := polls.Add(1)
		steps := companionPollSteps("17", "RB5009UPr+S+")
		stats := &steps[len(steps)-1]
		rows := stats.replies[:len(stats.replies)-1]
		rows = append(rows, []string{"!re", "=name=bridge-test", "=running=true", "=rx-byte=8000", "=tx-byte=9000"})
		for slot := 3; slot <= 8; slot++ {
			rows = append(rows, []string{
				"!re", "=name=" + portName(slot), fmt.Sprintf("=running=%t", slot != 8),
				fmt.Sprintf("=rx-byte=%d", slot*10), fmt.Sprintf("=tx-byte=%d", slot*100),
			})
		}
		stats.replies = append(rows, []string{"!done"})
		inventory := [][]string{
			{"!re", "=.id=*1", "=name=wan-test", "=default-name=sfp-sfpplus1", "=running=true"},
			{"!re", "=.id=*2", "=name=lan-test", "=default-name=ether2", "=running=true"},
			{"!re", "=.id=*A", "=name=unmapped-test", "=default-name=ether1", "=running=true"},
		}
		for slot := 3; slot <= 8; slot++ {
			inventory = append(inventory, []string{
				"!re", fmt.Sprintf("=.id=*%d", slot), "=name=" + portName(slot),
				fmt.Sprintf("=default-name=ether%d", slot), fmt.Sprintf("=running=%t", slot != 8),
			})
		}
		if poll == 1 {
			inventory[len(inventory)-1] = append(inventory[len(inventory)-1], "=disabled=false", "=loop-protect-status=disabled")
		}
		steps = append(steps,
			routerStep{[]string{"/interface/ethernet/print", "=.proplist=.id,name,default-name,running,disabled,loop-protect-status"}, append(inventory, []string{"!done"})},
			activeRoutesStep([][]string{{"!re", "=dst-address=0.0.0.0/0", "=active=true", "=routing-table=main", "=immediate-gw=192.0.2.1%wan-test"}}),
			routerStep{[]string{"/interface/bridge/host/print", "=.proplist=bridge,on-interface,mac-address,vid,dynamic,local,disabled,invalid"}, [][]string{
				{"!re", "=bridge=bridge-test", "=on-interface=lan-test", "=mac-address=" + clientMAC, "=dynamic=true"},
				{"!re", "=bridge=bridge-test", "=on-interface=" + downstreamPort, "=mac-address=" + downstreamMAC, "=vid=20", "=dynamic=true"},
				{"!re", "=bridge=bridge-test", "=on-interface=unmapped-test", "=mac-address=02:00:00:00:00:26", "=dynamic=true"},
				{"!done"},
			}},
			routerStep{[]string{"/interface/ethernet/poe/print", "=.proplist=.id,name,poe-out"}, [][]string{{"!done"}}},
			netwatchConfigStep(nil),
			routerStep{[]string{"/interface/ethernet/monitor", "=numbers=*4,*2,*3,*5,*6,*7,*1", "=once=", "=.proplist=name,status,rate,full-duplex,sfp-module-present,sfp-rx-power,sfp-tx-power,sfp-temperature,sfp-vendor-name"}, [][]string{
				{"!re", "=name=lan-test", "=status=link-ok", "=rate=2.5Gbps", "=full-duplex=true"},
				{"!re", "=name=wan-test", "=status=no-link", "=rate=1Gbps", "=full-duplex=true"},
				{"!done"},
			}},
			routerStep{[]string{"/ip/arp/print",
				"=.proplist=address,mac-address,interface,vrf,status,complete,disabled,invalid,published"}, [][]string{{"!done"}}},
			wiredDHCPServerStep("", nil),
		)
		pinVoltage := "0"
		if poll > 1 {
			pinVoltage = "48"
		}
		healthRows := [][]string{
			{"!re", "=name=jack-voltage", "=value=48.2", "=type=V"},
			{"!re", "=name=2pin-voltage", "=value=" + pinVoltage, "=type=V"},
			{"!re", "=name=poe-in-voltage", "=value=0", "=type=V"},
		}
		if poll == 1 {
			healthRows = append(healthRows,
				[]string{"!re", "=name=board-temperature1", "=value=42", "=type=C"},
				[]string{"!re", "=name=cpu-temperature", "=value=53", "=type=C"})
		}
		steps = append(steps, healthStep(healthRows...))
		if poll == 1 {
			steps = append(steps, routerStep{
				[]string{"/interface/ethernet/poe/settings/print", "=.proplist=jack-poe-out-max-power,psu1-poe-out-max-power"},
				[][]string{{"!re", "=jack-poe-out-max-power=71W"}, {"!done"}},
			})
		}
		steps = append(steps,
			routerStep{[]string{"/ip/dhcp-client/print", "=.proplist=interface,status,disabled,address", "?interface=wan-test"}, [][]string{{"!done"}}},
			emptyLLDPStep(), emptySTPStep(),
		)
		if poll == 1 {
			steps[len(steps)-1].replies = [][]string{
				{"!re", "=.id=*12", "=bridge=bridge-test", "=interface=lan-test"},
				{"!re", "=.id=*13", "=bridge=bridge-test", "=interface=lan-test-3"},
				{"!done"},
			}
			steps = append(steps,
				routerStep{[]string{"/interface/bridge/print", "=.proplist=name,protocol-mode,disabled,invalid"}, [][]string{
					{"!re", "=name=bridge-test", "=protocol-mode=rstp"}, {"!done"},
				}},
				routerStep{[]string{"/interface/bridge/port/monitor", "=numbers=*12,*13", "=once=", "=.proplist=interface,status,role,learning,forwarding"}, [][]string{
					{"!re", "=interface=lan-test", "=status=in-bridge", "=role=alternate-port", "=learning=false", "=forwarding=false"},
					{"!re", "=interface=lan-test-3", "=status=in-bridge", "=role=designated-port", "=learning=true", "=forwarding=true"},
					{"!done"},
				}},
			)
		}
		if poll == 1 {
			steps = append(steps,
				routerStep{[]string{"/interface/bridge/port/print", "=.proplist=bridge,interface,disabled,invalid"}, [][]string{
					{"!re", "=bridge=bridge-test", "=interface=lan-test-8", "=disabled=false", "=invalid=false"}, {"!done"},
				}},
			)
		}
		serveRouterFixture(t, conn, steps)
	})
	writeFixture(t, dir, "ca.pem", ca)
	cfg = strings.Replace(cfg, privateMarker+".example:8729", router, 1)
	cfg = strings.Replace(cfg, "  - {slot: 1, role: lan, counter_source: lan-test}\n", "", 1)
	cfg = strings.Replace(cfg, "routeros:\n", "routeros:\n  port_speed: true\n  poe_inventory: true\n  poe_capability_profile: rb5009upr-48v\n", 1)
	cfg = strings.Replace(cfg, "unifi:\n", "unifi:\n  inform_interval: 5s\n", 1)
	cfg += fmt.Sprintf("polling: {interval: 1h, timeout: 500ms}\ncompanion:\n  state_dir: %q\n  wired_clients: {bridge: bridge-test, untagged_vlan: 1}\n  ports:\n    - {slot: 2, counter_source: lan-test}\n", companionDir)
	for slot := 3; slot <= 8; slot++ {
		cfg += fmt.Sprintf("    - {slot: %d, counter_source: %q}\n", slot, portName(slot))
	}

	type port struct {
		Slot    int             `json:"port_idx"`
		STP     *string         `json:"stp_state"`
		Fault   *bool           `json:"error_disabled"`
		Reason  *int            `json:"error_disabled_reason"`
		Duplex  *bool           `json:"full_duplex"`
		Speed   *uint32         `json:"speed"`
		RX      *uint64         `json:"rx_bytes"`
		Up      *bool           `json:"up"`
		TX      *uint64         `json:"tx_bytes"`
		Clients json.RawMessage `json:"mac_table"`
	}
	type inform struct {
		MAC          string          `json:"mac"`
		Model        string          `json:"model"`
		Version      string          `json:"version"`
		Default      bool            `json:"default"`
		Ports        []port          `json:"port_table"`
		HasTemp      *bool           `json:"has_temperature"`
		Temperature  json.RawMessage `json:"general_temperature"`
		Budget       json.RawMessage `json:"total_max_power"`
		SwitchCaps   json.RawMessage `json:"switch_caps"`
		afterFailure bool
		afterRestart bool
	}
	expectedVersions := map[string]string{
		identity.Model:          "6.0.19.36570",
		identity.CompanionModel: "2.1.8.971",
	}
	var restarted atomic.Bool
	stderr := new(companionTestLog)
	informs := make(chan inform, 16)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		afterFailure := stderr.failure.Load()
		afterRestart := restarted.Load()
		if r.Method != http.MethodPost || r.URL.Path != "/inform" {
			t.Error("unexpected controller request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error("could not read inform request")
			return
		}
		for _, key := range []string{gatewayKey, companionKey, wire.DefaultKey} {
			packet, err := wire.Decode(body, key)
			if err != nil {
				continue
			}
			var message inform
			if json.Unmarshal(packet.Payload, &message) != nil {
				continue
			}
			if want := expectedVersions[message.Model]; message.Version != want {
				t.Errorf("inform version for %s = %q, want %q", message.Model, message.Version, want)
			}
			if (message.Model == identity.Model || message.Default) && message.Budget != nil {
				t.Error("PoE budget in a gateway or unadopted inform")
			}
			switch {
			case message.Model == identity.Model && key == gatewayKey && !message.Default:
				if message.HasTemp != nil || message.Temperature != nil {
					t.Error("temperature duplicated in gateway inform")
				}
				w.WriteHeader(http.StatusNoContent)
			case message.Model == identity.CompanionModel && key == wire.DefaultKey && message.Default:
				if afterRestart {
					t.Error("companion attempted readoption after restart")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				reply := wire.Packet{MAC: packet.MAC, Payload: []byte(`{"_type":"cmd","cmd":"adopt","key":"` + companionKey + `"}`)}
				encoded, err := reply.Encode(key)
				if err != nil {
					t.Error("could not encode companion adoption reply")
					return
				}
				_, _ = w.Write(encoded)
			case message.Model == identity.CompanionModel && key == companionKey && !message.Default:
				if afterRestart {
					w.WriteHeader(http.StatusNoContent)
				} else {
					// Break only the companion exchange on the shared endpoint.
					w.WriteHeader(http.StatusServiceUnavailable)
				}
			default:
				t.Error("a device used another session's state")
				w.WriteHeader(http.StatusBadRequest)
			}
			message.afterFailure = afterFailure
			message.afterRestart = afterRestart
			informs <- message
			return
		}
		t.Error("could not decode fixture inform")
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(controller.Close)
	url := controller.URL + "/inform"
	cfg = strings.Replace(cfg, "http://192.0.2.10:8080/inform", url, 1)
	path := writeFixture(t, dir, "config.yaml", []byte(cfg))
	gatewayDir := filepath.Join(dir, "state")
	gateway, err := identity.Open(gatewayDir, url)
	if err != nil {
		t.Fatal(err)
	}
	if err := gateway.SaveSession(identity.Session{Adopted: true, Key: gatewayKey, Mode: identity.GCM}); err != nil {
		_ = gateway.Close()
		t.Fatal(err)
	}
	baseline := gateway.Current()
	if err := gateway.Close(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	exit := make(chan int, 1)
	go func() { exit <- run(ctx, []string{"-config", path}, io.Discard, stderr) }()
	var companionMAC string
	sawCompanion, sawGatewayAfterFailure := false, false
	for !sawGatewayAfterFailure {
		select {
		case message := <-informs:
			if message.Model == identity.CompanionModel && len(message.Ports) == 10 {
				unset, lan := message.Ports[0], message.Ports[1]
				if unset.Slot == 1 && unset.RX == nil && unset.TX == nil && unset.Up == nil && string(unset.Clients) == "[]" && unset.Speed == nil && lan.Slot == 2 && lan.RX != nil && *lan.RX == 15 && lan.Up != nil && *lan.Up && lan.TX != nil && *lan.TX == 17 && lan.Speed != nil && *lan.Speed == 2500 && lan.Duplex != nil && *lan.Duplex &&
					string(lan.Clients) == `[{"mac":"`+clientMAC+`","age":0,"vlan":1,"static":false}]` {
					if message.SwitchCaps != nil || lan.STP == nil || *lan.STP != "discarding" {
						t.Fatalf("measured STP indication or capability: %v, %s", lan.STP, message.SwitchCaps)
					}
					for i, p := range message.Ports {
						if i == 7 {
							if p.Fault == nil || !*p.Fault || p.Reason == nil || *p.Reason != 1 || p.Up == nil || *p.Up {
								t.Fatalf("Loop Protect missing from the observed down physical port: %+v", p)
							}
						} else if p.Fault != nil || p.Reason != nil {
							t.Fatalf("invented Loop Protect fault on slot %d", i+1)
						}
						switch i + 1 {
						case 2: // checked above
						case 3:
							if p.STP == nil || *p.STP != "forwarding" {
								t.Fatal("measured forwarding state missing from slot 3")
							}
						default:
							if p.STP != nil {
								t.Fatalf("invented STP state on slot %d", i+1)
							}
						}
					}
					for slot := 3; slot <= 8; slot++ {
						port := message.Ports[slot-1]
						wantClients := "[]"
						if slot == 4 {
							wantClients = `[{"mac":"` + downstreamMAC + `","age":0,"vlan":20,"static":false}]`
						}
						if port.Slot != slot || port.RX == nil || *port.RX != uint64(slot*10) ||
							port.TX == nil || *port.TX != uint64(slot*100) || port.Up == nil || *port.Up != (slot != 8) ||
							port.Speed != nil || string(port.Clients) != wantClients {
							t.Fatalf("incorrect measured companion mapping for slot %d: %+v", slot, port)
						}
					}
					if string(message.Budget) != "71" {
						t.Fatalf("confirmed budget in adopted inform = %s, want numeric 71", message.Budget)
					}
					if message.HasTemp == nil || !*message.HasTemp || string(message.Temperature) != "42" {
						t.Fatalf("adopted companion temperature = %s, want numeric 42", message.Temperature)
					}
					companionMAC, sawCompanion = message.MAC, true
				}
			} else if message.Model == identity.Model && len(message.Ports) == 1 && sawCompanion && message.afterFailure {
				wan := message.Ports[0]
				sawGatewayAfterFailure = message.MAC == baseline.MAC && wan.Slot == 5 && wan.TX != nil && *wan.TX == 13 && wan.Clients == nil && wan.Speed == nil && wan.Duplex == nil
			}
		case <-ctx.Done():
			t.Error("did not see measured WAN after the companion inform failure")
			sawGatewayAfterFailure = true
		}
	}
	cancel()
	select {
	case code := <-exit:
		log := stderr.String()
		if strings.Contains(log, "inform port speeds") {
			t.Error("port speed trace enabled without the diagnostic flag")
		}
		if code != 0 || !strings.Contains(log, `"device":"companion"`) || !strings.Contains(log, "inform exchange failed") ||
			strings.Contains(log, privateMarker) || strings.Contains(log, gatewayKey) || strings.Contains(log, companionKey) || strings.Contains(log, url) || strings.Contains(log, clientMAC) {
			t.Error("missing redacted companion failure or unsuccessful shutdown")
		}
	case <-time.After(time.Second):
		t.Fatal("both sessions did not stop promptly")
	}
	if polls.Load() != 1 {
		t.Fatal("the two sessions did not share a single read-only poll")
	}
	gateway, err = identity.Open(gatewayDir, url)
	if err != nil {
		t.Fatal(err)
	}
	persistedGateway := gateway.Current()
	if err := gateway.Close(); err != nil {
		t.Fatal(err)
	}
	companion, err := identity.OpenCompanion(companionDir, url)
	if err != nil {
		t.Fatal(err)
	}
	actual := companion.Current()
	if err := companion.Close(); err != nil {
		t.Fatal(err)
	}
	if persistedGateway != baseline || actual.MAC != companionMAC || actual.MAC == baseline.MAC ||
		!actual.Session.Adopted || actual.Session.Key != companionKey {
		t.Fatal("gateway and companion adoption were not independently persisted")
	}
	restarted.Store(true)
	restartCtx, stopRestart := context.WithTimeout(t.Context(), 10*time.Second)
	restartExit := make(chan int, 1)
	go func() { restartExit <- run(restartCtx, []string{"-config", path}, io.Discard, io.Discard) }()
	defer func() {
		stopRestart()
		select {
		case code := <-restartExit:
			if code != 0 {
				t.Errorf("service exit after restart: %d", code)
			}
		case <-time.After(2 * time.Second):
			t.Error("restarted service did not stop")
		}
	}()
	wantMAC := map[string]string{identity.Model: baseline.MAC, identity.CompanionModel: actual.MAC}
	for len(wantMAC) != 0 {
		select {
		case message := <-informs:
			if !message.afterRestart {
				continue
			}
			if message.Model == identity.CompanionModel &&
				(message.HasTemp == nil || *message.HasTemp || message.Temperature != nil) {
				t.Fatalf("temperature was not withdrawn after restart: %s", message.Temperature)
			}
			if message.Budget != nil {
				t.Fatalf("inform with ambiguous active input included budget %s", message.Budget)
			}
			for _, p := range message.Ports {
				if p.Fault != nil || p.Reason != nil {
					t.Fatalf("former fault survived a poll without evidence: %+v", p)
				}
			}
			for _, p := range message.Ports {
				if p.STP != nil {
					t.Fatalf("retained STP observation on slot %d after restart", p.Slot)
				}
			}
			if mac, waiting := wantMAC[message.Model]; waiting {
				if message.MAC != mac || message.Default {
					t.Fatalf("%s did not resume its saved adoption", message.Model)
				}
				if len(message.Ports) > 0 && message.Ports[0].TX != nil ||
					message.Model == identity.CompanionModel && len(message.Ports) == 10 && message.Ports[1].TX != nil {
					delete(wantMAC, message.Model)
				}
			}
		case <-restartCtx.Done():
			t.Fatal("missing adopted inform after restart")
		}
	}
}

func healthStep(rows ...[]string) routerStep {
	return routerStep{[]string{"/system/health/print", "=.proplist=name,value,type"},
		append(rows, []string{"!done"})}
}

func wiredDHCPServerStep(iface string, rows [][]string) routerStep {
	if iface != "" {
		rows = append(rows, []string{"!re", "=name=dhcp1", "=interface=" + iface})
	}
	return routerStep{[]string{"/ip/dhcp-server/print", "=.proplist=name,interface,disabled,invalid"},
		append(rows, []string{"!done"})}
}

func TestMeasuredCompanionWithdrawsAmbiguousOrUnavailableClient(t *testing.T) {
	const mac = "02:00:00:00:00:24"
	const key = "fedcba9876543210fedcba9876543210"
	dir, cfg := configFixture(t)
	type learning struct {
		iface string
		vlan  int
	}
	stages := []struct {
		name               string
		hosts              []learning
		rejected           bool
		wantSlot, wantVLAN int
		arpStatus          string
		arpConflict        bool
		lease              string
		wantIP             string
		routed             string
	}{
		{name: "reachable bridge ARP without DHCP", hosts: []learning{{"lan-test", 10}}, wantSlot: 2, wantVLAN: 10, arpStatus: "reachable", wantIP: "192.0.2.8"},
		{name: "bound lease with permanent ARP", hosts: []learning{{"lan-test", 10}}, wantSlot: 2, wantVLAN: 10, arpStatus: "permanent", lease: "bound", wantIP: "192.0.2.8"},
		{name: "wrong server interface", hosts: []learning{{"lan-test", 10}}, wantSlot: 2, wantVLAN: 10, arpStatus: "permanent", lease: "wrong segment"},
		{name: "inactive reservation", hosts: []learning{{"lan-test", 10}}, wantSlot: 2, wantVLAN: 10, arpStatus: "permanent", lease: "waiting"},
		{name: "missing active fields", hosts: []learning{{"lan-test", 10}}, wantSlot: 2, wantVLAN: 10, arpStatus: "permanent", lease: "missing"},
		{name: "lease disagrees with reachable ARP", hosts: []learning{{"lan-test", 10}}, wantSlot: 2, wantVLAN: 10, arpStatus: "reachable", lease: "conflict"},
		{name: "ambiguous leases", hosts: []learning{{"lan-test", 10}}, wantSlot: 2, wantVLAN: 10, arpStatus: "permanent", lease: "ambiguous"},

		{name: "stale ARP keeps port", hosts: []learning{{"lan-test", 10}}, wantSlot: 2, wantVLAN: 10, arpStatus: "stale"},
		{name: "conflicting ARP keeps port", hosts: []learning{{"lan-test", 10}}, wantSlot: 2, wantVLAN: 10, arpStatus: "reachable", arpConflict: true},
		{name: "conflicting VLAN", hosts: []learning{{"lan-test", 10}, {"lan-test", 20}}},
		{name: "conflicting ports", hosts: []learning{{"lan-test", 20}, {"lan-other", 20}}},
		{name: "move resolved on other VLAN", hosts: []learning{{"lan-other", 20}}, wantSlot: 3, wantVLAN: 20, arpStatus: "reachable"},
		{name: "incomplete query", hosts: []learning{{"lan-test", 20}}, rejected: true},
		{name: "recovered query", hosts: []learning{{"lan-other", 20}}, wantSlot: 3, wantVLAN: 20},
		{name: "confirmed empty"},
		{name: "reachable routed slot 7", routed: "reachable", wantSlot: 7, wantIP: "198.51.100.24"},
		{name: "withdraw on stale", routed: "stale"},
		{name: "permanent DHCP ARP", routed: "permanent"},
		{name: "delay", routed: "delay"},
		{name: "failed", routed: "failed"},
		{name: "wrong VRF", routed: "vrf"},
		{name: "wrong subnet", routed: "subnet"},
		{name: "wrong actual port", routed: "port"},
		{name: "conflicting port", routed: "conflict"},
	}
	var phase atomic.Int32
	router, ca := routerPollingFixture(t, func() []routerStep {
		n := int(phase.Load())
		stage := stages[n]
		var hosts [][]string
		for _, host := range stage.hosts {
			hosts = append(hosts, []string{"!re", "=bridge=bridge-test", "=on-interface=" + host.iface,
				"=mac-address=" + mac, "=dynamic=true", fmt.Sprintf("=vid=%d", host.vlan)})
		}
		if stage.rejected {
			hosts = append(hosts, []string{"!trap", "=message=fixture rejected host query"})
		}
		// The counter identifies the fresh poll even when host data is unavailable.
		steps := companionPollSteps(fmt.Sprint(17+n), "CHR")
		stats := &steps[len(steps)-1]
		stats.replies = append(stats.replies[:len(stats.replies)-1],
			[]string{"!re", "=name=lan-other", "=running=true", "=rx-byte=23", "=tx-byte=29"},
			[]string{"!re", "=name=routed-test", "=running=true", "=rx-byte=7", "=tx-byte=7"}, []string{"!done"})
		steps = append(steps[1:],
			routerStep{[]string{"/interface/ethernet/print", "=.proplist=name,default-name,running,disabled"},
				[][]string{
					{"!re", "=name=lan-test", "=default-name=ether2", "=running=true"},
					{"!re", "=name=lan-other", "=default-name=ether3", "=running=true"},
					{"!re", "=name=routed-test", "=default-name=ether7", "=running=true"}, {"!done"},
				}},
			routerStep{[]string{"/interface/bridge/host/print", "=.proplist=bridge,on-interface,mac-address,vid,dynamic,local,disabled,invalid"},
				append(hosts, []string{"!done"})}, netwatchConfigStep(nil), activeRoutesStep(nil))
		if stage.wantSlot == 0 || stage.routed != "" {
			if stage.rejected {
				return steps
			}
			var arp [][]string
			status, vrf := stage.routed, "main"
			switch status {
			case "vrf":
				status, vrf = "reachable", "guest"
			case "subnet", "port", "conflict":
				status = "reachable"
			}
			if status != "" {
				arp = append(arp, []string{"!re", "=address=198.51.100.24", "=mac-address=" + mac, "=interface=routed-test",
					"=vrf=" + vrf, "=complete=true", "=status=" + status})
			}
			if stage.routed == "conflict" {
				arp = append(arp, []string{"!re", "=address=198.51.100.24", "=mac-address=" + mac,
					"=interface=lan-other", "=vrf=main", "=complete=true", "=status=reachable"})
			}
			steps = append(steps, routerStep{[]string{"/ip/arp/print",
				"=.proplist=address,mac-address,interface,vrf,status,complete,disabled,invalid,published"}, append(arp, []string{"!done"})})
			if status == "reachable" && vrf == "main" && stage.routed != "conflict" {
				prefix, port := "198.51.100.1/24", "routed-test"
				if stage.routed == "subnet" {
					prefix = "192.0.2.1/24"
				}
				if stage.routed == "port" {
					port = "lan-other"
				}
				steps = append(steps, routerStep{[]string{"/ip/address/print", "=.proplist=address,interface,actual-interface,disabled,invalid"},
					[][]string{{"!re", "=address=" + prefix, "=interface=routed-test", "=actual-interface=" + port}, {"!done"}}})
			}
			return steps
		}
		if stage.wantSlot != 0 {
			var arp [][]string
			if stage.arpStatus != "" {
				arp = append(arp, []string{"!re", "=address=192.0.2.8", "=mac-address=" + mac,
					"=interface=bridge-test", "=vrf=main", "=complete=true", "=status=" + stage.arpStatus})
			}
			if stage.arpConflict {
				arp = append(arp, []string{"!re", "=address=192.0.2.8", "=mac-address=02:00:00:00:00:25",
					"=interface=bridge-test", "=vrf=main", "=complete=true", "=status=reachable"})
			}
			steps = append(steps, routerStep{[]string{"/ip/arp/print",
				"=.proplist=address,mac-address,interface,vrf,status,complete,disabled,invalid,published"},
				append(arp, []string{"!done"})})
			iface := "bridge-test"
			switch stage.lease {
			case "":
				iface = ""
			case "wrong segment":
				iface = "bridge-other"
			}
			steps = append(steps, wiredDHCPServerStep(iface, nil))
			if iface == "bridge-test" {
				bound := func(ip string) []string {
					return []string{"!re", "=status=bound", "=active-server=dhcp1",
						"=active-mac-address=" + mac, "=active-address=" + ip, "=expires-after=1h"}
				}
				replies := [][]string{bound("192.0.2.8")}
				switch stage.lease {
				case "waiting":
					replies = [][]string{{"!re", "=status=waiting", "=active-server=dhcp1",
						"=active-mac-address=" + mac, "=active-address=192.0.2.8"}}
				case "missing":
					replies = [][]string{{"!re", "=status=bound", "=active-server=dhcp1",
						"=address=192.0.2.8", "=mac-address=" + mac}}
				case "conflict":
					replies = [][]string{bound("192.0.2.9")}
				case "ambiguous":
					replies = append(replies, bound("192.0.2.9"))
				}
				steps = append(steps, routerStep{[]string{"/ip/dhcp-server/lease/print",
					"=.proplist=status,expires-after,active-address,active-mac-address,active-server,disabled,block-access"},
					append(replies, []string{"!done"})})
			}
		}
		return steps
	}, healthStep([]string{"!trap", "=message=sensors unavailable"}))
	type port struct {
		Slot    int `json:"port_idx"`
		TX      int `json:"tx_bytes"`
		Clients []struct {
			MAC  string `json:"mac"`
			VLAN int    `json:"vlan"`
			IP   string `json:"ip"`
		} `json:"mac_table"`
	}
	type companionInform struct {
		Model       string   `json:"model"`
		Ports       []port   `json:"port_table"`
		HasTemp     *bool    `json:"has_temperature"`
		Temperature *float64 `json:"general_temperature"`
	}
	informs := make(chan companionInform, 8)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		packet, err := wire.Decode(body, key)
		if err != nil {
			// The unadopted gateway shares this endpoint.
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var msg companionInform
		if err := json.Unmarshal(packet.Payload, &msg); err != nil || msg.Model != identity.CompanionModel {
			t.Error("invalid companion inform")
			return
		}
		informs <- msg
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(controller.Close)
	url := controller.URL + "/inform"
	stateDir := filepath.Join(dir, "companion")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := identity.OpenCompanion(stateDir, url)
	if err != nil {
		t.Fatal(err)
	}
	err = store.SaveSession(identity.Session{Adopted: true, Key: key, Mode: identity.GCM})
	if closeErr := store.Close(); closeErr != nil || err != nil {
		t.Fatalf("prepare adopted companion: save %v, close %v", err, closeErr)
	}
	writeFixture(t, dir, "ca.pem", ca)
	cfg = strings.Replace(cfg, privateMarker+".example:8729", router, 1)
	cfg = strings.Replace(cfg, "http://192.0.2.10:8080/inform", url, 1)
	cfg = strings.Replace(cfg, "  - {slot: 1, role: lan, counter_source: lan-test}\n", "", 1)
	cfg = strings.Replace(cfg, "unifi:\n", "unifi:\n  inform_interval: 5s\n", 1)
	cfg += fmt.Sprintf("polling: {interval: 1s, timeout: 500ms}\ncompanion:\n  state_dir: %q\n  wired_clients: {bridge: bridge-test, untagged_vlan: 10}\n  ports:\n    - {slot: 2, counter_source: lan-test}\n    - {slot: 3, counter_source: lan-other}\n    - {slot: 7, counter_source: routed-test}\n", stateDir)
	path := writeFixture(t, dir, "config.yaml", []byte(cfg))
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	exit := make(chan int, 1)
	go func() { exit <- run(ctx, []string{"-config", path}, io.Discard, io.Discard) }()
	defer func() {
		cancel()
		select {
		case code := <-exit:
			if code != 0 {
				t.Errorf("service exit %d", code)
			}
		case <-time.After(2 * time.Second):
			t.Error("service did not stop")
		}
	}()
	for n, stage := range stages {
		phase.Store(int32(n))
		for {
			select {
			case msg := <-informs:
				rows := msg.Ports
				if len(rows) != 10 || rows[1].Slot != 2 || rows[2].Slot != 3 {
					t.Fatal("missing mapped companion slot")
				}
				if rows[1].TX != 17+n {
					continue
				}
				if msg.HasTemp == nil || *msg.HasTemp || msg.Temperature != nil {
					t.Fatal("rejected optional health query was reported as a temperature")
				}
				for _, p := range []port{rows[1], rows[2], rows[6]} {
					if p.Slot != stage.wantSlot {
						if p.Clients == nil || len(p.Clients) != 0 {
							t.Fatalf("%s: slot %d did not explicitly clear clients: %+v", stage.name, p.Slot, p)
						}
					} else if len(p.Clients) != 1 || p.Clients[0].MAC != mac || p.Clients[0].VLAN != stage.wantVLAN || p.Clients[0].IP != stage.wantIP {
						t.Fatalf("%s: unexpected client mapping: %+v", stage.name, p)
					}
				}
			case <-ctx.Done():
				t.Fatalf("no inform for fresh poll in stage %q", stage.name)
			}
			break
		}
	}
}

type companionTestLog struct {
	bytes.Buffer
	failure atomic.Bool
}

func (l *companionTestLog) Write(data []byte) (int, error) {
	n, err := l.Buffer.Write(data)
	if err == nil && bytes.Contains(data, []byte(`"device":"companion"`)) &&
		bytes.Contains(data, []byte(`"msg":"inform exchange failed"`)) &&
		bytes.Contains(data, []byte(`"reason":"inform endpoint returned an unexpected HTTP status"`)) {
		l.failure.Store(true)
	}
	return n, err
}

func TestCompanionMACOfflineCLI(t *testing.T) {
	dir, cfg := configFixture(t)
	cfg = strings.Replace(cfg, "  - {slot: 1, role: lan, counter_source: lan-test}\n", "", 1)
	oldDir, freshDir := filepath.Join(dir, "old"), filepath.Join(dir, "fresh")
	for _, path := range []string{oldDir, freshDir} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	makeConfig := func(state, options string) string {
		return writeFixture(t, dir, "cli.yaml", []byte(cfg+fmt.Sprintf("companion:\n  state_dir: %q\n  ports: [{slot: 2, counter_source: lan-test}]\n%s", state, options)))
	}
	invoke := func(path string, want int, message string, args ...string) {
		t.Helper()
		var stderr bytes.Buffer
		code := run(context.Background(), append([]string{"-config", path}, args...), io.Discard, &stderr)
		if code != want || !strings.Contains(stderr.String(), message) {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
	}
	read := func(state string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(state, "identity.json"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	invoke(makeConfig(oldDir, ""), 0, "", "-init-companion")
	oldStore, err := identity.OpenCompanion(oldDir, "http://192.0.2.10:8080/inform")
	if err != nil {
		t.Fatal(err)
	}
	if err := oldStore.SaveSession(identity.Session{Adopted: true, Key: "0123456789abcdef0123456789abcdef", Mode: identity.GCM}); err != nil {
		t.Fatal(err)
	}
	oldStore.Close()
	gatewayDir := filepath.Join(dir, "state")
	old, gateway := read(oldDir), read(gatewayDir)
	var gw identity.Record
	if err := json.Unmarshal([]byte(gateway), &gw); err != nil {
		t.Fatal(err)
	}
	const mac = "00:00:5e:00:53:08"
	options := fmt.Sprintf("  mac: %q\n  logical_uplink: {gateway_mac: %q, companion_mac: %q}\n", mac, gw.MAC, mac)
	for _, invalid := range []string{"00:00:00:00:00:00", "01:00:5e:00:53:08", "ff:ff:ff:ff:ff:ff", "00-00-5e-00-53-08"} {
		invoke(makeConfig(freshDir, fmt.Sprintf("  mac: %q\n", invalid)), 1, "companion.mac", "-check")
	}
	defaultLink := fmt.Sprintf("  logical_uplink: {gateway_mac: %q, companion_mac: %q}\n", gw.MAC, mac)
	invoke(makeConfig(freshDir, defaultLink), 1, "locally administered", "-check")
	invoke(makeConfig(freshDir, strings.Replace(options, gw.MAC, "02:00:00:00:00:07", 1)), 1, "does not match the gateway identity", "-init-companion")
	invoke(makeConfig(freshDir, strings.Replace(options, mac, "02:00:00:00:00:08", 1)), 1, "must match", "-check")
	invoke(makeConfig(freshDir, fmt.Sprintf("  mac: %q\n", gw.MAC)), 1, "overlaps", "-init-companion")
	invoke(makeConfig(freshDir, options), 0, "", "-init-companion")
	fresh := read(freshDir)
	var flex identity.Record
	if err := json.Unmarshal([]byte(fresh), &flex); err != nil || flex.Model != identity.CompanionModel || flex.MAC != mac || flex.Serial != "00005e005308" || flex.Session.Adopted {
		t.Fatal("incorrect fresh Flex identity")
	}
	invoke(makeConfig(freshDir, options), 0, "", "-init-companion")
	invoke(makeConfig(freshDir, strings.ReplaceAll(options, mac, "02:00:00:00:00:08")), 1, "does not match the saved Flex identity")
	invoke(makeConfig(oldDir, ""), 0, "", "-init-companion")
	if old != read(oldDir) || gateway != read(gatewayDir) || fresh != read(freshDir) {
		t.Fatal("restart, mismatch or rollback changed a record")
	}
}

func companionPollSteps(tx, board string) []routerStep {
	steps := measuredPollSteps(tx)
	steps[1].request[1] += ",board-name"
	steps[1].replies[0] = append(steps[1].replies[0], "=board-name="+board)
	return steps
}

func TestMeasuredRB5009CompanionAutomapping(t *testing.T) {
	const key = "fedcba9876543210fedcba9876543210"
	dir, cfg := configFixture(t)
	router, ca := routerPollingFixture(t, func() []routerStep {
		steps := companionPollSteps("17", "RB5009UPr+S+IN")
		var inventory, members, counters [][]string
		tx := map[string]string{"renamed-four": "400", "ether7": "800", "reserved-by-alias": "700"}
		for _, p := range []struct{ id, name, physical string }{
			{"1", "wan-test", "ether1"}, {"2", "lan-test", "ether2"},
			{"3", "moved-wan", "ether3"}, {"4", "renamed-four", "ether4"},
			{"5", "ambiguous-a", "ether5"}, {"A", "ambiguous-b", "ether5"},
			{"6", "not-a-member", "ether6"}, {"7", "ether7", "ether8"},
			{"8", "reserved-by-alias", "ether7"},
		} {
			inventory = append(inventory, []string{"!re", "=.id=*" + p.id, "=name=" + p.name, "=default-name=" + p.physical, "=running=true"})
			if p.name != "not-a-member" {
				members = append(members, []string{"!re", "=bridge=bridge-test", "=interface=" + p.name})
			}
			if p.name != "lan-test" && p.name != "wan-test" {
				value := tx[p.name]
				if value == "" {
					value = "300"
				}
				counters = append(counters, []string{"!re", "=name=" + p.name, "=running=true", "=rx-byte=200", "=tx-byte=" + value})
			}
		}
		for _, name := range []string{"provider-vlan", "provider-ppp"} {
			counters = append(counters, []string{"!re", "=name=" + name, "=running=true", "=rx-byte=22", "=tx-byte=44"})
		}
		stats := &steps[2]
		stats.replies = append(stats.replies[:len(stats.replies)-1], counters...)
		stats.replies = append(stats.replies, []string{"!done"})
		return append(steps[1:],
			routerStep{[]string{"/interface/ethernet/print", "=.proplist=.id,name,default-name,running,disabled,loop-protect-status"}, append(inventory, []string{"!done"})},
			activeRoutesStep([][]string{{"!re", "=dst-address=0.0.0.0/0", "=active=true", "=routing-table=main", "=immediate-gw=provider-ppp"}}),
			routerStep{[]string{"/interface/vlan/print", "=.proplist=name,interface"}, [][]string{{"!re", "=name=provider-vlan", "=interface=moved-wan"}, {"!done"}}},
			routerStep{[]string{"/interface/pppoe-client/print", "=.proplist=name,interface"}, [][]string{{"!re", "=name=provider-ppp", "=interface=provider-vlan"}, {"!done"}}},
			routerStep{[]string{"/interface/bridge/port/print", "=.proplist=bridge,interface,disabled,invalid"}, append(members, []string{"!done"})},
			routerStep{[]string{"/interface/bridge/host/print", "=.proplist=bridge,on-interface,mac-address,vid,dynamic,local,disabled,invalid"}, [][]string{
				{"!re", "=bridge=bridge-test", "=on-interface=lan-test", "=mac-address=02:00:00:00:00:24", "=dynamic=true"}, {"!done"},
			}},
			routerStep{[]string{"/interface/ethernet/poe/print", "=.proplist=.id,name,poe-out"}, [][]string{
				{"!re", "=.id=*B", "=name=lan-test", "=poe-out=auto-on"}, {"!done"},
			}},
			routerStep{[]string{"/interface/ethernet/poe/monitor", "=numbers=*B", "=once=", "=.proplist=name,poe-out-status,poe-out-power"}, [][]string{
				{"!re", "=name=lan-test", "=poe-out-status=powered-on", "=poe-out-power=3.2W"}, {"!done"},
			}},
			netwatchConfigStep(nil),
			routerStep{[]string{"/interface/ethernet/monitor", "=numbers=*7,*2,*4,*1", "=once=", "=.proplist=name,status,rate,full-duplex"}, [][]string{
				{"!re", "=name=lan-test", "=status=link-ok", "=rate=2.5Gbps", "=full-duplex=true"}, {"!done"},
			}},
			routerStep{[]string{"/ip/arp/print", "=.proplist=address,mac-address,interface,vrf,status,complete,disabled,invalid,published"}, [][]string{
				{"!re", "=address=192.0.2.24", "=mac-address=02:00:00:00:00:24", "=interface=bridge-test", "=vrf=main", "=complete=true", "=status=reachable"}, {"!done"},
			}},
			wiredDHCPServerStep("", nil),
			routerStep{[]string{"/system/health/print", "=.proplist=name,value,type"}, [][]string{
				{"!re", "=name=jack-voltage", "=value=48.2", "=type=V"},
				{"!re", "=name=2pin-voltage", "=value=0", "=type=V"},
				{"!re", "=name=poe-in-voltage", "=value=0", "=type=V"}, {"!done"},
			}},
			routerStep{[]string{"/interface/ethernet/poe/settings/print", "=.proplist=jack-poe-out-max-power,psu1-poe-out-max-power"}, [][]string{
				{"!re", "=jack-poe-out-max-power=71W"}, {"!done"},
			}},
		)
	})
	type port struct {
		Slot    int             `json:"port_idx"`
		TX      *uint64         `json:"tx_bytes"`
		Up      *bool           `json:"up"`
		Speed   *uint32         `json:"speed"`
		Duplex  *bool           `json:"full_duplex"`
		PoE     *string         `json:"poe_power"`
		Clients json.RawMessage `json:"mac_table"`
	}
	type inform struct {
		Ports  []port `json:"port_table"`
		Budget uint32 `json:"total_max_power"`
	}
	informs := make(chan inform, 4)
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if packet, err := wire.Decode(body, key); err == nil {
			var msg inform
			if err := json.Unmarshal(packet.Payload, &msg); err != nil {
				t.Error(err)
			} else {
				informs <- msg
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer controller.Close()
	url := controller.URL + "/inform"
	stateDir := filepath.Join(dir, "companion")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := identity.OpenCompanion(stateDir, url)
	if err != nil {
		t.Fatal(err)
	}
	err = store.SaveSession(identity.Session{Adopted: true, Key: key, Mode: identity.GCM})
	if closeErr := store.Close(); closeErr != nil || err != nil {
		t.Fatalf("fixture state: save %v, close %v", err, closeErr)
	}
	writeFixture(t, dir, "ca.pem", ca)
	cfg = strings.Replace(cfg, privateMarker+".example:8729", router, 1)
	cfg = strings.Replace(cfg, "http://192.0.2.10:8080/inform", url, 1)
	cfg = strings.Replace(cfg, "  - {slot: 1, role: lan, counter_source: lan-test}\n", "", 1)
	cfg = strings.Replace(cfg, "routeros:\n", "routeros:\n  port_speed: true\n  poe_inventory: true\n  poe_capability_profile: rb5009upr-48v\n", 1)
	cfg = strings.Replace(cfg, "unifi:\n", "unifi:\n  inform_interval: 5s\n", 1)
	cfg += fmt.Sprintf("polling: {interval: 1h, timeout: 2s}\ncompanion:\n  state_dir: %q\n  wired_clients: {bridge: bridge-test, untagged_vlan: 1}\n", stateDir)
	writeFixture(t, dir, "no-map.yaml", []byte(cfg))
	if _, err := config.Load(filepath.Join(dir, "no-map.yaml")); err != nil {
		t.Fatalf("config without explicit mappings: %v", err)
	}
	cfg += "  ports:\n    - {slot: 1, counter_source: ether4}\n    - {slot: 6, counter_source: ether7}\n"
	path := writeFixture(t, dir, "config.yaml", []byte(cfg))
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	exit := make(chan int, 1)
	go func() {
		if binary := os.Getenv("STATFERRY_TEST_BINARY"); binary != "" {
			cmd := exec.CommandContext(ctx, binary, "-config", path)
			cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
			cmd.WaitDelay = 3 * time.Second
			if output, err := cmd.CombinedOutput(); err != nil && ctx.Err() == nil {
				t.Errorf("binary failed: %v\n%s", err, output)
				exit <- 1
				return
			}
			exit <- 0
			return
		}
		exit <- run(ctx, []string{"-config", path}, io.Discard, io.Discard)
	}()
	defer func() {
		cancel()
		if code := <-exit; code != 0 {
			t.Errorf("service exit %d", code)
		}
	}()
	for {
		select {
		case msg := <-informs:
			rows := msg.Ports
			if len(rows) != 10 || rows[1].TX == nil {
				continue
			}
			wantTX := map[int]uint64{1: 400, 2: 17, 6: 800}
			for i, row := range rows[:8] {
				want, mapped := wantTX[i+1]
				if row.Slot != i+1 || (row.TX != nil) != mapped ||
					mapped && (*row.TX != want || row.Up == nil || !*row.Up) ||
					!mapped && (row.Up != nil || row.Speed != nil || row.PoE != nil || string(row.Clients) != "[]") {
					t.Fatalf("slot %d: unexpected observation %+v", i+1, row)
				}
			}
			lan := rows[1]
			if lan.Speed == nil || *lan.Speed != 2500 || lan.Duplex == nil || !*lan.Duplex ||
				lan.PoE == nil || *lan.PoE != "3.2" || msg.Budget != 71 || string(lan.Clients) != `[{"mac":"02:00:00:00:00:24","age":0,"vlan":1,"static":false,"ip":"192.0.2.24"}]` {
				t.Fatalf("renamed LAN lost telemetry: %+v", lan)
			}
			return
		case <-ctx.Done():
			t.Fatal("did not receive measured Flex inform")
		}
	}
}

func TestStandaloneSwitch(t *testing.T) {
	dir, cfg := configFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var informs atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer cancel()
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		packet, err := wire.Decode(body, wire.DefaultKey)
		if err != nil {
			t.Error(err)
			return
		}
		var message struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(packet.Payload, &message) != nil || message.Model != identity.CompanionModel {
			t.Errorf("unexpected model %q", message.Model)
		}
		informs.Add(1)
	}))
	defer server.Close()
	cfg, _, _ = strings.Cut(cfg, "  state_dir:")
	cfg = strings.Replace(cfg, "http://192.0.2.10:8080", server.URL, 1)
	cfg = strings.Replace(cfg, privateMarker+".example:8729", "127.0.0.1:1", 1)
	cfg += fmt.Sprintf("companion:\n  standalone: true\n  state_dir: %q\n", filepath.Join(dir, "state"))
	path := writeFixture(t, dir, "standalone.yaml", []byte(cfg))
	if _, err := config.Load(path); err == nil {
		t.Fatal("accepted missing switch ports")
	}
	cfg += "  ports:\n    - {slot: 8, counter_source: sfp-sfpplus8}\n"
	writeFixture(t, dir, "bad.yaml", []byte(cfg+"ports: [{slot: 5, role: wan, counter_source: wan-test}]\n"))
	if _, err := config.Load(filepath.Join(dir, "bad.yaml")); err == nil {
		t.Fatal("accepted gateway ports")
	}
	writeFixture(t, dir, "standalone.yaml", []byte(cfg))
	for _, args := range [][]string{{"-init-companion", "-config", path}, {"-config", path}} {
		var logs bytes.Buffer
		if code := run(ctx, args, io.Discard, &logs); code != 0 {
			t.Fatalf("exit %d: %s", code, logs.String())
		}
	}
	if informs.Load() != 1 {
		t.Fatalf("got %d switch informs", informs.Load())
	}
}
