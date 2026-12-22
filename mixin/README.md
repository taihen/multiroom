# multiroom monitoring mixin

Opinionated Prometheus rules and a Grafana dashboard for the metrics exported by
[multiroom](../README.md). They encode the TR 101 290 / RTP semantics so every
probe in a fleet alerts identically, instead of each consumer re-deriving (and
getting wrong) what "unhealthy" means from the raw counters.

| File | Purpose |
|------|---------|
| `multiroom.rules.yml` | Recording + alerting rules |
| `multiroom.rules.test.yml` | `promtool` unit tests for the rules (run in CI) |
| `multiroom-dashboard.json` | Grafana dashboard, templated by probe (`instance`) and stream (`name`) |

## Install

**Rules.** Point Prometheus at the file:

```yaml
# prometheus.yml
rule_files:
  - /etc/prometheus/rules/multiroom.rules.yml
```

**Dashboard.** Import `multiroom-dashboard.json` in Grafana and pick the
Prometheus data source when prompted.

## Verify the rules

```bash
promtool check rules mixin/multiroom.rules.yml
promtool test rules mixin/multiroom.rules.test.yml
```

CI runs both on every PR, so the rules cannot silently drift from the exporter's
behaviour.

## Why these rules look the way they do

The exporter exposes raw primitives with semantics that are easy to alert on
incorrectly. The rules exist to get them right once:

- **Counters reset on reconfig.** Changing a stream's `group`/`port`/`source_ip`
  restarts that reader and resets its counters, and a process restart does the
  same. Every rate alert uses `rate()`/`increase()`, which tolerate resets. A
  naive `some_total > N` over a window that spans a reload would false-fire.

- **Dead vs flapping vs join-failure are three different things.**
  `MultiroomStreamDown` fires only when a stream is silent **and** not recovering
  (`stream_rejoins_total` flat). `MultiroomMembershipFlapping` watches rejoins
  climbing (switch-side IGMP membership lost and re-issued).
  `MultiroomJoinErrors` watches `stream_join_errors_total` (the dial/socket
  itself failing, such as SSM unsupported, interface down, or `rp_filter`). They
  page differently because the fix is different.

- **Impairment alerts are gated on `stream_up == 1`.** During a full outage the
  PAT/PMT last-seen timestamps simply go stale and continuity state is
  meaningless. Gating keeps "down" and "degraded" from firing together for the
  same root cause.

- **PSI staleness is derived, not a baked-in timeout.** The exporter publishes
  `ts_pat_last_seen_timestamp_seconds` / `ts_pmt_last_seen_timestamp_seconds`,
  and `MultiroomPSITimeout` alerts on `time() - <last_seen> > 2`. The threshold
  lives in the rule, so it is tunable per site without redeploying the binary.

- **Probe-induced loss is surfaced first.** `MultiroomKernelRxDrops` flags
  `kernel_rx_drops_total` (receive-buffer overflow on the probe, so raise
  `net.core.rmem_max`). Rule this out before treating continuity errors as a
  network fault.

- **Bitrate is derived from the counter.** The dashboard and the
  `multiroom:bitrate_bps:rate1m` recording rule compute bitrate as
  `rate(multiroom_received_bytes_total[1m]) * 8` over the scrape window. The
  exporter exposes the raw byte counter only (there is no in-process bitrate
  gauge), so the averaging window is the consumer's choice.

- **Framing failure is separate from continuity errors.**
  `undetected_datagrams_total` counts datagrams whose transport is neither UDP/TS
  nor RTP/TS, so nothing in them is parsed; `ts_sync_loss_total` counts TS
  alignment lost *within* a datagram that framed correctly.
  `MultiroomUndetectedFraming` alerts on the former while up, meaning the probe
  is receiving packets it cannot frame (wrong transport/payload type, or a
  non-TS stream on the group). That way it is caught directly instead of being
  inferred from a flat sync-loss counter.

- **Source faults are separated from path faults.** `ts_transport_errors_total`
  counts packets whose transport_error_indicator an upstream demod set (TR 101
  290 P1), which means a degraded feed at or upstream of the source, while
  `ts_continuity_errors_total` is loss on the local multicast path.
  `MultiroomTransportErrors` and `MultiroomContinuityErrors` therefore page with
  different root causes. `ts_null_packets_total` (stuffing) and
  `ts_discontinuities_total` (signalled splice/restart) are exposed for the
  dashboard but not alerted on: a rising null ratio is a quality signal, and
  discontinuities are often legitimate.

- **Component liveness catches black/silent screen.** PAT/PMT freshness proves
  the program *tables* keep arriving; it does not prove the video/audio PIDs they
  advertise are still flowing. `ts_component_oldest_last_seen_timestamp_seconds`
  tracks the oldest advertised elementary stream, so `MultiroomComponentLoss`
  fires when a PID goes silent while the tables stay fresh. That is the
  black/silent fault the PSI metrics alone miss. `ts_components_tracked` flags
  a PID leaving the PMT. It is `critical` (viewer-visible) where
  `MultiroomPSITimeout` is `warning`.

- **Arrival jitter covers every transport.** `rtp_jitter_seconds` needs RTP media
  timestamps, so plain UDP streams have no media-clock jitter.
  `arrival_jitter_seconds` is derived from kernel receive timestamps and so
  exists for UDP and RTP alike; `MultiroomArrivalJitterHigh` gives UDP channels a
  timing alert they otherwise could not have.

- **PCR timing is the precise stutter predictor.** `pcr_jitter_seconds` (TR 101
  290 P2) measures drift between the encoder's 27 MHz clock and kernel arrival,
  removing the legitimate media-pacing component arrival jitter still contains,
  so its threshold (`MultiroomPCRJitterHigh`, 10ms) is much tighter.
  `pcr_errors_total` counts PCR_repetition violations (gaps over 100 ms). Both are
  0 when the stream carries no PCR, so neither false-fires on a PCR-less stream.

- **RTP series are RTP-only.** `rtp_*` metrics exist only when the stream is RTP,
  and the rules compare the series directly, which naturally selects only RTP
  streams (UDP streams have no such series to match).

- **`ts_scrambled` is "ever observed", not "currently".** It latches to 1 for the
  process lifetime, so it is shown as a state panel and is **not** alerted on.

## Tuning

Thresholds are deliberately conservative defaults. Adjust per deployment:

| Alert | Default | Knob |
|-------|---------|------|
| `MultiroomContinuityErrors` | `> 1` err/s for 5m | path quality tolerance |
| `MultiroomTransportErrors` | `> 1` err/s for 5m | upstream-feed error tolerance |
| `MultiroomArrivalJitterHigh` | `> 0.05` s for 5m | delivery burstiness headroom |
| `MultiroomComponentLoss` | `> 2` s component age for 5m | per-PID silence tolerance |
| `MultiroomPCRJitterHigh` | `> 0.01` s for 5m | encoder-clock stability headroom |
| `MultiroomUndetectedFraming` | `> 0` /s for 5m | any unrecognized framing is a fault |
| `MultiroomMembershipFlapping` | `>= 3` rejoins / 15m | flap sensitivity |
| `MultiroomRTPJitterHigh` | `> 0.05` s for 5m | STB buffer headroom |
| `MultiroomStreamDown` | `for: 2m` | outage debounce |
