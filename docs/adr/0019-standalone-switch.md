# ADR 0019 — Run the switch session independently

Status — Proposed for isolated lab testing.

Sites with a gateway need a way to evaluate switch telemetry without a
second gateway inform. Make companion.standalone opt-in. Use the existing
Flex identity store as the sole state owner and run its inform loop in
the foreground. Require explicit mappings and reject gateway configuration
to catch accidental reuse of a paired deployment. Preserve paired defaults.

This decision adds no hardware profile, physical uplink inference or
RouterOS writes. Verify fresh adoption, reconnect and absence of gateway
records on an isolated controller before claiming support.
