// Package routeros reads telemetry from a verified RouterOS 7 API-SSL peer.
package routeros

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"slices"
	"time"

	"statferry/internal/config"
	"statferry/internal/iptoasn"
	"statferry/internal/telemetry"
)

var (
	errConnect              = errors.New("could not establish verified RouterOS API-SSL connection")
	errLogin                = errors.New("RouterOS API-SSL login failed")
	errReject               = errors.New("RouterOS rejected a telemetry query")
	errReply                = errors.New("RouterOS telemetry reply could not be read")
	errResourcesUnavailable = errors.New("RouterOS rejected the optional system resource query")
)

type Collector struct {
	autoMapping        *AutoMapping
	companion          *companionLAN
	lldp               *lldpMapping
	stpGateway         []config.Port
	wanMonitor         *wanMonitor
	wanLeaseSource     string
	wanOperatorDB      *iptoasn.Database
	wanOperatorSources []string
	wanSources         []string
	reportWANMedia     bool
	router             config.RouterOS
	polling            config.Polling
	tls                *tls.Config
	wiredClients       config.WiredClients
	portSpeedSources   []string
	poeSources         []string
	poeExtendedSources []string
	pollGate           chan struct{}
	connection         *pollConnection
}

func New(router config.RouterOS, polling config.Polling) (*Collector, error) {
	return NewWithWiredClients(router, polling, nil)
}

// NewWithWiredClients optionally adds client observations to the normal poll.
func NewWithWiredClients(router config.RouterOS, polling config.Polling, wiredClients *config.WiredClients) (*Collector, error) {
	return NewWithPortTelemetry(router, polling, wiredClients, nil)
}

// NewWithPortTelemetry optionally measures link speed on mapped physical ports.
func NewWithPortTelemetry(router config.RouterOS, polling config.Polling, wiredClients *config.WiredClients, sources []string) (*Collector, error) {
	host, err := router.ServerName()
	if err != nil {
		return nil, err
	}
	if polling.Interval < time.Second || polling.Interval > time.Hour ||
		polling.Timeout < 100*time.Millisecond || polling.Timeout > polling.Interval {
		return nil, errors.New("invalid RouterOS polling interval or timeout")
	}
	roots, err := router.TrustRoots()
	if err != nil {
		return nil, err
	}
	collector := &Collector{
		router: router, polling: polling, pollGate: make(chan struct{}, 1),
		tls: &tls.Config{ServerName: host, RootCAs: roots, MinVersion: tls.VersionTLS12},
	}
	if wiredClients != nil {
		if err := wiredClients.Validate(); err != nil {
			return nil, err
		}
		collector.wiredClients = *wiredClients
	}
	if router.PortSpeed {
		collector.portSpeedSources = append([]string(nil), sources...)
	}
	return collector, nil
}

// ObservePoEOn configures the mapped physical sources to monitor when PoE
// inventory is enabled. Call it before starting the collector.
func (c *Collector) ObservePoEOn(sources, extendedSources []string) {
	if c.router.PoEInventory {
		c.poeSources = append([]string(nil), sources...)
		c.poeExtendedSources = append(append([]string(nil), sources...), extendedSources...)
	}
}

// ObserveWANLeaseOn opts in to reporting DHCP for a mapped WAN. Call before Run.
func (c *Collector) ObserveWANLeaseOn(source string) {
	c.wanLeaseSource = source
}

// ObserveWANOperatorOn enables local ASN lookup for mapped WANs. Call before Run.
func (c *Collector) ObserveWANOperatorOn(db *iptoasn.Database, sources []string) {
	c.wanOperatorDB = db
	c.wanOperatorSources = slices.Clone(sources)
}

