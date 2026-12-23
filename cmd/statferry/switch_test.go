package main

import (
	"fmt"
	"net/http/httptest"
	"statferry/internal/routeros"
	"statferry/internal/telemetry"
	"strings"
	"testing"
	"time"
)

func TestCRS309Metrics(t *testing.T) {
	var inv []routeros.PhysicalPort
	for i := 8; i > 0; i-- {
		inv = append(inv, routeros.PhysicalPort{Name: fmt.Sprintf("test%d", i), DefaultName: fmt.Sprintf("sfp-sfpplus%d", i)})
	}
	if _, err := mapCRS309(inv[1:], 1); err == nil {
		t.Fatal("accepted missing port")
	}
	if _, err := mapCRS309(append(inv, inv[0]), 1); err == nil {
		t.Fatal("accepted duplicate port")
	}
	ports, err := mapCRS309(inv, 1)
	if err != nil || !ports[0].Uplink || ports[7].CounterSource != "test8" {
		t.Fatal(ports, err)
	}
	tracker, err := telemetry.NewTracker(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	h := switchMetrics(ports, tracker.Snapshot)
	get := func() string {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		return w.Body.String()
	}
	if get() != "statferry_fresh 0\n" {
		t.Fatal("missing sample reported")
	}
	temp := 42.5
	tracker.Observe(telemetry.Sample{ObservedAt: time.Now(), Interfaces: []telemetry.Interface{{Name: "test8", RXBytes: 234, LinkState: telemetry.LinkUp, SFP: &telemetry.SFPObservation{TemperatureC: &temp}}}})
	body := get()
	for _, field := range []string{"statferry_fresh 1", `statferry_port_rx_bytes_total{slot="8"} 234`, `statferry_port_temperature_celsius{slot="8"} 42.5`} {
		if !strings.Contains(body, field) {
			t.Fatal(body)
		}
	}
	if strings.Contains(body, "test8") {
		t.Fatal("leaked interface name")
	}
}
