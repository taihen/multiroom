<div align="center">
  <img src=".github/images/icon.svg" alt="multiroom icon" width="80" height="80">
  <h1 align="center">multiroom</h1>
  <p align="center">
    Multicast IPTV stream probe: checks per channel whether the signal is really flowing - and healthy - and reports it to Prometheus.
  </p>
  <p align="center">
    <a href="https://github.com/taihen/multiroom/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/taihen/multiroom?label=release"></a>
    <a href="https://github.com/taihen/multiroom/actions/workflows/ci.yaml"><img alt="Test" src="https://github.com/taihen/multiroom/actions/workflows/ci.yaml/badge.svg"></a>
    <a href="https://github.com/taihen/multiroom/actions/workflows/release.yaml"><img alt="Release" src="https://github.com/taihen/multiroom/actions/workflows/release.yaml/badge.svg"></a>
    <img alt="Go 1.26+" src="https://img.shields.io/badge/Go-1.26%2B-00ADD8?logo=go&logoColor=white">
    <a href="LICENSE"><img alt="License: MIT" src="https://img.shields.io/badge/license-MIT-blue"></a>
  </p>
</div>

`multiroom` is a small probe that checks whether the TV signal is really reaching the viewer, and reports what it finds to Prometheus.

You plug a Raspberry Pi 4 into the same network port a TV set-top box would use, point multiroom at the IPTV channels you want to watch, and it tells you, per channel, whether the stream is flowing and whether it's healthy. It's a permanent, automated stand-in for "let's send a technician to plug in a box and see if the picture is fine."

It watches the stream at the packet level only. It does **not** decode the picture or sound, so it can't judge picture quality (blockiness, or a frozen frame that's still being transmitted). What it does catch are the things that take a channel off air: missing packets, signal dropouts, scrambling, encoder clock instability, and a video or audio track falling silent while the channel still nominally runs. It's also light enough to watch several channels at once on a Pi without overheating.