// Run polls serially until canceled. The callback receives partial data when a
// query fails after another has succeeded. The caller should return promptly.
func (c *Collector) Run(ctx context.Context, observe func(telemetry.Sample, error)) {
	defer c.Close()
	interval := c.polling.Interval
	delay := interval
	for ctx.Err() == nil {
		sample, err := c.Poll(ctx)
		if ctx.Err() != nil {
			return
		}
		observe(sample, err)
		if err == nil || errors.Is(err, errResourcesUnavailable) || errors.Is(err, ErrAutoMappingChanged) {
			delay = interval
		} else {
			delay = min(delay*2, max(time.Minute, interval))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// Close releases the polling session. A subsequent Poll can open a new one.
func (c *Collector) Close() {
	c.pollGate <- struct{}{}
	defer func() { <-c.pollGate }()
	c.closePollConnection()
}

func (c *Collector) closePollConnection() {
	if c.connection != nil {
		_ = c.connection.conn.Close()
		c.connection = nil
	}
}

// Poll performs one read-only attempt on the collector's authenticated session.
// Call Close when finished polling outside Run.
func (c *Collector) Poll(parent context.Context) (result telemetry.Sample, resultErr error) {
	ctx, cancel := context.WithTimeout(parent, c.polling.Timeout)
	defer cancel()
	select {
	case c.pollGate <- struct{}{}:
	case <-ctx.Done():
		return telemetry.Sample{}, ctx.Err()
	}
	defer func() { <-c.pollGate }()
	if err := ctx.Err(); err != nil {
		return telemetry.Sample{}, err
	}
	if c.wanMonitor != nil {
		defer func() {
			if resultErr != nil && !errors.Is(resultErr, errResourcesUnavailable) {
				c.wanMonitor.probes = nil
			}
		}()
	}
	conn := c.connection
	var stop func()
	var err error
	if conn == nil {
		conn, stop, err = c.openConnection(ctx)
	} else {
		stop, err = conn.bound(ctx)
		if err != nil {
			c.closePollConnection()
			return telemetry.Sample{}, pollError(ctx, err, errConnect)
		}
	}
	if err != nil {
		return telemetry.Sample{}, err
	}
	c.connection = conn
	defer func() {
		stop()
		if conn.failed || ctx.Err() != nil {
			c.closePollConnection()
		}
	}()
	s := conn.session

	usedPoEHealth := false
	// For a Flex companion, read temperature as optional telemetry after the
	// other commands unless the existing PoE budget query already read health.
	if c.companion != nil {
		defer func() {
			if resultErr != nil && !errors.Is(resultErr, errResourcesUnavailable) {
				result.DeviceTemperatureC = nil
				return
			}
			if !usedPoEHealth && !result.ObservedAt.IsZero() && !conn.failed && ctx.Err() == nil {
				health := s.systemHealth()
				if ctx.Err() == nil {
					result.DeviceTemperatureC = health.temperatureC
				}
			}
		}()
	}

	poeProfile := c.router.PoECapabilityProfile == config.PoEProfileRB5009UPr48V
	resources, board, resourceErr := s.readResources(poeProfile || c.companion != nil || c.autoMapping != nil, c.autoMapping != nil)
	if resourceErr != nil && !errors.Is(resourceErr, errReject) {
		return telemetry.Sample{}, pollError(ctx, resourceErr, errReply)
	}
	interfaces, names, interfaceErr := s.readInterfaces(c.autoMapping != nil)
	sample := telemetry.Sample{Resources: resources, Interfaces: interfaces}
	if resources != nil || len(interfaces) > 0 {
		sample.ObservedAt = time.Now()
	}
	if errors.Is(interfaceErr, errReject) {
		return sample, errReject
	}
	if interfaceErr != nil {
		return sample, pollError(ctx, interfaceErr, errReply)
	}
	finalOptionalFailed := false
	if resourceErr != nil {
		// A complete command rejection leaves the session usable. Keep
		// polling independent telemetry, but distinguish this from absent
		// resource fields in a successful reply.
		defer func() {
			if resultErr == nil {
				if conn.failed && !finalOptionalFailed {
					resultErr = pollError(ctx, errReply, errReply)
				} else {
					resultErr = errResourcesUnavailable
				}
			}
		}()
	}
	var inventory []PhysicalPort
	var companion companionResolution
	var routes []activeRoute
	speedSources, poeSources := c.portSpeedSources, c.poeSources
	standardPoE := poeProfile && (board == "RB5009UPr+S+" || board == "RB5009UPr+S+IN")
	if standardPoE {
		poeSources = c.poeExtendedSources
	}
	if (c.companion != nil || c.autoMapping != nil) && rb5009(board) {
		projection := ethernetInventoryProjection
		if c.companion != nil {
			projection = companionPortProjection
		}
		readInventory := s.ethernetInventory
		if c.autoMapping != nil {
			readInventory = s.discoveryEthernetInventory
		}
		inventory, err = readInventory(projection)
		if projection == companionPortProjection && errors.Is(err, errReject) {
			// A device rejecting the optional property must still provide
			// the usual inventory for slot mapping, link speed, and PoE.
			inventory, _ = readInventory(ethernetInventoryProjection)
		}
		// An attempted read is shared even when RouterOS rejects it.
		if inventory == nil {
			inventory = []PhysicalPort{}
		}
	}
	bridge := c.wiredClients.Bridge
	var members map[string]int
	var autoWAN map[string]bool
	if c.autoMapping != nil {
		routes = s.discoveryRoutes()
		current, observed, ok := s.resolveAutoMapping(board, names, inventory, routes, c.autoMapping.bridgeOverride)
		if !ok || !c.autoMapping.same(current) || ctx.Err() != nil ||
			c.companion != nil && current.ValidateCompanion(c.companion.ports) != nil {
			// Keep the existing identities and independent resource data,
			// but withdraw all automatic port measurements. Do not switch
			// sources or carry forward rates from the prior mapping.
			sample.Interfaces = nil
			if c.companion != nil {
				sample.CompanionLAN = &[8]string{}
			}
			if conn.failed || ctx.Err() != nil {
				return sample, pollError(ctx, errReply, errReply)
			}
			return sample, ErrAutoMappingChanged
		}
		bridge, members, autoWAN = current.bridge, observed, current.wanPath
	}
	if c.companion != nil && rb5009(board) {
		if c.autoMapping == nil {
			routes = s.activeRoutes()
		}
		companion = c.companion.resolveWithMembers(s, inventory, names, routes, bridge, members, autoWAN)
		sample.CompanionLAN = &companion.slots
		speedSources = nil
		if c.router.PortSpeed {
			for _, port := range c.companion.gateway {
				speedSources = append(speedSources, port.CounterSource)
			}
		}
		poeSources = nil
		for i, source := range companion.slots {
			if source == "" {
				continue
			}
			if c.router.PortSpeed {
				speedSources = append(speedSources, source)
			}
			if c.router.PoEInventory && (standardPoE || i >= 1 && i <= 3) {
				poeSources = append(poeSources, source)
			}
		}
	}
	physicalClientPorts, bridgeMAC := make(map[string]bool), make(map[string]bool)
	if c.wiredClients.Bridge != "" {
		// Run optional queries last. Failure clears client evidence for this poll
		// while preserving the regular measurements and polling status.
		sample.WiredClients = s.wiredClients(c.wiredClients, inventory, physicalClientPorts, bridgeMAC)
		if conn.failed {
			// The session cannot carry more queries. The deferred cleanup closes it.
			return sample, parent.Err()
		}
	}
	if len(poeSources) != 0 && !conn.failed {
		s.observeMappedPoE(sample.Interfaces, poeSources, standardPoE, inventory)
	}
	if !conn.failed && c.wanLeaseSource != "" && ctx.Err() == nil {
		for i := range sample.Interfaces {
			if sample.Interfaces[i].Name == c.wanLeaseSource && sample.Interfaces[i].LinkState == telemetry.LinkUp {
				sample.Interfaces[i].WANLease = s.wanLease(c.wanLeaseSource)
				break
			}
		}
	}
	if conn.failed {
		return sample, pollError(ctx, errReply, errReply)
	}
	// Collect optional physical evidence after counters and SLA. Both use
	// the same view of the active routing table when SLA has probe data.
	checkWAN := false
	for i := range interfaces {
		if slices.Contains(c.wanSources, interfaces[i].Name) {
			interfaces[i].WANMediaRequested = c.reportWANMedia
			checkWAN = checkWAN || interfaces[i].LinkState == telemetry.LinkUp
		}
	}
	if c.wanMonitor != nil && ctx.Err() == nil {
		sample.WANMonitor, routes = c.wanMonitor.poll(s, interfaces, 2*c.polling.Interval, checkWAN && inventory == nil, routes)
	} else if inventory == nil && checkWAN && ctx.Err() == nil {
		routes = s.activeRoutes()
	}
	activeWANSource := directWANSource(routes)
	source := activeWANSource
	if !slices.Contains(c.wanSources, source) {
		source = ""
	}
	if !conn.failed && ctx.Err() == nil {
		s.observePhysicalLinks(interfaces, speedSources, source, c.reportWANMedia || (c.companion != nil && len(c.companion.gateway) == 0), inventory)
	}
	lan := c.routedLAN(sample.CompanionLAN, physicalClientPorts, names, routes)
	wiredIPv4Poll := !conn.failed && ctx.Err() == nil &&
		c.wiredClients.UntaggedVLAN != 0 && len(sample.WiredClients) != 0
	var arp []telemetry.ClientObservation
	if wiredIPv4Poll {
		if rows, err := s.arpEntries(); err == nil {
			arp = rows
			leases := s.wiredDHCPBindings(c.wiredClients.Bridge)
			enrichWiredIPv4(sample.WiredClients, arp, leases, c.wiredClients)
		}
	}
	pollErr := ctx.Err()
	if standardPoE && !conn.failed && pollErr == nil {
		usedPoEHealth = true
		health := s.systemHealth()
		watts := s.poeBudgetWatts(health.voltages)
		if ctx.Err() == nil {
			sample.PoEBudgetWatts = watts
			if c.companion != nil {
				sample.DeviceTemperatureC = health.temperatureC
			}
		}
	}
	if len(lan) != 0 && !conn.failed && ctx.Err() == nil {
		if !wiredIPv4Poll {
			arp, _ = s.arpEntries()
		}
		if !conn.failed && ctx.Err() == nil {
			sample.WiredClients = append(sample.WiredClients, s.activeRoutedClients(arp, lan, bridgeMAC)...)
		}
	}
	// Optional address reads come after counter and routed client observations.
	if c.wanOperatorDB != nil && !conn.failed && ctx.Err() == nil && slices.Contains(c.wanOperatorSources, source) {
		s.observeWANOperator(sample.Interfaces, source, c.wanLeaseSource == source, c.wanOperatorDB)
	}
	if c.lldp != nil && !conn.failed && ctx.Err() == nil {
		sample.LLDPNeighbors = c.collectLLDP(s, sample, names, inventory)
		finalOptionalFailed = conn.failed
	}
	// STP is independent: a lost monitor must not discard counters,
	// delay future polls or suppress measurements gathered above.
	if len(c.stpGateway) > 0 && !conn.failed && ctx.Err() == nil {
		c.observeSTP(s, &sample, names, inventory, activeWANSource)
		finalOptionalFailed = conn.failed
	}
	// The fault read is optional and last. A denied or interrupted
	// membership query has no effect on earlier telemetry.
	if !conn.failed && ctx.Err() == nil && companion.wanResolved {
		s.observeLoopProtection(ctx, sample.Interfaces, inventory, names, companion, bridge)
		finalOptionalFailed = conn.failed
	}
	if wiredIPv4Poll || len(c.wanSources) != 0 || c.wanMonitor != nil || finalOptionalFailed {
		return sample, parent.Err()
	}
	return sample, pollErr
}

type pollConnection struct {
	conn    net.Conn
	budget  io.LimitedReader
	failed  bool
	session session
}

func (c *pollConnection) Write(p []byte) (int, error) {
	if c.failed {
		return 0, errReply
	}
	n, err := c.conn.Write(p)
	if err != nil || n != len(p) {
		c.failed = true
	}
	return n, err
}

func (c *pollConnection) bound(ctx context.Context) (func(), error) {
	c.budget.N = 2 << 20
	deadline, _ := ctx.Deadline()
	if err := c.conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = c.conn.SetDeadline(time.Now())
		close(done)
	})
	return func() {
		if !stop() {
			<-done
		}
	}, nil
}

func (c *Collector) openConnection(ctx context.Context) (*pollConnection, func(), error) {
	username, password, err := c.router.Credentials()
	if err != nil {
		return nil, nil, err
	}
	conn, err := (&tls.Dialer{Config: c.tls}).DialContext(ctx, "tcp", c.router.Endpoint)
	if err != nil {
		return nil, nil, pollError(ctx, err, errConnect)
	}
	p := &pollConnection{conn: conn, budget: io.LimitedReader{R: conn}}
	p.session = session{conn: p, reader: bufio.NewReader(&p.budget), failed: &p.failed}
	stop, err := p.bound(ctx)
	if err != nil {
		_ = conn.Close()
		return nil, nil, pollError(ctx, err, errConnect)
	}
	if err := p.session.login(username, password); err != nil {
		stop()
		_ = conn.Close()
		return nil, nil, pollError(ctx, err, errLogin)
	}
	return p, stop, nil
}

func (c *Collector) openSession(ctx context.Context) (session, func(), error) {
	conn, stop, err := c.openConnection(ctx)
	if err != nil {
		return session{}, nil, err
	}
	return conn.session, func() {
		stop()
		_ = conn.conn.Close()
	}, nil
}

func pollError(ctx context.Context, cause, fallback error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var timeout net.Error
	if errors.As(cause, &timeout) && timeout.Timeout() {
		return context.DeadlineExceeded
	}
	return fallback
}
