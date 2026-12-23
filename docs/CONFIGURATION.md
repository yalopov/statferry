# Optional configuration

Start with the [gateway quick start](../README.md#quick-start). Enable or
validate one optional feature at a time in the test site.

## Automatic RB5009 mapping

On an identified RB5009 UG/UPr, a measured configuration can omit the
top-level `ports` list. At startup StatFerry reads the active IPv4 main
routing table, interface inventory and bridge membership using API-SSL.
There must be exactly one active default route with an unambiguous
Ethernet underlay, and one eligible LAN bridge with a factory Ethernet
LAN member. Custom interface names are supported. ECMP, multiple eligible
bridges, unavailable evidence, a bridged WAN underlay, mixed logical/physical
bridge membership, and other boards
require explicit mappings. A uniquely resolved VLAN or PPPoE parent chain
can identify the WAN accounting interface without counting its physical
underlay again; this does not fabricate physical optical readings for
logical WAN interfaces.

For a fresh test identity using RC3 or newer compatible source, this is the
complete minimal gateway + Flex configuration. Replace
the documentation addresses and supply the same CA, credential files and
writable state volumes as in the [Compose guide](COMPOSE.md#1-prepare-local-files).
There is deliberately no top-level `ports` or `companion.ports` list.

```yaml
routeros:
  endpoint: 192.0.2.20:8729
  ca_file: /run/config/router-ca.pem
  username_file: /run/secrets/routeros_user
  password_file: /run/secrets/routeros_password
unifi:
  inform_url: http://192.0.2.10:8080/inform
  state_dir: /var/lib/statferry
companion:
  state_dir: /var/lib/statferry-lan
```

For gateway-only mode, remove the `companion` block and use the gateway
volume. The automatic layout uses the active route interface for WAN
and the LAN bridge for the single aggregate LAN source.

The companion maps eligible physical LAN ports to their factory-numbered
slots and the gateway does not account for the LAN bridge a second time.
Optional wired-client reporting remains opt-in. For example:

```yaml
companion:
  state_dir: /var/lib/statferry-lan
  wired_clients:
    untagged_vlan: 1
```

Omit `wired_clients.bridge` to use the discovered bridge, or specify a known
eligible bridge when more than one is present. An untagged VLAN fallback
remains an explicit choice, not a guessed VLAN. The existing
`companion.ports` overrides remain supported for uniquely resolved physical LAN
ports, but may not claim a WAN underlay or duplicate another physical source. Any nonempty top-level `ports` list selects the original explicit
mapping semantics; SNMP/IPFIX and synthetic mode require explicit mappings.

Discovery happens before informs start; the offline `-check` still only
validates configuration and local mounts. The startup WAN and bridge
are held in memory during the run. If current evidence is missing or no
longer agrees, port observations are withdrawn (including client/SLA
measurements); they resume only when the same mapping is confirmed.
After an intentional topology change, restart to discover the new mapping,
or use explicit ports. StatFerry never modifies RouterOS.

Fresh auto adoption uses the conventional virtual WAN slot 5. The state
volume retains proof of that virtual layout only, not RouterOS names or
observations. An existing controller-confirmed WAN slot takes precedence;
an older adopted identity that has neither proof nor a saved WAN slot must
retain its explicit configuration. Explicit/manual mode invalidates the
automatic default-layout proof. If rolling back to a version that predates
automatic mapping, restore the corresponding protected state backup and
explicit configuration. The existing identity record schema is unchanged.

See [ADR 0019](adr/0019-discover-rb5009-wan-lan.md).
Run [read-only preflight](DOCTOR.md) to check current mapping evidence,
before starting on the restricted lab network.

## Explicit port mapping

A nonempty `ports` list retains explicit mapping behavior. Use it for
other boards, ambiguous or unsupported automatic topology, and existing
adopted identities that lack virtual-layout evidence. This is also the
configuration path required when rolling back to RC2.

For a gateway-only installation, merge these entries into the top level of
the configuration above and remove the companion block. Replace both
counter sources with your actual, non-overlapping RouterOS interfaces:

```yaml
ports:
  - {slot: 5, role: wan, counter_source: wan-test}
  - {slot: 1, role: lan, counter_source: lan-test}
```

For RB5009 with a Flex companion, keep just the explicit gateway WAN entry
and use the [optional Flex configuration](#optional-flex-companion). On
other boards, explicitly configure the companion port mappings. Do not
invent port telemetry or duplicate counters.

## WAN telemetry

With one mapped WAN in measured mode, StatFerry automatically discovers
enabled RouterOS ICMP Netwatch probes. It uses the unique active longest-prefix
IPv4 route in the main table to check that each target uses the mapped WAN.
Blank and ordinary comments work. Existing `wan_monitor.comment` and
`wan_monitor.target` values remain accepted in YAML and have no effect on
discovery. There is no primary probe.

Each target uses its own Netwatch interval and counters. StatFerry reports
RTT after a fresh completion with replies and availability after at least three
observed completion intervals. Startup, host changes, counter resets and gaps
in sampling require fresh evidence. A changed target warms up independently.
Routes through other interfaces, duplicate targets and probes without usable
measurements are excluded. Scoped hosts and routing outside the IPv4 main table
are outside this measurement path.

Per-target availability is sent in the detailed monitor list. The alerting
list carries measured passing targets, or measured failures once every eligible
target has a fresh failure. This keeps a mixed result from being treated as a
WAN-wide failure. The WAN uptime field reflects the observed span with fresh
passing probes. During startup, StatFerry waits for enough reachability evidence
because UniFi labels an SLA object without uptime as down. Interface link state
comes from RouterOS interface telemetry.

StatFerry automatically reports the active SFP WAN's media, negotiated
speed and duplex, plus the available optical receive and transmit power
(dBm), module temperature (°C), and vendor. The existing WAN counter source
must match the single active IPv4 default route in the RouterOS main table,
and the Ethernet inventory and monitor must confirm the physical link.
Missing optical readings are omitted from the inform for that poll.

`report_wan_media: true` also enables physical reporting for copper WANs
and omits unconfirmed link properties from the WAN port row. WAN counters
are collected independently. `routeros.port_speed` controls optional
negotiated speed and duplex reporting for other mapped ports.

When StatFerry confirms a single active SFP WAN, an adopted Gateway Fiber
on Network 11 can offer the SFP WAN port in Internet Settings, provided the
virtual port layout supports it. Select the port for WAN1 in Network to
change the assignment. StatFerry saves the virtual slot and controller
configuration version together and continues to read the same RouterOS
interface. The saved assignment survives restarts and missed polls. A LAN
slot or the reserved Flex uplink cannot be assigned to WAN.
The legacy `unifi.virtual_wan_reassignment` YAML key is accepted for
compatibility and its value has no effect.

Set `report_wan_lease: true` at the top level to include the currently bound
IPv4 DHCP lease for a single mapped WAN in adopted gateway informs. The
controller receives the assigned address, which may be private or shared
address space. StatFerry makes no public egress lookup.

StatFerry can report the network operator for the first two mapped WAN ports
from a bundled IPv4-to-ASN snapshot. Automatic lookup requires one active
default route in RouterOS's main table and one public DHCP address on the
route's mapped, up interface. Private, CGNAT, special-purpose, ambiguous and
unknown addresses leave the automatic name unset. Lookup stays local and
works with `report_wan_lease` disabled.

Set `isp_name` on a mapped WAN port to give UniFi a manual name or a
subscriber-facing brand. This value takes precedence over the technical AS
description from the snapshot. The inform carries the name through the
existing `geo_info.<WAN group>.isp_name` field. With automatic lookup, the
inform also carries the current numeric `geo_info.<WAN group>.asn`. A manual
name remains name-only; no origin AS is guessed from a brand. UniFi Network
uses the numeric ASN for its logo lookup and may fall back to the provider
name or a generic icon. Logo availability depends on the controller and its
catalog.
See the [snapshot and inform details](adr/0013-resolve-wan-operator-offline.md).

## Optional Flex companion

The optional Flex 2.5G 8 PoE companion represents Ethernet LAN ports alongside
the UXG-Fiber. With an explicit gateway mapping, keep the
gateway's WAN mapping and use a separate companion state volume. On an
identified RB5009, start without any explicit LAN slots:

```yaml
ports:
  - {slot: 5, role: wan, counter_source: wan-test}
companion:
  state_dir: /var/lib/statferry-lan
```

Slot 5 is the example gateway's virtual WAN slot, not the router's physical
port number. Use your existing WAN mapping for an adopted gateway.

StatFerry maps router factory names ether1–ether8 to Flex slots 1–8 even
when RouterOS interfaces were renamed. It requires bridge membership and
one resolvable active IPv4 default route in the main table. When
wired_clients.bridge is set, automatic mapping is restricted to that bridge.
WAN interfaces and ambiguous or unresolved sources are excluded.

Use companion.ports only to override a slot or map ports on another board.
For example, this fragment reserves slot 2 for one explicit RouterOS
counter source. Merge it under the existing companion block:

```yaml
  ports:
    - {slot: 2, counter_source: lan-test}
```

Two slots that resolve to the same physical port are not published twice.
Use -inspect-ports to find current and factory interface names. See
[ADR 0012](adr/0012-map-rb5009-companion-lan-ports.md) for precedence.

Mapped gateway and Flex ports report the cumulative receive/transmit packet,
error, and drop counters returned by the current RouterOS interface poll.
Missing or invalid counters are omitted individually; a reported zero is valid.
These counters describe the selected `counter_source`. A logical WAN source
(for example, a VLAN or PPPoE interface) does not measure its underlying
physical jack. Hardware-offloaded traffic may not appear in these interface
counters. StatFerry does not add Ethernet CRC/FCS errors or queue-specific
drops to those totals and does not publish counters for the optional logical
gateway-to-Flex link.

The detailed RouterOS LLDP table supplies optional neighbor observations
for uniquely mapped, up physical LAN ports without extra configuration.
The bridge uses the current poll only; an unsupported or rejected query
does not affect normal measurements. Tagged frames not exposed by RouterOS
cannot be inferred from client or forwarding tables. The advertised remote
port identifier is passed through when safe, not converted into a port
number. Unknown chassis may not appear as native topology links in UniFi.
See [ADR 0015](adr/0015-report-observed-lldp.md).

StatFerry also reads the current [bridge-port STP state](https://manual.mikrotik.com/docs/cli-reference/interface/bridge/port/monitor/)
of uniquely mapped, active physical LAN ports on STP, RSTP or MSTP bridges.
For MSTP this is the common-tree observation, not per-VLAN or per-instance
state. Network 11.1 can flag a confirmed discarding port in Port Manager
without exposing STP controls. The STP settings and column are not enabled
by StatFerry. Unknown, inactive, unmapped, routed and logical ports receive
no STP state. Unsupported or rejected monitor reads leave regular telemetry
available. No extra configuration or history is needed. See
[ADR 0016](adr/0016-report-observed-stp.md).

For the RB5009 Flex companion, a fresh RouterOS Loop Protect shutdown can
appear as a **Network Loop Detected** event in UniFi System Log. The evidence
must belong to one physical bridged LAN slot, not WAN, a routed port, or the
logical uplink. StatFerry neither enables Loop Protect nor offers to recover
the port. It does not derive a health score from cumulative counters. See
[ADR 0018](adr/0018-report-observed-loop-protection.md).

With the rb5009upr-48v profile, a confirmed active-input PoE-Out budget can
be reported in watts. If the active power input or its limit is ambiguous,
the budget is omitted.

The adopted Flex can show the physical router's temperature when
RouterOS
exports it through the read-only [system health
menu](https://manual.mikrotik.com/docs/cli-reference/system/health/).
A single Celsius board sensor is preferred; if there is no board sensor row,
the CPU temperature is used. Missing, invalid, ambiguous, and stale readings
are not displayed. The value is not an SFP reading, and isn't duplicated on
the virtual gateway. No configuration change is required.

The pinned public image in the [quick start](../README.md#3-validate-start-and-adopt)
already includes the Flex companion. Create a dedicated Docker volume with
`docker volume create statferry-lan-state`, and add the following mount to
both the validation and service run commands while retaining the existing
gateway volume and inform URL.

```sh
--mount type=volume,src=statferry-lan-state,dst=/var/lib/statferry-lan
```

Once the gateway is back Online, adopt the pending Flex 2.5G 8 PoE in the same
test site. When replacing a Lite 8 PoE, use a separate Flex companion volume
and keep the gateway volume and existing WAN mapping. Retain the Lite volume
and its configuration for rollback. The optional logical uplink uses gateway
position 6 and the SFP+ side of the Flex combo uplink. The configured link
describes topology and does not report measured uplink speed.

The logical gateway-to-Flex link is not a measured physical uplink.
Validate Flex adoption, port display and real hardware behavior separately
for your controller build. See the [test plan](TESTING.md).

## Optional wired-client publication

To send learned wired-client MAC addresses and VLAN IDs to the test site,
add the following optional section under `companion` in measured mode.

```yaml
  wired_clients:
    bridge: bridge-test
    untagged_vlan: 1
```

For explicit gateway maps, use the name of the bridge that owns the
mapped physical LAN ports. In automatic mapping mode only, omit the
`bridge` field to use the discovered eligible bridge. Set
`untagged_vlan` only when entries without a VLAN ID belong to that VLAN in
the test site. Without a fallback, StatFerry skips such entries. A learned
forwarding path can pass through another switch. RouterOS applies its own
aging to these entries before StatFerry can observe their removal. Once
StatFerry clears an entry, UniFi can keep its own client record. Client
and connection display depend on the controller build.
For a client already present in the forwarding table, StatFerry can include
an IPv4 address from matching, unambiguous RouterOS DHCP or ARP evidence.
For a mapped routed LAN port, StatFerry publishes a client only when the
current poll has a reachable neighbor on the directly connected subnet.
A permanent ARP entry or a DHCP lease alone does not prove that a client is
active. StatFerry does not keep a history of these observations. See
[ADR 0007](adr/0007-publish-wired-clients-from-bridge-hosts.md).

## Experimental standalone switch

For a switch-only lab, retain the quick start RouterOS and polling blocks.
Replace the UniFi and top-level ports blocks with the following example.
Use a fresh, private writable directory for the single switch identity.

```yaml
unifi:
  inform_url: http://192.0.2.10:8080/inform
companion:
  standalone: true
  state_dir: /var/lib/statferry-lan
  ports:
    - {slot: 8, counter_source: sfp-sfpplus8}
  wired_clients:
    bridge: lab-bridge
    untagged_vlan: 1
```

Use current RouterOS interface names. The optional wired_clients block
requires the actual bridge and a verified VLAN for untagged clients.
Leave the physical upstream interface out of the LAN mappings so that
clients behind the gateway are not attributed to a downstream port.
This mode retains the Flex profile and its port labels. It does not model
an eight-port SFP+ switch or establish a physical uplink in UniFi.

Omit unifi.state_dir, gateway ports, logical_uplink, WAN settings, IPFIX
and SNMP comparison. Run -check, then optionally -init-companion to create
only the switch identity offline. Start without flags other than -config
for measured operation. Verify on an isolated test site that only the
switch appears, adopt it, restart with the same volume and check that
the same switch reconnects. Live controller compatibility is unverified.
Keep the volume separate from any paired installation.

### Eight-port SFP+ switch

For a standalone switch with eight SFP+ positions, replace the companion
block above with this example. Enable routeros.port_speed for measured
link speeds. Supply current RouterOS interface names and select exactly
one port with uplink set to true. The remaining ports are optional.

```yaml
companion:
  standalone: true
  profile: usw-aggregation
  state_dir: /var/lib/statferry-lan
  ports:
    - {slot: 1, counter_source: sfp-sfpplus1, uplink: true}
    - {slot: 2, counter_source: sfp-sfpplus2}
    - {slot: 3, counter_source: sfp-sfpplus3}
    - {slot: 4, counter_source: sfp-sfpplus4}
    - {slot: 5, counter_source: sfp-sfpplus5}
    - {slot: 6, counter_source: sfp-sfpplus6}
    - {slot: 7, counter_source: sfp-sfpplus7}
    - {slot: 8, counter_source: sfp-sfpplus8}
  wired_clients:
    bridge: lab-bridge
    untagged_vlan: 1
```

The uplink keeps its traffic counters and link measurements. Its client
table stays empty to avoid reporting upstream devices as local clients.
A port flag alone does not establish a topology peer. Use a new state
volume when switching profiles. Keep the old volume to restore the
previous identity. The management Ethernet port is outside this profile.
See the [isolated test results](adr/0021-aggregation-profile.md).

### Standalone telemetry options

For the Aggregation profile, replace the explicit ports list with
`crs309_uplink: 1` to discover the eight factory SFP+ names at startup.
Set the number to the physical uplink slot. Restart after renaming ports.
Enable `routeros.port_speed` for link speed and available optical sensors.
The following fields are optional within the standalone companion block.

```yaml
  hostname: lab-switch
  management_ip: 192.0.2.45
  metrics_listen: 127.0.0.1:9090
```

The IP and hostname are advertised metadata. They do not change RouterOS.
The HTTP /metrics endpoint has no authentication. Restrict access to your
scraper. statferry_fresh reports sample freshness, and remaining measurements
are omitted when stale. A learned MAC count describes forwarding entries,
including clients behind other switches.
