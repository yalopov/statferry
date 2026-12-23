package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"statferry/internal/config"
	"statferry/internal/routeros"
	"statferry/internal/telemetry"
	"time"
)

func resolveSwitchPorts(ctx context.Context, settings *config.Config) error {
	if !settings.StandaloneSwitch() || settings.Companion.CRS309Uplink == 0 {
		return nil
	}
	c, err := routeros.New(settings.RouterOS, settings.Polling)
	if err != nil {
		return err
	}
	inventory, err := c.InspectPorts(ctx)
	if err != nil {
		return err
	}
	settings.Companion.Ports, err = mapCRS309(inventory.Ports, settings.Companion.CRS309Uplink)
	return err
}

func mapCRS309(ports []routeros.PhysicalPort, uplink int) ([]config.LANPort, error) {
	mapped := make([]config.LANPort, 8)
	seen := map[string]bool{}
	for i := range mapped {
		factory := fmt.Sprintf("sfp-sfpplus%d", i+1)
		for _, p := range ports {
			if p.DefaultName != factory {
				continue
			}
			if mapped[i].Slot != 0 || p.Name == "" || seen[p.Name] || p.IdentityAmbiguous {
				return nil, errors.New("ambiguous CRS309 port")
			}
			seen[p.Name] = true
			mapped[i] = config.LANPort{Slot: i + 1, CounterSource: p.Name, Uplink: i+1 == uplink}
		}
		if mapped[i].Slot == 0 {
			return nil, errors.New("incomplete CRS309 port inventory")
		}
	}
	return mapped, nil
}

func switchMetrics(ports []config.LANPort, snapshot func(time.Time) telemetry.Snapshot) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		s := snapshot(time.Now())
		if s.Freshness != telemetry.Fresh {
			fmt.Fprintln(w, "statferry_fresh 0")
			return
		}
		fmt.Fprintln(w, "statferry_fresh 1")
		if v := s.Resources; v != nil {
			fmt.Fprintf(w, "statferry_cpu_percent %g\nstatferry_memory_total_bytes %d\nstatferry_memory_free_bytes %d\nstatferry_uptime_seconds %g\n", v.CPUPercent, v.MemoryTotalBytes, v.MemoryFreeBytes, v.Uptime.Seconds())
		}
		if s.DeviceTemperatureC != nil {
			fmt.Fprintf(w, "statferry_temperature_celsius %g\n", *s.DeviceTemperatureC)
		}
		for _, p := range ports {
			a, ok := s.Interface(p.CounterSource)
			if !ok {
				continue
			}
			write := func(name string, value any) {
				fmt.Fprintf(w, "statferry_port_%s{slot=\"%d\"} %v\n", name, p.Slot, value)
			}
			write("rx_bytes_total", a.RXBytes)
			write("tx_bytes_total", a.TXBytes)
			if a.LinkState == telemetry.LinkUp {
				write("up", 1)
			} else if a.LinkState == telemetry.LinkDown {
				write("up", 0)
			}
			if a.LinkState != telemetry.LinkUp {
				continue
			}
			if a.LinkSpeedMbps > 0 {
				write("speed_mbps", a.LinkSpeedMbps)
			}
			if !p.Uplink {
				n := 0
				for _, c := range s.WiredClients {
					if c.Interface == p.CounterSource {
						n++
					}
				}
				write("learned_macs", n)
			}
			if sfp := a.SFP; sfp != nil {
				if sfp.RXPowerDBm != nil {
					write("rx_power_dbm", *sfp.RXPowerDBm)
				}
				if sfp.TXPowerDBm != nil {
					write("tx_power_dbm", *sfp.TXPowerDBm)
				}
				if sfp.TemperatureC != nil {
					write("temperature_celsius", *sfp.TemperatureC)
				}
			}
		}
	})
	return mux
}

func serveSwitchMetrics(c *config.Companion, snapshot func(time.Time) telemetry.Snapshot) (*http.Server, error) {
	l, err := net.Listen("tcp", c.MetricsListen)
	if err != nil {
		return nil, err
	}
	server := &http.Server{Handler: switchMetrics(c.Ports, snapshot), ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	go func() { _ = server.Serve(l) }()
	return server, nil
}
