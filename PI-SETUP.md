# Raspberry Pi 4B Setup: from blank SD card to working probe

This guide takes a Raspberry Pi 4B from a blank SD card to a headless
multiroom probe that serves Prometheus metrics on port `9886`. It covers the
steps the [README](README.md) Quick start assumes you've already done: imaging
the card, first boot over SSH, and basic OS/network prep. When you finish here,
a healthy channel reports `multiroom_stream_up 1` and you hand off to the
[README](README.md) and [`mixin/`](mixin/README.md) for channel tuning,
scraping, and alerting.

The whole setup is **headless**: no monitor or keyboard on the Pi. You drive it
over SSH from another machine.

## What you need

- Raspberry Pi 4B (4 GB is plenty for a probe).
- microSD card, 16 GB or larger.
- A USB SD-card reader on your workstation.
- An Ethernet cable into the network port that carries the IPTV multicast feed
  (the same port a set-top box would use).
- [Raspberry Pi Imager](https://www.raspberrypi.com/software/) installed on
  your workstation.

> **64-bit only.** multiroom ships an `arm64` binary, so you need a 64-bit
> Raspberry Pi OS image. A 32-bit image will not run the package.

## 1. Flash the SD card

Insert the card, launch Raspberry Pi Imager, and:

1. **Choose Device:** Raspberry Pi 4.
2. **Choose OS:** *Raspberry Pi OS (other)* → **Raspberry Pi OS Lite (64-bit)**,
   latest version. Lite means no desktop, and 64-bit is mandatory.
3. **Choose Storage:** your SD card.

Before writing, open **OS customisation** (the gear icon, or `Ctrl+Shift+X`,
then *Edit settings*) and set everything below. The values are sensible
defaults, so adjust the per-site ones (hostname, username, timezone, keyboard)
to match your deployment.

**General tab**

| Setting | Value |
|---|---|
| Set hostname | `multiroom-01` (reachable as `multiroom-01.local`) |
| Set username and password | pick a username; set a strong password (this is your SSH login) |
| Configure wireless LAN | **disabled** (wired Ethernet only, so Wi-Fi never competes with the multicast path) |
| Wireless LAN country | n/a (Wi-Fi off); set it only if you must enable Wi-Fi |
| Set locale settings → Time zone | your local time zone |
| Set locale settings → Keyboard layout | your keyboard layout |

**Services tab**

| Setting | Value |
|---|---|
| Enable SSH | **on** |
| Use password authentication | **on** (log in with the username and password set above) |

**Options tab**

| Setting | Value |
|---|---|
| Eject media when finished | on |
| Enable telemetry | off |

The system locale language/charset defaults (`en_GB.UTF-8` / `en_US.UTF-8`) are
fine for a headless probe; leave them unless you have a reason to change them.

Save the settings, click **Write**, and wait for it to finish and verify. Then
move the card into the Pi.

## 2. First boot and SSH in

1. Insert the card, connect Ethernet, and power on. Give it a minute on first
   boot (it expands the filesystem and reboots once).
2. Find it and connect. mDNS usually works:

   ```bash
   ping multiroom-01.local
   ssh <username>@multiroom-01.local
   ```

   If `.local` resolution fails, find the Pi's lease on your router or scan the
   subnet (`nmap -sn <management-subnet>`), then SSH to the IP.
3. Update the OS and reboot:

   ```bash
   sudo apt update && sudo apt full-upgrade -y
   sudo reboot
   ```

   Reconnect with SSH once it comes back.

## 3. Identify the capture interface

multiroom needs the name of the interface plugged into the multicast feed. List
interfaces:

```bash
ip -br link
ip -br addr
```

On a Pi 4 the onboard Ethernet is almost always `eth0`. Note the name down,
since you need it twice: in the multiroom config and in the sysctl tuning. If
you added a USB Ethernet adapter, the name may differ (e.g. `enx<mac>`); use
whatever the command shows.

## 4. Set a static management IP

A single interface carries both jobs: management traffic (SSH and the
Prometheus scrape on `:9886`) and the multicast channel data. Unicast and
multicast coexist on the same NIC, so one static private address is all you
need. Multicast joins (IGMP/SSM) ride this same `eth0` unicast IP.

This example uses address `192.168.10.10/24` and gateway `192.168.10.1` —
replace them with addresses from your own management network (any private
range works, including shared/CGNAT space such as `100.64.0.0/10` for an
isolated LAN). Latest Raspberry Pi OS uses NetworkManager, so configure it
with `nmcli`:

```bash
# Confirm the connection name first
nmcli con show

sudo nmcli con mod "Wired connection 1" \
  ipv4.method manual \
  ipv4.addresses 192.168.10.10/24 \
  ipv4.gateway 192.168.10.1 \
  ipv4.dns "192.168.10.1"
sudo nmcli con up "Wired connection 1"
```

Adjust the connection name (from `nmcli con show`), addresses, and DNS to your
network. Applying this drops your current SSH session, so reconnect at the new
address:

```bash
ssh <username>@192.168.10.10
```

> **VLAN split.** If the IPTV multicast lives on a separate VLAN from your
> management network, tag a subinterface for it (e.g. `eth0.<vlan>`), point
> multiroom's `interface:` and the `rp_filter` tuning at that subinterface, and
> keep the management IP on `eth0`.

## 5. Install multiroom

Releases are published as `.deb` packages on tagged versions. Grab the latest
`arm64` asset from the
[Releases page](https://github.com/taihen/multiroom/releases):

```bash
# Replace <version> with the latest release tag
wget https://github.com/taihen/multiroom/releases/download/v<version>/multiroom_<version>_linux_arm64.deb
sudo apt install ./multiroom_<version>_linux_arm64.deb
```

The package installs:

- the binary at `/usr/bin/multiroom`,
- a hardened systemd unit `multiroom.service` (runs as an unprivileged
  `multiroom` user, created by the post-install script),
- kernel tuning at `/etc/sysctl.d/99-multiroom.conf`,
- an example config at `/etc/multiroom/config.example.yaml`.

The service isn't started yet, so configure it first.

## 6. Configure channels

Copy the example and edit it:

```bash
sudo cp /etc/multiroom/config.example.yaml /etc/multiroom/config.yaml
sudoedit /etc/multiroom/config.yaml
```

Set `interface:` to the name from step 3, then list your channels:

```yaml
listen: ":9886"          # address the /metrics page is served on
interface: eth0          # the interface from step 3
stale_timeout: 5s        # no data this long => stream marked down
rejoin_after: 30s        # silent this long => re-request the stream

streams:
  - name: bbc_one_hd               # short id, used in metrics
    group: 239.100.0.1             # the channel's multicast address
    port: 5000
    source_ip: 10.20.30.40         # the server sending it (SSM), set this
    channel_label: "BBC One HD"
```

> **Set `source_ip` if you can.** Most telco IPTV only delivers a channel when
> you request it from a specific server (Source-Specific Multicast). Omit it and
> many provider networks ignore the request, so you see no data.

multiroom reloads the config automatically when you save it, so no restart is
needed. You can also force it with `systemctl reload multiroom`.

## 7. Network tuning (don't skip)

Two kernel settings make or break the probe. The package wrote them to
`/etc/sysctl.d/99-multiroom.conf`, but you must edit it for your interface:

```bash
sudoedit /etc/sysctl.d/99-multiroom.conf
```

Change the `rp_filter` line so it names your real interface:

```
net.ipv4.conf.eth0.rp_filter = 2
```

Then apply:

```bash
sudo sysctl --system
```

Why these matter: loose reverse-path filtering (`rp_filter = 2`) stops the
kernel silently dropping SSM traffic (which looks like a dead channel); the
raised `net.core.rmem_max` stops the kernel dropping packets under load (which
looks like network packet loss that isn't real).

## 8. Start and verify

```bash
sudo systemctl enable --now multiroom
systemctl status multiroom
```

The service should be `active (running)`. Check the metrics:

```bash
curl -s localhost:9886/metrics | grep multiroom_stream_up
```

A healthy channel shows `multiroom_stream_up 1`. The probe also serves
`/-/healthy` and `/-/ready` for health checks. You now have a working probe.

## 9. Bench test without a live feed (optional)

To test off a real feed, generate a fake channel from any `.ts` file on the
network and point a config entry at it. See the README's
[Trying it without a live feed](README.md#trying-it-without-a-live-feed)
section for the `ffmpeg`/`tsduck` commands.

## 10. Next steps

The probe is up. Now wire it into your monitoring:

- **Scrape it.** If Prometheus can reach the Pi, scrape
  `http://192.168.10.10:9886/metrics` directly. If the Pi sits behind NAT,
  run a Prometheus Agent or Grafana Alloy next to it and push outbound
  with `remote_write`. See
  [Scraping with Prometheus](README.md#scraping-with-prometheus).
- **Alerts and dashboard.** Install the tested rules and Grafana dashboard from
  [`mixin/`](mixin/README.md) rather than writing thresholds by hand.

## Troubleshooting

| Symptom | Likely cause / fix |
|---|---|
| `multiroom_stream_up 0`, no data | Wrong `source_ip` (SSM not requested), wrong `interface`, or `rp_filter` not set to `2` on the right interface. |
| `multiroom_kernel_rx_drops_total` climbing | `rmem_max` not applied, so re-run `sudo sysctl --system` (or reboot). |
| Service won't start | `journalctl -u multiroom -e` for the error (usually a config typo). |
| `multiroom_stream_join_errors_total` climbing | The switch isn't doing IGMP, or the Pi isn't on the multicast VLAN. |