**Get started:** [install the package](#installation), [configure your channels](#usage), or grab a [pre-built .deb](https://github.com/taihen/multiroom/releases). Starting from a blank SD card? Follow [PI-SETUP.md](PI-SETUP.md) first - the full headless Raspberry Pi 4B setup - then come back here. There's a [glossary](#glossary) at the bottom if terms like multicast, SSM, or TS packet are new to you.

## Features

- **Per-channel liveness and health:** whether each channel is live right now, whether the signal is clean (sync loss, continuity errors, scrambling), and whether a fault is upstream or on the local path (transport errors vs continuity errors / probe receive drops).
- **Stream-structure tracking:** freshness of the PAT/PMT tables, plus per-component PID liveness - catches a video or audio track going silent (black/silent screen) while the channel nominally still runs.
- **Timing analysis:** PCR clock jitter and PCR repetition errors (ETSI TR 101 290 Priority 2), kernel-timestamp arrival jitter on all transports, and RTP loss/reorder/jitter (RFC 3550) where the stream carries RTP.
- **MDI metrics:** Delay Factor and Media Loss Rate (RFC 4445) per ~1s window, so results line up with provider loss graphs.
- **Standards-based checks:** the health checks follow [ETSI TR 101 290](https://www.etsi.org/standards) Priority-1 (and the key Priority-2 PCR timing checks), the broadcast industry's baseline for "is this transport stream healthy".
- **Raw signals, your thresholds:** multiroom reports raw numbers; how stale is too stale lives in your Prometheus alert rules. The shipped [`mixin/`](mixin/) gives you tested defaults for both rules and dashboard.
- **Self-healing and hot reload:** silent streams are re-joined automatically, and editing the YAML config reloads it without a restart (only the changed channel restarts; see [limitations](#limitations)).
- **Locked-down deployment:** a hardened systemd service running as its own unprivileged `multiroom` user on a Raspberry Pi 4, watching several channels at once.

## Installation

### Pre-built packages

Download the latest `.deb` (Linux `arm64` or `amd64`) from the [releases page](https://github.com/taihen/multiroom/releases), then on a Raspberry Pi (64-bit Raspberry Pi OS):

```bash
sudo apt install ./multiroom_<version>_linux_arm64.deb
```

The package installs a locked-down systemd service that runs as its own unprivileged `multiroom` user, so you don't need to run anything as root.

### Tarball (any Linux host)

Each release also ships a `tar.gz` with the binary alone - unpack it anywhere and run it with `-config` pointing at your YAML (see [Usage](#usage)). Multicast capture needs a Linux host on the IPTV network.

### Build from source

Requires Go 1.26 or later.

```bash
make build
# or directly:
GOOS=linux GOARCH=arm64 go build -o multiroom ./cmd/multiroom
```

## Usage

```bash
# 1. Configure: copy the example, then edit it for your channels
sudo cp /etc/multiroom/config.example.yaml /etc/multiroom/config.yaml
sudoedit /etc/multiroom/config.yaml

# 2. One-time network tuning (see "Network setup" below - it matters)
sudoedit /etc/sysctl.d/99-multiroom.conf
sudo sysctl --system

# 3. Start it
sudo systemctl enable --now multiroom

# 4. Check it's working
curl -s localhost:9886/metrics | grep multiroom_stream_up
multiroom -version    # print the installed version
```

A healthy channel shows `multiroom_stream_up 1`, and Prometheus can start scraping `http://<pi>:9886/metrics`.

Configuration is a YAML file. multiroom reloads it automatically when you save changes (or when you run `systemctl reload multiroom`). No restart needed.

```yaml
listen: ":9886"          # address the /metrics page is served on
interface: eth0          # the network port plugged into the IPTV feed
stale_timeout: 5s        # no data for this long means the channel is marked "down"
rejoin_after: 30s        # silent this long means re-request the stream from the network

streams:
  - name: bbc_one_hd               # short id, used in metrics
    group: 239.100.0.1             # the channel's multicast address
    port: 5000
    source_ip: 10.20.30.40         # the server sending it (see note below)
    channel_label: "BBC One HD"    # friendly name, shown on dashboards
  - name: itv_hd
    group: 239.100.0.2
    port: 5000
    channel_label: "ITV HD"
```

> [!NOTE]
> **Set `source_ip` if you can.** Most telco IPTV only delivers a channel when you ask for it from a specific server. This is called Source-Specific Multicast (SSM). If you fill in `source_ip`, multiroom asks correctly. If you leave it out, it makes a more general request that many provider networks simply ignore, and you'll see no data.

<a id="trying-it-without-a-live-feed"></a>

Want to test on a bench? Generate a fake channel from any `.ts` file:

```bash
# Plain UDP, with ffmpeg
ffmpeg -re -i sample.ts -c copy -f mpegts udp://239.100.0.1:5000?pkt_size=1316

# Or with tsduck (cleaner tables, can also do RTP)
tsp -I file sample.ts --infinite -O ip 239.100.0.1:5000
```

Point a config entry at `239.100.0.1:5000` on the right interface, then:

```bash
curl -s localhost:9886/metrics | grep multiroom_
```

On a clean local stream you should see `multiroom_stream_up 1`, `multiroom_ts_packets_total` and `multiroom_received_bytes_total` climbing, a recent `multiroom_ts_pat_last_seen_timestamp_seconds`, and `multiroom_ts_continuity_errors_total 0`.

## Reference

<details>
<summary><strong>CLI flags</strong></summary>

| Flag | Default | Description |
| --- | --- | --- |
| `-config` | `/etc/multiroom/config.yaml` | Path to the YAML config file. |
| `-log.level` | `info` | Log level: `debug`, `info`, `warn`, or `error` (JSON logs to stdout). |
| `-version` | - | Print the build version and exit. |

</details>

<details>
<summary><strong>Metrics reference</strong></summary>

What you can learn, and where it comes from:

| What you learn | Where it comes from |
|---|---|
| Whether the channel is live right now | `multiroom_stream_up`, plus the time and byte count of the last data seen |
| Whether the signal is clean | sync loss, continuity errors, and scrambling counters |
| Whether a fault is upstream or local | transport errors (upstream demod flagged it) vs continuity errors / probe rx drops (local path) |
| Whether the channel's structure is intact | freshness of the PAT/PMT tables that describe what's in the stream |
| Whether a video or audio track has gone silent (black/silent screen) | per-component PID liveness, even while the tables stay fresh |
| Whether the timing is stable | PCR clock jitter, arrival jitter (all transports), plus RTP loss/reorder/jitter |
| Whether the encoder has dropped bitrate | null-packet ratio |
| How it lines up with the provider's loss graphs | MDI (RFC 4445) Delay Factor and Media Loss Rate, per 1s window |
| Whether the probe itself is keeping up | dropped packets in the receive buffer, failed channel join attempts |

Every series is labelled with `name` (the id you set) and `channel` (the friendly `channel_label`).

| Metric | Type | Meaning |
|--------|------|---------|
| `multiroom_stream_up` | gauge | 1 if data arrived within `stale_timeout`, else 0 |
| `multiroom_last_packet_timestamp_seconds` | gauge | When the last packet arrived (Unix time) |
| `multiroom_received_bytes_total` | counter | Bytes received |
| `multiroom_received_datagrams_total` | counter | UDP packets received |
| `multiroom_transport_info{type}` | gauge | Always 1. `type` is `udp` or `rtp` |
| `multiroom_ts_packets_total` | counter | 188-byte TS packets parsed |
| `multiroom_ts_sync_loss_total` | counter | TS alignment lost within a recognized datagram |
| `multiroom_undetected_datagrams_total` | counter | Datagrams that were neither UDP/TS nor RTP/TS; 0 means every datagram's transport was recognized |
| `multiroom_ts_continuity_errors_total` | counter | Continuity-counter errors (across all PIDs) |
| `multiroom_ts_transport_errors_total` | counter | Packets with transport_error_indicator set; an upstream demod flagged uncorrectable errors (TR 101 290 P1) |
| `multiroom_ts_null_packets_total` | counter | Null-PID (0x1FFF) stuffing packets; rising ratio to `ts_packets_total` signals an encoder bitrate drop |
| `multiroom_ts_discontinuities_total` | counter | Signalled adaptation-field discontinuities (encoder splice/restart, PCR reset) |
| `multiroom_ts_pat_last_seen_timestamp_seconds` | gauge | When a valid PAT table was last seen. Alert on `time() - this` |
| `multiroom_ts_pmt_last_seen_timestamp_seconds` | gauge | When the oldest tracked PMT table was last seen. Alert on `time() - this` |
| `multiroom_ts_component_oldest_last_seen_timestamp_seconds` | gauge | When the oldest advertised elementary stream (video/audio PID) was last seen. Alert on `time() - this` for black/silent screen (PID_error) |
| `multiroom_ts_components_tracked` | gauge | Elementary PIDs the current PMT advertises; a drop means a component left the PMT |
| `multiroom_ts_crc_errors_total` | counter | Table checksum (CRC_32) failures |
| `multiroom_ts_scrambled` | gauge | 1 if scrambled (encrypted) packets were seen |
| `multiroom_rtp_packets_lost_total` | counter | Lost packets, from sequence gaps (RTP only) |
| `multiroom_rtp_reorder_total` | counter | Out-of-order packets (RTP only) |
| `multiroom_rtp_jitter_seconds` | gauge | Media-clock interarrival jitter, RFC 3550 (RTP only) |
| `multiroom_arrival_jitter_seconds` | gauge | Inter-arrival jitter from kernel receive timestamps (all transports, incl. UDP) |
| `multiroom_pcr_jitter_seconds` | gauge | Drift between the PCR (27MHz encoder clock) and arrival (TR 101 290 P2); 0 if no PCR |
| `multiroom_pcr_errors_total` | counter | PCR_repetition errors: successive PCRs more than 100ms apart (TR 101 290 P2) |
| `multiroom_mdi_df_seconds` | gauge | MDI Delay Factor (RFC 4445) over the last ~1s window; ×1000 gives the DF milliseconds provider probes graph |
| `multiroom_mdi_mlr_packets_per_second` | gauge | MDI Media Loss Rate (RFC 4445): lost TS packets/s over the last ~1s window, derived from CC gap sizes |
| `multiroom_ts_continuity_lost_packets_estimate_total` | counter | Estimated TS packets lost (CC gap sizes); `ts_continuity_errors_total` counts gap events, this counts packets |
| `multiroom_kernel_rx_drops_total` | counter | Packets the OS dropped because the buffer was full |
| `multiroom_stream_join_errors_total` | counter | Failed attempts to join a channel |
| `multiroom_stream_rejoins_total` | counter | Re-joins forced after `rejoin_after` of silence |
| `multiroom_config_streams` | gauge | How many channels are configured |
| `multiroom_build_info{version}` | gauge | Always 1. Carries the build version |

Standard Go runtime metrics (`go_*`, `process_*`) are exported too.

A couple of handy PromQL queries:

```promql
# Channel bitrate, in bits per second
rate(multiroom_received_bytes_total[1m]) * 8

# How long since we last saw the channel's PAT table (seconds)
time() - multiroom_ts_pat_last_seen_timestamp_seconds
```

</details>

<details>
<summary><strong>Network setup (don't skip this)</strong></summary>

Two kernel settings make or break the probe. The package writes them to `/etc/sysctl.d/99-multiroom.conf`, but **you have to edit it for your interface** and apply it:

1. **Loose reverse-path filtering.** Set `net.ipv4.conf.<your-interface>.rp_filter = 2`. Without this, the Linux kernel can silently throw away the very SSM traffic you're trying to measure, and it looks like the channel is just dead.
2. **A bigger receive buffer.** The package raises `net.core.rmem_max`. Without it, the kernel drops packets under load and it looks like network packet loss that isn't really there.

Apply both with `sudo sysctl --system`.

</details>

<a id="scraping-with-prometheus"></a>

<details>
<summary><strong>Scraping with Prometheus</strong></summary>

multiroom is a plain pull target. It serves `/metrics`, plus `/-/healthy` and `/-/ready` for health checks.

- **Pi reachable from Prometheus** (management network or VPN): scrape it directly.
- **Pi behind NAT** (can't be reached from outside): run a Prometheus Agent or Grafana Alloy next to it and have that push metrics outbound with `remote_write`. The probe itself stays a simple pull target either way.

</details>

<details>
<summary><strong>Alerts and dashboard (the mixin)</strong></summary>

The probe gives you raw signals. Turning them into alerts and graphs is your job, and some of the semantics are subtle (counters reset when you reconfigure a channel, staleness is derived from "last seen" timestamps, and a dead channel looks different from a flapping one).

So you don't have to work all that out per site, [`mixin/`](mixin/) ships a tested set of Prometheus rules and a Grafana dashboard that encode it for you. See [`mixin/README.md`](mixin/README.md).

</details>

## Limitations

- **Plain UDP can't tell reordering from loss.** Plain UDP/TS has no sequence number, so out-of-order packets get counted as continuity errors. `rtp_reorder_total` only works on RTP streams. On a single viewer line (one network path) reordering is basically zero anyway, so this rarely matters in practice.
- **MDI numbers are per ~1s windows and freeze during silence.** DF and MLR describe the last completed window; a silent stream keeps its final values (staleness is `multiroom_stream_up`'s job), and a window interrupted by more than 2s of silence is discarded rather than published. MLR is derived from continuity-counter gaps, so a burst of more than 15 lost packets on one PID undercounts (the counter is mod-16). On a very sparse stream (roughly one datagram per second) DF legitimately approaches the window length, because a stream that trickles like that really does need ~1s of receiver buffer. So expect DF spikes there; it isn't a probe bug.
- **Editing a channel restarts just that channel.** Adding or removing channels reloads cleanly. Changing an existing channel's `group`, `port`, or `source_ip` restarts only that one reader and its counters reset to zero. Every other channel keeps running untouched.
- **Table tracking needs a well-formed PAT.** multiroom checks every PAT/PMT table's checksum before trusting it. A corrupt one is dropped and counted in `ts_crc_errors_total` rather than poisoning the tracking. It only validates tables that fit in a single packet (the normal case for IPTV). A table split across packets is skipped rather than trusted.
- **`kernel_rx_drops_total` only counts after the first drop.** The OS reports dropped-packet counts only once a buffer overflow has happened, so this stays 0 until then. If the socket can't enable the feature at all, it stays 0 permanently (and that's logged at startup).

## Development and testing

<details>
<summary><strong>Build, test, and lint</strong></summary>

```bash
make help        # List all Makefile targets
make test        # Run all tests
make test-race   # Run tests with race detection (what CI runs)
make check       # Format check, vet, and test
make build       # Build ./multiroom
```

CI runs `go test -race`, a loopback-multicast integration test (`-tags=integration`), an arm64 cross-compile, `golangci-lint`, and the mixin `promtool` rule checks on every PR. Tagged releases build the `.deb` package and tarballs via goreleaser.

See [CONTRIBUTING.md](CONTRIBUTING.md) for the full workflow.

</details>

## Glossary

- **Multicast**: one stream sent once and delivered to many receivers at a shared address (the `group`). IPTV uses it so the network isn't sending a separate copy of each channel to every viewer.
- **SSM (Source-Specific Multicast)**: asking for a channel from one specific server. Telco IPTV almost always requires this, and it's what `source_ip` sets. Without a source, multiroom does a more general "any source" request that many networks won't honour.
- **Datagram**: one UDP packet off the wire. One datagram usually carries several TS packets.
- **TS packet**: a fixed 188-byte chunk of an MPEG transport stream, the unit IPTV is built from.
- **PAT / PMT**: small tables inside the stream that list what programs and tracks it contains. If they go stale, the receiver loses its map of the channel.
- **Continuity error**: a gap in the per-track counter that should tick up by one each packet. A sign that packets were lost or duplicated.
- **RTP**: an optional wrapper around the TS packets that adds a sequence number and timestamp, which lets multiroom measure loss, reordering, and jitter precisely.
- **PCR (Program Clock Reference)**: a 27 MHz timestamp the encoder embeds so the receiver can lock its clock. Comparing it against arrival time reveals timing drift (jitter) that predicts stutter before packets are actually lost.
- **Component / elementary stream**: one track inside a channel (the video, an audio language, subtitles), each on its own PID. A component going silent while the tables stay fresh is the packet-level signature of a black or silent screen.

> [!NOTE]
> **Responsible use:** run multiroom only on networks you own or are authorised to probe. It joins multicast groups and otherwise stays passive - it never decodes, records, or redistributes the streams it measures.

## License

[MIT](LICENSE)
