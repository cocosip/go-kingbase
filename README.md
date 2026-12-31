# go-kingbase

A `database/sql` driver for KingbaseES, implemented independently in Go.

| Item | Value |
|---|---|
| Module | `github.com/cocosip/go-kingbase` |
| Package | `kingbase` |
| Driver name | `kingbase` |
| Go baseline | 1.27.0 |
| Platforms | linux, windows, darwin on amd64 and arm64 |
| License | Apache-2.0 (see `LICENSE`, `NOTICE`) |
| Dependencies | Go standard library only |

## Status

The driver is released as a `v0.4` series for KingbaseES PG-wire (V9) deployments.
The PG-wire implementation covers the initial scope (DSN/auth, catalog, query/binding,
mode-specific codecs, routine INOUT/`sql.Out` where the listener returns an
output row, transactions, COPY IN and COPY OUT, cursors, listeners, metadata, generated IDs)
and passes the offline suite plus a live acceptance harness. The operator
four-instance profile and the all-mode-packaging profiles (`V9-A-PG`, `V9-A-ORA`,
`V9-A-MY`, `V9-A-SQL`) are accepted (scope-limited), verified in
pg/oracle/mysql/sqlserver modes with no failing live test.
The exact server build and driver revision of that run live in the acceptance
artifacts under `live/artifacts/`, not in this file, so a later run can supersede
them without a documentation edit. Live TLS acceptance is proven on the
TLS-enabled deployment: `sslmode=require`, `verify-ca` and `verify-full` with the
deployment CA, client certificate material and missing/wrong-CA rejection are
covered against the real four-mode listeners (V8). Capabilities the current
deployment cannot support are marked temporarily unsupported: cleartext/MD5/SM3
authentication (`sys_hba.conf` enables only `scram-sha-256`), the native MySQL
transport, V8R6, GSS/SSPI, single-mode packaging profiles and replica-dependent
read-only target selection. For every supported path there is no plaintext
fallback or silent downgrade.
The specification, feature matrix and delivery plan are the source of truth for
scope and acceptance:

- [Usage and configuration](docs/go-driver-usage.md) (includes the migration ledger and examples)
- [Architecture design](docs/go-driver-architecture-design.md)
- [Capability matrix](docs/go-driver-capabilities.md)
- [Development plan and progress](docs/go-driver-development.md) (includes the live acceptance record)

Release history is recorded in [changelog.md](docs/changelog.md).

## DSN configuration

`sql.Open("kingbase", dsn)` accepts URL and libpq `key=value` DSNs:

```go
db, err := sql.Open("kingbase",
    "kingbase://app:s3cret@127.0.0.1:54321/app?compatibilityMode=auto&sslmode=disable")
// or:
db, err = sql.Open("kingbase",
    "host=127.0.0.1 port=54321 user=app password='s3cret with space' dbname=app sslmode=disable")
```

The values are placeholders. URL-escape credentials and option values (`%40` represents `@`;
write a space as `%20`, because a `+` stays a literal plus); `kingbase`, `postgres` and
`postgresql` schemes are accepted. In `key=value` form, quote a value or backslash-escape
characters to keep spaces or explicit empty strings. Prefer environment-supplied credentials or
a programmatic `Config` over embedding credentials in source.

- Parameter names are case-insensitive and ignore underscores (`connect_timeout` and
  `connectTimeout` are the same key). `compatibilityMode` defaults to `auto` (aliases:
  `compatibility_mode`, `compatibleMode`, `mode`, `database_mode`); an explicit value must agree
  with the server report and never changes the server mode.
- `host` defaults to `localhost`, `port` to `54321`, `user` is required for a physical
  connection, and `dbname` (not `database`) defaults to `user`. `wire_protocol` defaults to `pg`;
  only `pg` is implemented, and `mysql` is rejected before dialling.
- `sslmode` defaults to `require` and never falls back to plaintext; pass `sslmode=disable` only
  for a plaintext listener. `verify-ca` requires `sslrootcert`, and `verify-full` also validates
  the host name.
- Unknown parameters fail at `sql.Open`. In one DSN a repeated normalized key (including aliases)
  uses its last occurrence, and URL query parameters override the same authority field.

| Area | DSN options |
|---|---|
| Connection | `host`, `port`, `user`, `password`, `dbname` |
| Mode and TLS | `compatibilityMode`, `wire_protocol`, `sslmode`, `sslrootcert`, `sslcert`, `sslkey` |
| Session | `client_encoding`, `application_name`, `fallback_application_name`, `options`, `search_path` |
| Timeouts and TCP | `connect_timeout`, `keepalives`, `keepalives_idle` |
| Target selection | `target_session_attrs` (used with `host`/`port` lists) |
| Statements and IDs | `binary_parameters`, `disable_prepared_binary_result`, `get_last_insert_id` (alias `get_auto_increment_id`) |

The [usage and configuration guide](docs/go-driver-usage.md#configuration) has the complete
[parameter reference](docs/go-driver-usage.md#parameter-reference) with accepted values, defaults
and behaviour for every option, TLS trust policies, multi-host pairing, the `KINGBASE_*`
environment fallback and programmatic `Config`/`NewConnector` usage.

## Contract notes

- PG-wire V9 profiles are the first-release target. V8R6 and the native MySQL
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

Requires Go 1.27.0 or newer, and golangci-lint v2.14.0.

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
Linux (amd64/arm64), Windows (amd64) and macOS-arm64 images with Go 1.27.x;
the Linux amd64 job additionally compiles the live suite, enforces the 90%
coverage floor on the uploaded profile and a separate Linux job runs
`go test -race ./...` with cgo enabled. A CGO-free cross-build matrix compiles
`linux/amd64`, `linux/arm64`, `windows/amd64`, `darwin/amd64` and
`darwin/arm64`. Tag pushes publish a GitHub release (`release.yml`) after the
deterministic Linux test, lint, race and cross-build gates pass; CodeQL and
Dependabot run on their own schedules.

The reference deployment (V9R1C010, one installation with four instances) enables
TLS with a self-signed CA and enables only `scram-sha-256` authentication; the
SQL Server-compatible mode implements a T-SQL subset. Those are server-side
facts, not driver limitations: the [usage reference](docs/go-driver-usage.md#server-side-limitations)
records them so a caller does not plan around a capability the server does not
provide. Capabilities the deployment cannot support are marked temporarily
unsupported in the [capability matrix](docs/go-driver-capabilities.md).

## Dependency policy

The core driver uses the Go standard library only. Any new external dependency
requires a specification decision and an entry in the development plan before
it is added.
