# Contributing to multiroom

Thanks for your interest. Bug reports and pull requests are welcome.

## Reporting bugs

Open a GitHub issue using the bug or feature template. Include:

- multiroom version (`multiroom -version`) and platform (for example,
  Raspberry Pi 4, 64-bit Raspberry Pi OS)
- the relevant part of your configuration — with real multicast groups,
  source IPs, hostnames, and other site details replaced by placeholders
- what you expected, what happened, and any matching
  `journalctl -u multiroom` output (redacted the same way)

Never post credentials, private network diagrams, or unredacted captures
containing real traffic.

## Development

Requires Go 1.26 or later (see `go.mod`).

```bash
make help        # list all Makefile targets
make test        # run all tests
make test-race   # run tests with race detection
make check       # format check, vet, and test
make build       # build ./multiroom
```

Notes:

- The loopback-multicast integration test is behind the `integration` build
  tag and needs a Linux host:

  ```bash
  go test -race -tags=integration -run TestLoopback ./internal/stream/...
  ```

- If you change metrics or alert semantics, update the Prometheus mixin in
  `mixin/` in the same change and keep `mixin/multiroom.rules.test.yml`
  passing (`promtool test rules mixin/multiroom.rules.test.yml`).
- Keep changes scoped: one concern per pull request.

## Pull requests

- Branch from `main`.
- Use Conventional Commits for commit messages and PR titles
  (for example `fix(tsparse): …`, `feat(mixin): …`).
- CI runs `go test -race`, an arm64 cross-compile, `golangci-lint`, and the
  mixin `promtool` checks. All must pass.
- Add a `CHANGELOG.md` entry under **Unreleased** for user-visible changes.

## License

multiroom is MIT licensed. By contributing, you agree your contributions are
licensed under the same terms.
