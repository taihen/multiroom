# Security Policy

## Reporting a vulnerability

Please report security issues privately via GitHub's
[private vulnerability reporting](https://github.com/taihen/multiroom/security/advisories/new)
for this repository. Do not open a public issue for a vulnerability.

Include the affected version, a reproduction, and the impact as you
understand it. You can expect an acknowledgement within a few days; fixes are
released as tagged versions and noted in `CHANGELOG.md`.

## Scope notes

- multiroom runs unprivileged as its own `multiroom` system user under a
  hardened systemd unit. It intentionally has no authentication on
  `/metrics`, `/-/healthy`, and `/-/ready` - like other Prometheus exporters,
  it is meant to be reachable only from your monitoring network, not the
  public internet.
- Packet parsing (`internal/tsparse`) is the main attack surface: it parses
  untrusted multicast traffic. Fuzzing-style inputs and malformed TS/RTP
  datagrams are in scope.
- Configuration files are trusted input; validation errors fail fast rather
  than running with a partially applied config.
