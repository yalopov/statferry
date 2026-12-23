// Package unifi sends synthetic device inform packets to their bound
// controller and applies the supported session transitions locally.
package unifi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"time"

	wire "github.com/jamesbraid/unifi-emu/inform"

	"statferry/internal/config"
	"statferry/internal/identity"
	"statferry/internal/telemetry"
)

var (
	errEncode    = errors.New("could not encode inform request")
	errTransport = errors.New("could not contact inform endpoint")
	errHTTP      = errors.New("inform endpoint returned an unexpected HTTP status")
	errSave      = errors.New("could not persist inform session")
)

type Client struct {
	state                  *identity.Store
	http                   *http.Client
	ports                  []config.Port
	virtualWANPort         config.Port
	virtualWANLAN          config.Port
	wanReassignmentOffered bool
	reserveUplink          bool
	switchSettings         config.Companion
	lanPorts               []config.LANPort
	wiredClients           bool
	logicalPeer            func(identity.Record) string
	started                time.Time
	snapshot               func(time.Time) telemetry.Snapshot
	portSpeedTrace         *portSpeedTrace
}

func New(state *identity.Store, ports []config.Port) *Client {
	return NewWithTelemetry(state, ports, nil)
}

// NewWithTelemetry takes a snapshot source for adopted informs. Passing nil
// selects the synthetic pilot. An unavailable snapshot from a configured source
// leaves measurements absent.
func NewWithTelemetry(state *identity.Store, ports []config.Port, snapshot func(time.Time) telemetry.Snapshot) *Client {
	client := newClient(state, snapshot)
	client.ports = slices.Clone(ports)
	return client
}

// NewCompanion shares the telemetry source while keeping a separate session.
func NewCompanion(state *identity.Store, settings config.Companion, snapshot func(time.Time) telemetry.Snapshot) *Client {
	client := newClient(state, snapshot)
	client.switchSettings = settings
	client.lanPorts = slices.Clone(settings.Ports)
	client.wiredClients = settings.WiredClients != nil
	return client
}

// ConfigureLogicalUplink binds reciprocal hints to the configured pair of
// adopted states. Call before either client runs.
func ConfigureLogicalUplink(gateway, companion *Client, link config.LogicalUplink) {
	gateway.logicalPeer = func(record identity.Record) string {
		return logicalPeerMAC(record, companion.state.Current(), link.GatewayMAC, link.CompanionMAC)
	}
	companion.logicalPeer = func(record identity.Record) string {
		return logicalPeerMAC(record, gateway.state.Current(), link.CompanionMAC, link.GatewayMAC)
	}
}

func logicalPeerMAC(local, peer identity.Record, localMAC, peerMAC string) string {
	if local.Session.Adopted && peer.Session.Adopted && local.MAC == localMAC &&
		peer.MAC == peerMAC && local.MAC != peer.MAC && local.InformURL == peer.InformURL {
		return peer.MAC
	}
	return ""
}

func newClient(state *identity.Store, snapshot func(time.Time) telemetry.Snapshot) *Client {
	return &Client{
		state: state, started: time.Now(), snapshot: snapshot,
		http: &http.Client{
			Timeout: 5 * time.Second,
			Transport: &http.Transport{
				MaxResponseHeaderBytes: 32 << 10,
				DisableCompression:     true,
				IdleConnTimeout:        30 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Run waits informInterval between successful exchanges until cancellation or
// a local persistence failure. It backs off repeated controller failures without logging replies,
// URLs, keys, or device identity.
func (c *Client) Run(ctx context.Context, logger *slog.Logger, informInterval time.Duration) error {
	defer c.http.CloseIdleConnections()
	interval := informInterval
	failed := false
	for ctx.Err() == nil {
		err := c.exchange(ctx, time.Now())
		if errors.Is(err, errSave) || errors.Is(err, errEncode) {
			return err
		}
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			if !failed {
				logger.Warn("inform exchange failed", "reason", err.Error())
			}
			interval = min(2*interval, time.Minute)
		} else {
			if failed {
				logger.Info("inform exchange resumed")
			}
			interval = informInterval
		}
		failed = err != nil
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return nil
}

func (c *Client) exchange(ctx context.Context, now time.Time) error {
	record := c.state.Current()
	key := wire.DefaultKey
	if record.Session.Adopted {
		key = record.Session.Key
	}
	mac, err := net.ParseMAC(record.MAC)
	if err != nil || len(mac) != 6 {
		return errEncode
	}
	snapshot := c.snapshot
	var measured telemetry.Snapshot
	trace := record.Session.Adopted && snapshot != nil && c.portSpeedTrace.active(now)
	if trace || c.virtualWANPort.Slot != 0 && record.Session.Adopted {
		measured = snapshot(now)
		snapshot = func(time.Time) telemetry.Snapshot { return measured }
	}
	var peerMAC string
	if c.logicalPeer != nil {
		peerMAC = c.logicalPeer(record)
	}
	var payload []byte
	canReassign := c.canReassignWAN(record, measured)
	wanSlot := c.virtualWANPort.Slot
	storedSlot := record.Session.VirtualWANSlot
	if record.IsSwitch() {
		payload, err = buildSwitchPayload(record, key, c.lanPorts, c.wiredClients, c.started, now, snapshot, peerMAC, c.switchSettings)
	} else {
		ports := c.ports
		virtualWAN := wanSlot != 0 && (canReassign || storedSlot != 0)
		if virtualWAN {
			if storedSlot != 0 {
				wanSlot = storedSlot
			}
			ports = c.virtualWANLayout(wanSlot)
		}
		payload, err = buildGatewayPayload(record, key, ports, c.started, now, snapshot, peerMAC, virtualWAN, canReassign)
	}
	if err != nil {
		return errEncode
	}
	request := wire.Packet{MAC: [6]byte(mac), Payload: payload}
	var encoded []byte
	useGCM := record.Session.Mode == identity.GCM
	if useGCM {
		encoded, err = request.EncodeGCM(key)
	} else {
		encoded, err = request.Encode(key)
	}
	if err != nil {
		return errEncode
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, record.InformURL, bytes.NewReader(encoded))
	if err != nil {
		return errTransport
	}
	req.Header.Set("Content-Type", "application/x-binary")
	if trace {
		c.tracePortSpeeds(now, measured, payload, record.IsSwitch())
	}
	c.wanReassignmentOffered = c.wanReassignmentOffered || canReassign
	resp, err := c.http.Do(req)
	if err != nil {
		return errTransport
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotFound, http.StatusNoContent:
		return nil
	case http.StatusOK:
	default:
		return errHTTP
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFrameBytes+1))
	if err != nil || len(body) > maxFrameBytes {
		return errFrame
	}
	if len(body) == 0 {
		return nil
	}
	decoded, err := decodeResponse(body, request.MAC, key, useGCM)
	if err != nil {
		return err
	}
	var validSlot func(int) bool
	// A controller that has seen the capability may still send an assignment
	// after a missed poll. Keep validating its responses during that gap.
	if wanSlot != 0 && (c.wanReassignmentOffered || storedSlot != 0) {
		validSlot = func(slot int) bool {
			return slot == wanSlot || canReassign && c.validVirtualWANSlot(slot)
		}
	}
	next, err := nextSessionWithWAN(record, decoded, wanSlot, validSlot)
	if err != nil || next == record.Session {
		return err
	}
	if err := c.state.SaveSession(next); err != nil {
		return errSave
	}
	return nil
}
