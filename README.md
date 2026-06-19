# multiroom

A Prometheus exporter that monitors IPTV multicast streams at the MPEG-TS
transport level. Built to run unprivileged on a Raspberry Pi 4 plugged into the
customer multicast port where a set-top box would normally sit — a portable
field probe that tells you whether the customer drop is delivering healthy
streams.

It joins each configured multicast group (Source-Specific or any-source),
parses the MPEG-TS / RTP headers without decoding video, and exports
[ETSI TR 101 290](https://www.etsi.org/standards) Priority-1 style health
signals.

## What it measures

- **Liveness** — is the stream flowing? (`stream_up`, last-packet time, byte counter)
- **Transport integrity** — TS sync loss, continuity-counter errors, scrambling
- **Program structure** — PAT / PMT freshness (last-seen timestamps)
- **Packet loss (RTP)** — loss, reorder, and RFC 3550 interarrival jitter
- **Self-diagnostics** — kernel receive-buffer drops, multicast join failures

It does **not** decode video/audio (no black-frame / freeze detection). That is
deliberate: header parsing is cheap enough to run several streams on a Pi 4
without thermal throttling, while decode is not.

## Metrics

All series carry the labels `name` (the configured stream id) and `channel`
(the human label from `channel_label`).

| Metric | Type | Meaning |
|--------|------|---------|
| `multiroom_stream_up` | gauge | 1 if a datagram arrived within `stale_timeout`, else 0 |
| `multiroom_last_packet_timestamp_seconds` | gauge | Unix time of the last datagram |
| `multiroom_received_bytes_total` | counter | Bytes received |
| `multiroom_received_datagrams_total` | counter | UDP datagrams received |
| `multiroom_transport_info{type}` | gauge | Always 1; `type` is `udp` or `rtp` |
| `multiroom_ts_packets_total` | counter | 188-byte TS packets parsed |
| `multiroom_ts_sync_loss_total` | counter | TS sync-byte alignment losses |
| `multiroom_ts_continuity_errors_total` | counter | Continuity-counter errors (aggregated over all PIDs) |
| `multiroom_ts_pat_last_seen_timestamp_seconds` | gauge | Unix time a CRC-valid PAT was last seen; alert on `time() - this` (TR 101 290) |
| `multiroom_ts_pmt_last_seen_timestamp_seconds` | gauge | Unix time the oldest tracked PMT was last seen; alert on `time() - this` (TR 101 290) |
| `multiroom_ts_crc_errors_total` | counter | PSI section CRC_32 failures (TR 101 290) |
| `multiroom_ts_scrambled` | gauge | 1 if scrambled TS packets were observed |
| `multiroom_rtp_packets_lost_total` | counter | RTP sequence gaps (RTP streams only) |
| `multiroom_rtp_reorder_total` | counter | RTP packets out of order (RTP streams only) |
| `multiroom_rtp_jitter_seconds` | gauge | RFC 3550 interarrival jitter (RTP streams only) |
| `multiroom_kernel_rx_drops_total` | counter | Kernel UDP receive-buffer drops (see limitations) |
| `multiroom_stream_join_errors_total` | counter | Multicast join failures (e.g. SSM not supported) |
| `multiroom_stream_rejoins_total` | counter | Forced re-joins after `rejoin_after` of silence (membership recovery) |
| `multiroom_config_streams` | gauge | Number of streams currently configured |
| `multiroom_build_info{version}` | gauge | Always 1; carries the build version |

Standard `go_*` and `process_*` runtime metrics are also exported.

Rates and timeouts are derived in PromQL, not the exporter: bitrate is
`rate(multiroom_received_bytes_total[1m]) * 8` and PAT/PMT staleness is
`time() - multiroom_ts_pat_last_seen_timestamp_seconds`. This keeps the
threshold in your alert rules (tunable per site) rather than compiled into the
binary, and avoids a fixed-cadence in-process sampler. The shipped
[mixin](mixin/) encodes both.

## Configuration

YAML, hot-reloaded on change (and on `SIGHUP`). Example:

```yaml
listen: ":9886"
interface: eth0          # NIC plugged into the customer multicast port
stale_timeout: 5s        # no datagram within this window => stream_up=0
rejoin_after: 30s        # silence this long => tear down socket and re-issue the IGMP join

streams:
  - name: bbc_one_hd
    group: 239.100.0.1
    port: 5000
    source_ip: 10.20.30.40   # SSM source; omit for any-source (ASM) join
    channel_label: "BBC One HD"
  - name: itv_hd
    group: 239.100.0.2
    port: 5000
    channel_label: "ITV HD"
```

`source_ip` is important: telco IPTV is almost always Source-Specific Multicast
(IGMPv3). With a `source_ip` set, multiroom issues an `(S,G)` join; without it,
it falls back to an any-source `(*,G)` join, which many carrier networks will
not forward.

## Install (Raspberry Pi OS, 64-bit / arm64)

```bash
sudo apt install ./multiroom_<version>_linux_arm64.deb
sudoedit /etc/multiroom/config.yaml          # copy from config.example.yaml
sudo systemctl enable --now multiroom
```

The package ships a hardened systemd unit, a dedicated unprivileged `multiroom`
user, and `/etc/sysctl.d/99-multiroom.conf`. **Edit that sysctl file** to set
`net.ipv4.conf.<iface>.rp_filter = 2` for your actual capture interface, then
`sudo sysctl --system`. Without loose reverse-path filtering, SSM source traffic
can be silently dropped; without the raised `net.core.rmem_max`, the kernel
drops datagrams under load and they look like network packet loss.

## Local test stream (validation without a live feed)

Generate a multicast stream from a sample `.ts` file so you can confirm the
exporter on the bench:

```bash
# raw UDP/TS with ffmpeg
ffmpeg -re -i sample.ts -c copy -f mpegts udp://239.100.0.1:5000?pkt_size=1316

# or with tsduck (clean PAT/PMT, also supports RTP output)
tsp -I file sample.ts --infinite -O ip 239.100.0.1:5000
```

Point a config entry at `239.100.0.1:5000` on the right interface, then:

```bash
curl -s localhost:9886/metrics | grep multiroom_
```

You should see `multiroom_stream_up 1`, `multiroom_ts_packets_total` and
`multiroom_received_bytes_total` rising, a recent
`multiroom_ts_pat_last_seen_timestamp_seconds`, and
`multiroom_ts_continuity_errors_total 0` on a clean local stream.

## Scraping

multiroom exposes a plain `/metrics` endpoint plus `/-/healthy` and `/-/ready`.
Scrape it directly with Prometheus where the Pi is reachable (mgmt network /
VPN). If a probe sits behind customer NAT, run a Prometheus Agent or Grafana
Alloy alongside it to `remote_write` outbound — the exporter itself stays a
dumb pull target either way.

## Alerting & dashboard

The exporter ships raw TR 101 290 / RTP primitives; turning them into pages and
graphs is the consumer's job, and the metric semantics are subtle (counters
reset on reconfig, PAT/PMT staleness is derived from last-seen timestamps, dead
vs flapping membership are different signals). [`mixin/`](mixin/) ships an
opinionated, `promtool`-tested rule set and a Grafana dashboard that encode all
of this, so a fleet alerts identically instead of each site re-deriving it. See
[`mixin/README.md`](mixin/README.md).

