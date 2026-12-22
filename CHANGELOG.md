# Changelog

All notable changes are documented here. Format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions follow
[Semantic Versioning](https://semver.org/). Pre-1.0 releases may break metric
or config semantics — watch the notes per release.

## [0.1.0] — 2026-12-22

First public release. History was rewritten as a single initial commit for
0.1.0, superseding the pre-1.0 `0.0.x` tags, so no site-specific details from
development history are published. CI and release workflows are
self-contained in this repo (no private reusable-workflow dependencies).

### Added

- `-version` flag printing the build version and exiting.
- Open-source scaffolding: `CONTRIBUTING.md`, `SECURITY.md`, issue/PR
  templates, `.editorconfig`, `Makefile`, and a project icon.

### Changed

- README restructured to the standard layout (badges, features, installation,
  reference), and the Raspberry Pi setup guide generalised: site-specific
  management subnet, username, and locale replaced with placeholders.

## [0.0.7] — 2026-07-07

### Added

- MDI Delay Factor and Media Loss Rate metrics (RFC 4445), per ~1s window.
- `linux/amd64` release target alongside `arm64`.
- Raspberry Pi setup guide (`PI-SETUP.md`).

### Fixed

- Multicast stream isolation when several streams share a port
  (`IP_MULTICAST_ALL`, dropped `SO_REUSEPORT`).
- PSI sections spanning multiple TS packets are reassembled.

Earlier releases (0.0.1–0.0.6) are listed on the
[releases page](https://github.com/taihen/multiroom/releases).
