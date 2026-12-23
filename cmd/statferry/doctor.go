package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/url"
	"time"

	"statferry/internal/config"
	"statferry/internal/routeros"
)

func runDoctor(ctx context.Context, path string, stdout io.Writer) int {
	settings, err := config.LoadDoctor(path)
	if err != nil {
		// Configuration errors are intentionally static in config.LoadDoctor.
		fmt.Fprintln(stdout, "FAIL Configuration:", err.Error())
		return 1
	}
	fmt.Fprintln(stdout, "PASS Configuration and local file/access checks (no state write probe)")
	if err := resolveSwitchPorts(ctx, &settings); err != nil {
		fmt.Fprintln(stdout, "FAIL Switch mapping:", err)
		return 1
	}
	failed := false
	collector, err := routeros.New(settings.RouterOS, settings.Polling)
	if err != nil {
		fmt.Fprintln(stdout, "FAIL RouterOS diagnostic initialization unavailable")
		failed = true
	} else {
		for _, check := range collector.Diagnose(ctx, settings) {
			fmt.Fprintf(stdout, "%s %s\n", check.Status, check.Message)
			failed = failed || check.Status == "FAIL"
		}
	}
	if https, ok := probeController(ctx, settings.UniFi.InformURL, min(settings.Polling.Timeout, 10*time.Second), nil); ok {
		if https {
			fmt.Fprintln(stdout, "PASS UniFi controller TCP and HTTPS certificate/hostname verification")
		} else {
			fmt.Fprintln(stdout, "PASS UniFi controller TCP reachability (HTTP endpoint, no TLS)")
		}
	} else {
		fmt.Fprintln(stdout, "FAIL UniFi controller TCP or HTTPS verification unavailable")
		failed = true
	}
	fmt.Fprintln(stdout, "INFO No inform request, adoption, identity write or RouterOS configuration change was attempted.")
	fmt.Fprintln(stdout, "INFO Successful reads confirm those operations only; account write permissions, optional untested APIs, actual state writability/locking, saved identity/layout and controller inform/adoption support are not proven.")
	if failed {
		fmt.Fprintln(stdout, "FAIL Required preflight checks did not pass.")
		return 1
	}
	fmt.Fprintln(stdout, "PASS Required preflight checks passed; review optional warnings before adoption.")
	return 0
}

// probeController only establishes TCP, and TLS when the configured endpoint
// is HTTPS. It never sends an HTTP request, follows a redirect, or trusts an
// invalid certificate. The runtime caller uses the system trust store.
func probeController(parent context.Context, endpoint string, timeout time.Duration, roots *x509.CertPool) (https, ok bool) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return false, false
	}
	https = parsed.Scheme == "https"
	port := parsed.Port()
	if port == "" {
		port = "80"
		if https {
			port = "443"
		}
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	address := net.JoinHostPort(parsed.Hostname(), port)
	var conn net.Conn
	if https {
		dialer := tls.Dialer{Config: &tls.Config{ServerName: parsed.Hostname(), RootCAs: roots, MinVersion: tls.VersionTLS12}}
		conn, err = dialer.DialContext(ctx, "tcp", address)
	} else {
		conn, err = (&net.Dialer{}).DialContext(ctx, "tcp", address)
	}
	if err != nil {
		return https, false
	}
	_ = conn.Close()
	return https, true
}
