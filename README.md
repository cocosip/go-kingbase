# go-kingbase

A `database/sql` driver for KingbaseES, implemented independently in Go.

| Item | Value |
|---|---|
| Module | `github.com/cocosip/go-kingbase` |
| Package | `kingbase` |
| Driver name | `kingbase` |
| Go baseline | 1.26.0 |
| Platforms | linux, windows, darwin on amd64 and arm64 |
| License | Apache-2.0 (see `LICENSE`, `NOTICE`) |
| Dependencies | Go standard library only |

## Status

The driver is released as a `v0.1` series for KingbaseES PG-wire (V9) deployments.
The PG-wire implementation covers the initial scope (DSN/auth, catalog, query/binding,
mode-specific codecs, routine INOUT/`sql.Out` where the listener returns an
output row, transactions, COPY IN and COPY OUT, cursors, listeners, metadata, generated IDs)
and passes the offline suite plus a live acceptance harness. One deployment
profile is accepted (scope-limited): an operator-provided four-instance V9
deployment, verified in pg/oracle/mysql/sqlserver modes with no failing live test.
The exact server build and driver revision of that run live in the acceptance
artifacts under `live/artifacts/`, not in this file, so a later run can supersede
them without a documentation edit. Two limits stay explicit: the deployment
enables only `scram-sha-256` authentication, and live TLS acceptance (V8) is
deferred by operator decision because it offers no TLS listener — the TLS trust
policy is implemented and covered offline, with no plaintext fallback. The native
MySQL transport, V8R6, GSS/SSPI and live TLS acceptance remain out of scope.
The specification, feature matrix and delivery plan are the source of truth for
scope and acceptance:

- [Usage and configuration](docs/go-driver-usage.md) (includes the migration ledger and examples)
- [Architecture design](docs/go-driver-architecture-design.md)
- [Capability matrix](docs/go-driver-capabilities.md)
- [Development plan and progress](docs/go-driver-development.md) (includes the live acceptance record)

## DSN configuration

`sql.Open("kingbase", dsn)` accepts libpq `key=value` strings and URL form (`kingbase://` or
`postgres://`):

```go
db, err := sql.Open("kingbase",
    "kingbase://app:password@127.0.0.1:54321/app?compatibilityMode=auto&sslmode=disable")
```

- `compatibilityMode` defaults to `auto`, which discovers the server's mode. An explicit value
  (`pg`, `oracle`, `mysql` or `sqlserver`) must match the server report.
- `sslmode` defaults to `require`; pass `sslmode=disable` only for a plaintext listener.
- Parameter names are case-insensitive and ignore underscores
  (`compatibility_mode`, `compatibleMode`, `mode` and `database_mode` are aliases of
  `compatibilityMode`). Unknown parameters fail at `sql.Open`.
- The full parameter table with values, defaults and notes, the `KINGBASE_*` environment fallback,
  programmatic `Config`/`NewConnector` usage and examples are in the
  [usage and configuration guide](docs/go-driver-usage.md#configuration).

## Contract notes

- PG-wire V9 profiles are the first-release target. V8 and the native MySQL
  transport are separate, later acceptance scopes.
- `compatibilityMode` (alias `compatibility_mode`) defaults to `auto`, which discovers
  the mode from the server's `database_mode` report; an explicit value declares client
  semantics and is validated against the server, and never changes the server mode. The type catalog is read from the
  server at connect time; there is no user-selected product version and no
  built-in OID table.
- No automatic protocol/port fallback, no reconnect across protocols, no
  duplicate connection pool.
- `COPY ... FROM STDIN` must run through the `CopyIn` helper on a transaction;
  `Query`/`Exec` reject that form before sending it, because only the helper
  owns the import stream.
- `COPY ... TO STDOUT` is read through `Query`: one `copy` column of protocol
  chunks to concatenate (text or binary, payload opaque). `Exec`, prepared
  statements, arguments, a COPY that is not the first statement and
  `COPY ... TO <file>` fail closed.
- `COPY ... FROM STDIN WITH (FORMAT binary)` has two shipped forms: `CopyInBinary`
  takes column names and encodes Go values using the storage type the catalog
  reports (so a mode that stores `real` as a double or a `date` in eight bytes is
  handled), while `CopyInRawBinary` forwards an already encoded payload. A column
  with no encoder fails at prepare and a value that does not fit aborts the stream.

## Development

Requires Go 1.26.0 or newer, and golangci-lint v2.14.0.

```sh
go build ./...
go test ./...
go test -race ./...
go test -tags=live ./... -run '^$'
golangci-lint run --build-tags=live ./...
gofmt -l .
go mod tidy -diff
```

The driver is pure Go and release builds use `CGO_ENABLED=0`, but `go test -race` still requires
cgo, so a race run needs a C toolchain. On Windows that toolchain must target the UCRT: an
MSVCRT-era MinGW-w64 (for example an old pre-UCRT gcc build) produces a test binary that fails to
start with `0xc0000139`, while a UCRT build such as llvm-mingw works.

CI (`.github/workflows/ci.yml`) runs build, vet and the unit suite on the hosted
Linux (amd64/arm64), Windows (amd64/arm64) and macOS-arm64 images with Go 1.26.x;
the Linux job additionally runs `-race`, compiles the live suite and enforces the
90% coverage floor on the uploaded profile. `darwin/amd64` is cross-compiled and
vetted locally because the hosted macOS image is arm64. Tag pushes publish a
GitHub release (`release.yml`); CodeQL and Dependabot run on their own schedules.

The reference deployment (V9R1C010, one installation with four instances) offers
no TLS listener and enables only `scram-sha-256`, and the SQL Server-compatible
mode implements a T-SQL subset. Those are server-side facts, not driver
limitations: the [usage reference](docs/go-driver-usage.md#server-side-limitations)
records them so a caller does not plan around a capability the server does not
provide.

## Dependency policy

The core driver uses the Go standard library only. Any new external dependency
requires a specification decision and an entry in the development plan before
it is added.
