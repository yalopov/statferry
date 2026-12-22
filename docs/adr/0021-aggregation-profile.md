# ADR 0021 — Standalone eight-port SFP+ profile

Status — Experimental

Use the [Aggregation port layout](https://techspecs.ui.com/unifi/switching/usw-aggregation)
and [USL8A catalogue identifier](https://tnware.github.io/unifi-controller-api/reference/devices/).
Persist the model with the switch identity. Refuse state from another
profile. Share measurement handling with Flex but omit PoE and combo ports.

Require an explicitly mapped uplink. Router-side MACs identify paths through
that link and must not be published as downstream clients. Never infer an
upstream peer or link state from configuration. No firmware is distributed.
The advertised version is synthetic. Verify adoption and rendering separately.

## Isolated test results

Tested on Linux arm64 with UniFi Network Application 10.6.109
(LinuxServer 10.6.109-ls159), MongoDB 8.0.40 and a synthetic RouterOS
API-SSL fixture. The bridge advertised USL8A with synthetic version
7.2.123.0. All components shared a loopback-only Docker network namespace.

1. Start an empty controller and a TLS fixture with the eight mappings
   in the [configuration example](../CONFIGURATION.md#eight-port-sfp-switch).
   Return a CRS309 board name, increment byte counters between polls and
   report 10 Gbps full duplex on slots 1 and 8. Leave slots 2–7 down.
2. Supply four dynamic downstream MACs on slot 8 and one upstream MAC
   on slot 1. Use an explicit untagged VLAN of 1.
3. Start with empty state, adopt the pending switch and wait for provisioning.
   Check the controller device and client records. Restart the bridge with
   the same state and wait for a fresh poll.

The controller reported one online USW Aggregation with eight SFP+ ports,
the expected speeds, changing counters and slot 1 marked as the uplink.
All four downstream clients appeared on slot 8. The upstream MAC did not
appear as a client. The switch reconnected with the same MAC without
another adoption. A separate mock controller observed withdrawal of a
fifth client and a transient empty client table before the first fresh
poll on restart.

No gateway peer, physical switch, Network 11 controller, UI rendering or
production deployment was tested in this lab.
