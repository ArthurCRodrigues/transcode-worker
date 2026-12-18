# Contributing

Thanks for helping. This is a small, home-sized project; the bar is "simple,
correct, and survives a power cut".

## Setup

- Go (version in `go.mod`), ffmpeg on PATH, and optionally Docker for the home
  lab.
- Tools used by `make lint`: [golangci-lint](https://golangci-lint.run) v2.
  `make vuln` runs govulncheck through `go run`.

## Before you open a pull request

```sh
make fmt          # gofmt + goimports (local imports grouped last)
make lint         # golangci-lint + gofmt check
make test         # unit tests with -race
make integration  # if you touched the worker runtime, the CLI or the protocol
```

CI runs all of this on Linux, macOS and Windows, plus a short chaos run with
fixed seeds. If a chaos run fails, the seed is in the job name and log, and
`make chaos SEED=<seed>` replays it (see [docs/testing.md](docs/testing.md)).

## Conventions

- **Tests:** plain `go test ./...` must pass with or without ffmpeg. Tests that
  need it call `testutil.RequireFFmpeg(t)`, which skips, or fails when
  `TRANSCODE_REQUIRE_FFMPEG=1` (as in CI). Use tiny generated clips, prefer
  `testing/synctest` over sleeps, and keep everything `-race` clean.
  End-to-end tests use the `integration` build tag, chaos experiments the
  `chaos` tag.
- **Protocol:** `pkg/protocol` is the contract with orchestrators. Changes
  must stay backward compatible, or bump `protocol.Version`, and update
  [docs/protocol.md](docs/protocol.md).
- **Config:** new keys go in `internal/config` with a doc tag, and in
  [config-example.yml](config-example.yml).
- **Cross-platform:** OS-specific code lives in `_windows.go` / `_unix.go`
  files; `make cross` must build every release target.
- **Commits:** short imperative subject. Prefixes like `fix:`, `feat:`,
  `docs:` are welcome; `docs:`, `chore:`, `ci:` and `test:` commits are left
  out of release notes.

## Releasing

Tag `vX.Y.Z` on `main` and push the tag. The release workflow runs the tests,
then GoReleaser publishes archives, checksums and `.deb`/`.rpm`/`.apk`
packages. Try it locally first with `goreleaser release --snapshot --clean`.
