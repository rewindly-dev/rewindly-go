# Changelog

## 0.1.0 - 2025-12-26

The first release of `github.com/rewindly-dev/rewindly-go` provides a Go
client for `rewindlyd` and the standard `testing` package.

### Added

- Automatically download and cache the pinned daemon on first start when
  no local binary is available. Verify its SHA-512 digest before each use.
- Start and stop a local daemon or connect to an existing control plane.
  Create MySQL and PostgreSQL sessions and build driver DSNs and connection
  options for the proxy.
- Use `TrackTest` to register cleanup with the test runner, or call
  `StartTest` and `EndTest` explicitly. Use `TrackTestWithRestore` to
  restore mutable seed rows after successful cleanup.
- [Share a bounded worker pool](docs/parallel.md#sharing-a-bounded-worker-pool-across-packages)
  across tests and package binaries. Acquire workers with a context deadline,
  initialize databases on demand and renew leases automatically.
- Use [SQLite snapshots](docs/usage.md#sqlite-snapshots) with `Disconnect` and
  `Reconnect` hooks. A `ReconnectError` distinguishes a failed application
  reconnect from a failed daemon operation.

### Known limitations

- Concurrent tests need separate databases. Acquire a pooled worker after
  `t.Parallel()` in a leaf test so a parent cannot hold a slot while waiting
  for its children.
- Shared pools support MySQL and PostgreSQL. The suite owner must destroy the
  pool and remove its test databases separately. Rebuild quarantined databases
  before reuse.
- SQLite needs a separate file per worker and closed application connections
  during snapshot capture and restoration.