## Building from source

```bash
GOOS=linux GOARCH=arm64 go build -o multiroom ./cmd/multiroom
```

CI (GitHub Actions) runs `go test -race`, an arm64 cross-compile, and
golangci-lint on every PR; tagged releases build the `.deb` via goreleaser.

## Limitations

- **Raw UDP has no reorder metric.** Raw UDP/TS carries no transport sequence
  number, so out-of-order packets cannot be distinguished from loss — they fold
  into `ts_continuity_errors_total`. `rtp_reorder_total` is RTP-only. On a single
  customer drop (one network path) reorder is effectively zero anyway.
- **Stream reconciliation is keyed on `name`.** Adding or removing a stream
  hot-reloads cleanly. Changing the `group`/`port`/`source_ip` of an *existing*
  stream restarts just that reader on the new socket; its counters reset, all
  other streams keep running.
- **PMT detection depends on a well-formed PAT.** PMT sections on PIDs the PAT
  never advertises are not tracked; staleness latency is bounded by the alert
  rule's threshold against the published last-seen timestamp, not the repetition
  rate. PAT/PMT sections are CRC_32-validated before use: a corrupt section is dropped
  and counted in `ts_crc_errors_total` rather than poisoning PMT tracking, and
  the tracked PMT-PID set is rebuilt from each valid PAT so lineup changes prune
  stale entries. Only single-packet sections (the SPTS/IPTV norm) are validated;
  a section spanning multiple TS packets cannot be CRC-checked here and is
  skipped rather than trusted.
- **`kernel_rx_drops_total` needs `SO_RXQ_OVFL` and only counts after the first
  overflow.** The kernel attaches the cumulative drop count to the next datagram
  after a receive-buffer overflow, so the counter stays 0 until one occurs. If
  the socket cannot enable `SO_RXQ_OVFL` it stays 0 permanently (logged at
  startup). The count is tracked as deltas, staying monotonic across reconnects.

## License

MIT — see [LICENSE](LICENSE).
