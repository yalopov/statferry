# ADR 0022 — Standalone switch telemetry

Expose management IPv4 and hostname only when configured. Resolve a CRS309
by its eight factory SFP+ names on startup and require an explicit uplink
slot. Reject incomplete inventories. Keep the existing explicit port mode.

Share the measured snapshot between UniFi and the optional Prometheus
endpoint. Do not make RouterOS requests during scrapes. Publish only slot
numbers as labels. Losing freshness withdraws all readings. The listener
is unauthenticated and must be isolated behind operator access controls.
