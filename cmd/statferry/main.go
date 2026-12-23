package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"statferry/internal/config"
	"statferry/internal/identity"
	"statferry/internal/ipfix"
	"statferry/internal/iptoasn"
	"statferry/internal/routeros"
	"statferry/internal/telemetry"
	"statferry/internal/unifi"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if code := run(ctx, os.Args[1:], os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	const usage = "Usage: statferry -version | statferry -config FILE [-check | -doctor | -init-companion | -synthetic | -compare-snmp | -inspect-ports | -trace-port-speed] [-report-wan-media]"
	version := runningVersion()
	if len(args) == 1 && args[0] == "-version" {
		fmt.Fprintln(stdout, version)
		return 0
	}
	flags := flag.NewFlagSet("statferry", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", "", "")
	check := flags.Bool("check", false, "")
	doctor := flags.Bool("doctor", false, "")
	initCompanion := flags.Bool("init-companion", false, "")
	synthetic := flags.Bool("synthetic", false, "")
	compareSNMP := flags.Bool("compare-snmp", false, "")
	inspect := flags.Bool("inspect-ports", false, "")
	reportWANMedia := flags.Bool("report-wan-media", false, "")
	tracePortSpeed := flags.Bool("trace-port-speed", false, "")
	parseErr := flags.Parse(args)
	if errors.Is(parseErr, flag.ErrHelp) {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	modes := 0
	for _, enabled := range []bool{*initCompanion, *check, *doctor, *synthetic, *compareSNMP, *inspect} {
		if enabled {
			modes++
		}
	}
	if parseErr != nil || *path == "" || flags.NArg() != 0 || modes > 1 || ((*tracePortSpeed || *reportWANMedia) && modes != 0) {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if *doctor {
		return runDoctor(ctx, *path, stdout)
	}
	logger := slog.New(slog.NewJSONHandler(stderr, nil))
	if *inspect {
		if err := inspectPorts(ctx, *path, stdout); err != nil {
			logger.Error("port inspection failed", "reason", err.Error())
			return 1
		}
		return 0
	}
	settings, err := config.Load(*path)
	if err != nil {
		logger.Error("configuration rejected", "reason", err.Error())
		return 1
	}
	if settings.StandaloneSwitch() && (*reportWANMedia || *compareSNMP) {
		logger.Error("gateway option unavailable in standalone switch mode")
		return 1
	}
	if *check {
		fmt.Fprintln(stdout, "Configuration and local mounts are valid.")
		return 0
	}
	if *compareSNMP {
		status, err := compareSNMPOnce(ctx, settings, stdout)
		if err != nil {
			logger.Error("SNMP comparison unavailable", "reason", err.Error())
		}
		return status
	}
	if *synthetic && len(settings.Ports) == 0 {
		logger.Error("synthetic mode requires explicit ports")
		return 1
	}
	if *synthetic && settings.Companion != nil {
		logger.Error("companion requires measured mode")
		return 1
	}
	if *initCompanion && settings.Companion == nil {
		logger.Error("companion configuration required")
		return 1
	}
	settings.ReportWANMedia = settings.ReportWANMedia || *reportWANMedia
	if !*initCompanion {
		if err := resolveSwitchPorts(ctx, &settings); err != nil {
			logger.Error("switch mapping failed", "reason", err.Error())
			return 1
		}
	}
	var autoMapping *routeros.AutoMapping
	if settings.AutomaticGateway() && !*initCompanion {
		discovery, err := routeros.New(settings.RouterOS, settings.Polling)
		if err != nil {
			logger.Error("automatic mapping failed", "reason", err.Error())
			return 1
		}
		bridge := ""
		if settings.Companion != nil && settings.Companion.WiredClients != nil {
			bridge = settings.Companion.WiredClients.Bridge
		}
		mapping, err := discovery.DiscoverAutoMapping(ctx, bridge)
		if err == nil && settings.Companion != nil {
			err = mapping.ValidateCompanion(settings.Companion.Ports)
		}
		if err != nil {
			logger.Error("automatic mapping failed", "reason", err.Error())
			return 1
		}
		settings.Ports = mapping.Ports(settings.Companion != nil)
		if settings.Companion != nil && settings.Companion.WiredClients != nil {
			settings.Companion.WiredClients.Bridge = mapping.Bridge()
		}
		autoMapping = &mapping
		logger.Info("automatic WAN and LAN mapping resolved")
	}
	var state *identity.Store
	if settings.StandaloneSwitch() && settings.Companion.Profile == config.AggregationProfile {
		state, err = identity.OpenAggregation(settings.Companion.StateDir, settings.UniFi.InformURL, settings.Companion.MAC)
	} else if settings.StandaloneSwitch() {
		state, err = identity.OpenCompanionWithMAC(settings.Companion.StateDir, settings.UniFi.InformURL, settings.Companion.MAC)
	} else {
		state, err = identity.Open(settings.UniFi.StateDir, settings.UniFi.InformURL)
	}
	if err != nil {
		logger.Error("identity state rejected", "reason", err.Error())
		return 1
	}
	var runErr error
	if autoMapping != nil {
		runErr = selectAutomaticWANSlot(state, &settings)
	} else if !*initCompanion && !settings.StandaloneSwitch() {
		runErr = state.ClearAutomaticWANLayout()
	}
	if runErr != nil {
		_ = state.Close()
		logger.Error("gateway layout rejected", "reason", runErr.Error())
		return 1
	}
	if *initCompanion && !settings.StandaloneSwitch() {
		var companion *identity.Store
		companion, runErr = openCompanion(*settings.Companion, state.Current())
		if runErr == nil {
			runErr = companion.Close()
		}
	} else if *synthetic {
		logger.Info("service started", "telemetry", "synthetic", "version", version)
		runErr = unifi.New(state, settings.Ports).Run(ctx, logger, settings.UniFi.InformInterval)
	} else if !*initCompanion {
		runErr = runMeasured(ctx, settings, state, logger, *tracePortSpeed, autoMapping, version)
	}
	closeErr := state.Close()
	if runErr != nil {
		logger.Error("bridge stopped", "reason", runErr.Error(), "version", version)
		return 1
	}
	if closeErr != nil {
		logger.Error("could not close identity state", "reason", closeErr.Error(), "version", version)
		return 1
	}
	logger.Info("service stopped", "version", version)
	return 0
}

// For an existing adopted layout the saved controller slot wins. The
// gateway-only aggregate moves to an unclaimed LAN slot if necessary.
func selectAutomaticWANSlot(state *identity.Store, settings *config.Config) error {
	slot, err := state.AutomaticWANSlot(settings.Ports[0].Slot)
	if err != nil {
		return err
	}
	if slot == 6 && settings.Companion != nil && settings.Companion.LogicalUplink != nil {
		return errors.New("saved WAN slot overlaps reserved logical uplink; retain explicit ports")
	}
	settings.Ports[0].Slot = slot
	if len(settings.Ports) > 1 && settings.Ports[1].Slot == slot {
		settings.Ports[1].Slot = 2
	}
	return nil
}

func runMeasured(ctx context.Context, settings config.Config, state *identity.Store, logger *slog.Logger, tracePortSpeed bool, autoMapping *routeros.AutoMapping, version string) error {
	var companionState *identity.Store
	if settings.Companion != nil && !settings.StandaloneSwitch() {
		var err error
		companionState, err = openCompanion(*settings.Companion, state.Current())
		if err != nil {
			if settings.Companion.MAC != "" {
				return err
			}
			logger.Warn("companion identity state rejected", "reason", err.Error())
		} else {
			defer companionState.Close()
		}
	}
	var wiredClients *config.WiredClients
	if settings.Companion != nil {
		wiredClients = settings.Companion.WiredClients
	}
	var speedSources []string
	if settings.RouterOS.PortSpeed {
		for _, port := range settings.Ports {
			speedSources = append(speedSources, port.CounterSource)
		}
		if settings.Companion != nil {
			for _, port := range settings.Companion.Ports {
				speedSources = append(speedSources, port.CounterSource)
			}
		}
	}
	collector, err := routeros.NewWithPortTelemetry(settings.RouterOS, settings.Polling, wiredClients, speedSources)
	if err != nil {
		return err
	}
	if autoMapping != nil {
		collector.ObserveAutoMapping(*autoMapping)
	}
	identities := []string{state.Current().MAC}
	if companionState != nil || settings.StandaloneSwitch() {
		collector.ObserveCompanionLAN(settings.Companion.Ports, settings.Ports)
	}
	if companionState != nil {
		identities = append(identities, companionState.Current().MAC)
	}
	collector.ObserveLLDPOn(settings.Ports, identities...)
	collector.ObserveSTPOn(settings.Ports)
	if settings.Companion != nil && settings.RouterOS.PoEInventory {
		var sources, extended []string
		for _, port := range settings.Companion.Ports {
			if port.Slot >= 2 && port.Slot <= 4 {
				sources = append(sources, port.CounterSource)
			} else {
				extended = append(extended, port.CounterSource)
			}
		}
		collector.ObservePoEOn(sources, extended)
	}
	var wanPorts int
	var wanSource string
	var wanOperatorSources []string
	for _, port := range settings.Ports {
		if port.Role != "wan" {
			continue
		}
		wanPorts++
		wanSource = port.CounterSource
		collector.ObserveWANLinkOn(port.CounterSource, settings.ReportWANMedia)
		if wanPorts <= 2 && port.ISPName == "" {
			wanOperatorSources = append(wanOperatorSources, port.CounterSource)
		}
		if settings.ReportWANLease {
			collector.ObserveWANLeaseOn(port.CounterSource)
		}
	}
	if wanPorts == 1 {
		collector.ObserveWANMonitor(wanSource)
	}
	if len(wanOperatorSources) != 0 {
		db, err := iptoasn.Load()
		if err != nil {
			logger.Warn("automatic WAN operator lookup unavailable", "reason", err.Error())
		} else {
			collector.ObserveWANOperatorOn(db, wanOperatorSources)
		}
	}
	tracker, err := telemetry.NewTracker(2*settings.Polling.Interval + settings.Polling.Timeout)
	if err != nil {
		return err
	}
	var receiver *ipfix.Receiver
	if settings.IPFIX != nil {
		receiver, err = ipfix.Open(*settings.IPFIX)
		if err != nil {
			return err
		}
	}
	var mu sync.Mutex
	snapshot := func(now time.Time) telemetry.Snapshot {
		mu.Lock()
		defer mu.Unlock()
		current := tracker.Snapshot(now)
		if autoMapping != nil && settings.Companion != nil && current.CompanionLAN == nil {
			// On an outage, automatic slots must not fall back to explicit
			// override names. Preserve the empty layout so the companion
			// sends empty client tables even when the last poll is stale.
			current.CompanionLAN = &[8]string{}
		}
		return current
	}
	if settings.StandaloneSwitch() && settings.Companion.MetricsListen != "" {
		server, err := serveSwitchMetrics(settings.Companion, snapshot)
		if err != nil {
			return err
		}
		defer server.Close()
	}
	var client *unifi.Client
	if settings.StandaloneSwitch() {
		client = unifi.NewCompanion(state, *settings.Companion, snapshot)
	} else {
		client = unifi.NewWithTelemetry(state, settings.Ports, snapshot)
		client.ConfigureVirtualWAN(settings.Companion != nil && settings.Companion.LogicalUplink != nil)
	}
	pollCtx, stopPolling := context.WithCancel(ctx)
	var workers sync.WaitGroup
	logger.Info("service started", "telemetry", "measured", "version", version)
	if receiver != nil {
		workers.Go(func() {
			if err := receiver.Run(pollCtx, logger); err != nil {
				logger.Warn("IPFIX receiver stopped", "reason", err.Error())
			}
		})
	}
	workers.Go(func() {
		failed := false
		collector.Run(pollCtx, func(sample telemetry.Sample, err error) {
			mu.Lock()
			tracker.Observe(sample)
			mu.Unlock()
			unavailable := err != nil || sample.ObservedAt.IsZero()
			switch {
			case unavailable && !failed:
				if errors.Is(err, routeros.ErrAutoMappingChanged) {
					logger.Warn("automatic WAN or LAN mapping unavailable; port measurements withdrawn")
				} else {
					logger.Warn("RouterOS poll incomplete")
				}
			case !unavailable && failed:
				logger.Info("RouterOS polling resumed")
			}
			failed = unavailable
		})
	})
	if companionState != nil {
		companionLogger := logger.With("device", "companion")
		companion := unifi.NewCompanion(companionState, *settings.Companion, snapshot)
		if link := settings.Companion.LogicalUplink; link != nil {
			unifi.ConfigureLogicalUplink(client, companion, *link)
		}
		if tracePortSpeed {
			companion.EnablePortSpeedTrace(companionLogger)
		}
		workers.Go(func() {
			if err := companion.Run(pollCtx, companionLogger, settings.UniFi.InformInterval); err != nil {
				companionLogger.Warn("companion inform stopped", "reason", err.Error())
			}
		})
	}
	if tracePortSpeed {
		client.EnablePortSpeedTrace(logger)
	}
	err = client.Run(ctx, logger, settings.UniFi.InformInterval)
	stopPolling()
	workers.Wait()
	return err
}

func openCompanion(settings config.Companion, gateway identity.Record) (*identity.Store, error) {
	if settings.MAC != "" {
		if settings.MAC == gateway.MAC {
			return nil, errors.New("companion.mac overlaps the gateway")
		}
		if link := settings.LogicalUplink; link != nil && link.GatewayMAC != gateway.MAC {
			return nil, errors.New("companion.logical_uplink.gateway_mac does not match the gateway identity")
		}
	}
	state, err := identity.OpenCompanionWithMAC(settings.StateDir, gateway.InformURL, settings.MAC)
	if err != nil {
		return nil, err
	}
	if state.Current().MAC == gateway.MAC {
		state.Close()
		return nil, errors.New("companion identity overlaps the gateway")
	}
	return state, nil
}
