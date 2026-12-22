# Report observed wired LLDP neighbors

## Decision

Use the current read-only RouterOS detailed LLDP table for mapped physical
LAN ports. Do not infer a neighbor from bridge forwarding, ARP, DHCP, or
the aggregated neighbor table. Keep the existing logical gateway-to-Flex
hint separate and reserved.

Publish only on an up physical ingress that uniquely resolves to the
configured or automatically mapped port. A multi-interface record must
contain exactly one physical ingress and only independently confirmed
bridge membership for its other entries. Ambiguous comma-delimited names,
conflicting port records, shared chassis across ports, and emulator
identities are excluded.

Accept an advertised MAC chassis identifier as topology evidence, not
authentication. Accept a locally assigned chassis identifier only when it
is a valid unicast EUI-48 and the observed source MAC matches the
advertised MAC-typed Port ID. The chassis and port addresses may differ
on gateways with per-port addresses. Preserve safe advertised Port IDs as
opaque strings; a description is never used to infer a port number.

Use only the current successful table. A positive advertised TTL caps
local retention in addition to snapshot freshness, but does not indicate
the neighbor's remaining lifetime. Empty, missing, or failed observations
withdraw real LLDP rows without resetting independent telemetry. Neither
neighbor history nor an extra configuration flag is added.

## Limits

No discovery or VLAN settings are changed. Frames that RouterOS does not
include in its detailed table, including tagged LLDP on paths where its
discovery process does not expose those frames, are not reported. Existing
wired client/FDB reporting remains independent. The controller can keep a
raw LLDP observation without drawing a topology edge for an unknown
chassis; the bridge does not manufacture a managed device or link.
