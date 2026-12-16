# KingbaseES Go Driver — Usage and Configuration

> Status: describes the released PG-wire behaviour. Where status or scope matters, the
> [capability matrix](go-driver-capabilities.md) and the
> [live acceptance record](go-driver-development.md#94-accepted-profile-operator-four-mode-run-2026-11-26)
> are authoritative; this page is the practical reference.

## Install

```sh
go get github.com/cocosip/go-kingbase
```

The driver registers itself as `kingbase` and needs no other dependency: the core is the Go
standard library only.

```go
import (
	"database/sql"

	_ "github.com/cocosip/go-kingbase"
)
```

## Quick start

```go
db, err := sql.Open("kingbase", "host=db.example.com port=54321 user=app password=secret dbname=app sslmode=disable")
if err != nil {
    return err
}
defer db.Close()

ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
defer cancel()

var name string
if err := db.QueryRowContext(ctx, `SELECT $1::pg_catalog.text`, "kingbase").Scan(&name); err != nil {
    return err
}
```

Both DSN shapes are accepted: `key=value` pairs and a `postgres://`-style URL. Parameter names are
case-insensitive and ignore underscores, so `connect_timeout` and `connectTimeout` are the same
parameter. This document writes the lowercase snake_case form where a key exists, except the
compatibility-mode key, which uses the OceanBase-compatible `compatibilityMode` spelling;
`compatibility_mode` and `compatibleMode` therefore describe the same key.

`sslmode` defaults to `require`, matching a TLS-first posture: connecting to a listener that offers
no TLS fails until you pass `sslmode=disable`. The driver never falls back from TLS to plaintext.

## Configuration

| Parameter | Values | Default | Notes |
|---|---|---|---|
| `host` | host name or IP list | `localhost` | `host=a,b` with `port=1,2` opts into the multi-host path |
| `port` | port or port list | `54321` | a shorter port list repeats its last entry |
| `user` | user name | — | |
| `password` | password | — | never written to diagnostics |
| `dbname` | database name | — | |
| `compatibilityMode` | `auto`, `pg`, `oracle`, `mysql`, `sqlserver` | `auto` | OceanBase-compatible canonical spelling; aliases: `compatibility_mode`, `compatibleMode`, `mode`, `database_mode`; never changes the server mode |
| `wire_protocol` | `pg`, `mysql` | `pg` | `mysql` is rejected until a native MySQL backend ships |
| `sslmode` | `disable`, `require`, `verify-ca`, `verify-full` | `require` | no downgrade, ever; `verify-ca` needs `sslrootcert`, `verify-full` also checks the host name |
| `sslrootcert` | path | — | existing root certificate; missing file is an error |
| `sslcert`, `sslkey` | path | — | client certificate and key |
| `connect_timeout` | seconds | none | bounds the whole initialization, not just the dial |
| `application_name` | string | — | reported to the server |
| `fallback_application_name` | string | — | used when `application_name` is empty |
| `client_encoding` | `utf8` | `utf8` | only UTF8 is implemented, and it (with `DateStyle` and `standard_conforming_strings`) is verified against the server at connect |
| `options` | startup options | — | passed as a startup parameter |
| `search_path` | schema list | — | passed as a startup parameter |
| `keepalives`, `keepalives_idle` | boolean, integer seconds | `keepalives=true` | TCP keepalive tuning; `keepalives_interval`/`keepalives_count` are rejected (F-105). `keepalives=true` with no `keepalives_idle` probes with the driver's default interval; `keepalives_idle=0` selects the same default and `keepalives=0` disables probing |
| `target_session_attrs` | `any`, `read-write`, `read-only` | `any` | opt-in multi-host target selection |
| `binary_parameters` | boolean | `false` | send parameters in binary form where the target type is known |
| `disable_prepared_binary_result` | boolean | `false` | keep prepared results in text form |
| `get_last_insert_id` | boolean | `false` | generated-ID capture in every compatibility mode; alias `get_auto_increment_id`. The captured column is a catalog-verified identity or sequence-generated integral column; a stored computed column is derived from the row and is not one. While enabled, an `INSERT` whose target has no verifiable generated column is rejected before it is sent, so the option is for workloads whose inserts do return an ID |

Unknown parameters fail at `sql.Open` instead of being ignored. The same names can come from the
environment with a `KINGBASE_` prefix (`KINGBASE_HOST`, `KINGBASE_PASSWORD`,
`KINGBASE_SSLMODE`, …); an explicit DSN value always wins, and two aliases of one parameter that
disagree are an error.

Three session settings the text decoders and literal lexer depend on are verified at connect: the
driver sends `client_encoding=UTF8` and `DateStyle=ISO` and requires the server to report both plus
`standard_conforming_strings=on`. A session that reports another encoding, a non-ISO `DateStyle`, a
legacy literal mode or omits any of the three reports (for example a role-level
`SET datestyle = 'SQL, DMY'`) is rejected at connect with a named error, and a mid-session change
retires the connection, because dates and timestamps are decoded from ISO text and the placeholder
lexer assumes standard string literals.

Two more server GUCs affect text rendering but not literal or date parsing. `IntervalStyle` is not
required at connect: prepared interval results request binary only when the server reports
`postgres`; for any other value or an absent report they stay text so direct and prepared results
share the server's spelling, and a mid-session change away from `postgres` retires the connection
so cached result formats cannot mix the two. `extra_float_digits` is supported by the server but is
not part of the protocol's `ParameterStatus` report; the driver does not set or monitor it. Lowering
it changes text float rendering and can lose precision compared with prepared binary results, so
keep the session default (or use prepared binary results) when exact float text round-tripping
matters.

### Programmatic configuration

A DSN cannot express every option (for example a notice handler), so a parsed configuration is
also reachable:

```go
cfg, err := kingbase.ParseConfig("host=db.example.com port=54321 user=app sslmode=disable")
if err != nil {
    return err
}
cfg.Password = os.Getenv("APP_DB_PASSWORD")
cfg.ApplicationName = "reporting"
cfg.NoticeHandler = func(notice kingbase.Notice) { log.Printf("server: %s", notice.Message) }

connector, err := kingbase.NewConnector(cfg)
if err != nil {
    return err
}
db := sql.OpenDB(connector)
```

`NewConnector` snapshots the configuration; changing `cfg` afterwards does not affect the pool. It
also applies the same defaults, environment fallback and validation as `ParseConfig`, so a
hand-built `Config` needs only the values you actually chose: `Port` defaults to 54321, `Network` to
`tcp`, `KeepAlives` to true, `ClientEncoding` to `utf8`, and an unset `SSLMode` to `require`. A
value the caller set is never overwritten from the environment, so
`NewConnector(ParseConfig(dsn))` behaves exactly like `sql.Open("kingbase", dsn)`. Plaintext
must be requested explicitly with `kingbase.SSLDisable`.

## Compatibility modes

`compatibilityMode` declares the client semantics you want and is validated against the server's
reported mode; a conflict fails the connection instead of silently rewriting statements.

- `auto` (default) discovers the mode from server evidence.
- `pg`, `oracle`, `mysql`, `sqlserver` pin the declaration and must match the server.
- Placeholders: `?` is rewritten to `$n` for every mode. Native binds the listener owns (`:1` in
  Oracle mode, `@p1` in SQLServer mode) pass through untouched.
- Identifiers: MySQL backticks and SQLServer brackets are scanned as quotes, never rewritten.
- `ConnectionMetadata` reports the configured mode, the effective mode, how it was established and
  whether it was verified.

## Batches

One `Query` string may carry several statements. The rows belong to the first statement that returns
a result set: a leading `SET`, `BEGIN` or DDL statement completes without columns and does not end
the result. `Exec` reports the final command tag.

## Values, types and arrays

The type catalog is read from the server at connect; there is no built-in OID table and no
user-selected product version. Standard scalars map to `int64`, `float64`, `bool`, `string`,
`[]byte`, `time.Time`; a type the driver cannot map stays opaque (`string` for text format,
`[]byte` for binary). Arrays use the generic wrapper:

```go
var tags kingbase.Array[string]
err := db.QueryRowContext(ctx, `SELECT ARRAY['a','b']::text[]`).Scan(&tags)
```

A `[]byte` argument is written according to its resolved target: the bytea hex literal `\x<hex>`
for `bytea` (and the `blob` domain over it) and `0x<hex>` for the sys `binary`/`varbinary` shapes
this driver verifies. Without a declared target the bytes stay text while they are valid UTF-8
without a NUL byte or a backslash (a bytea target would read its text input as the escape format)
and switch to the binary parameter format otherwise, so an arbitrary payload reaches a binary
column without a cast and without `binary_parameters`. A `[]byte` written to a verified text column
keeps its raw text spelling. A row-framed COPY import rejects a `[]byte` value instead: the text
framing cannot tell a literal from a bytea escape, so `CopyInRaw` is the form for bytes the caller has
already encoded.

`sql.ColumnType.Length` reports a character count: a declared length for `varchar`/`char` and, in
SQLServer mode, for `nvarchar`/`nchar` and the sys-schema `varcharbyte`/`bpcharbyte` families those
DDL types resolve to; `(0,false)` for fixed-width and unbounded types (never the catalog byte
width). Reporting unknown for an unbounded `text`/`bytea`/`nvarchar(max)` instead of
`math.MaxInt64` is deliberate: a caller that treats `ok` as a limit never sees a fabricated one.
`ColumnTypeDatabaseTypeName` keeps the actual backend spelling rather than a PG alias, so a
SQLServer-mode `varchar` column reports `VARCHARBYTE` and `char` reports `BPCHARBYTE`.
`ColumnTypeNullable` is always `(true,false)`: RowDescription carries no nullability, so a schema
tool that needs it must read `information_schema.columns` itself.

A type-changing DDL on a live connection does not refresh that connection's snapshot; open a new
physical connection when typed access must follow the change.

## COPY

Three shipped forms, each owning its own stream:

```go
// Text import: one Exec per row, a zero-argument Exec finishes.
tx, _ := db.BeginTx(ctx, nil)
stmt, _ := tx.PrepareContext(ctx, kingbase.CopyIn("orders", "id", "name"))
stmt.ExecContext(ctx, int64(1), "first")
stmt.ExecContext(ctx)
stmt.Close()
tx.Commit()

// Typed binary import: values are encoded with the storage type the catalog reports.
stmt, _ = tx.PrepareContext(ctx, kingbase.CopyInBinary("orders", "id", "name"))
stmt.ExecContext(ctx, int64(2), "second")
stmt.ExecContext(ctx) // finish the stream

// Raw binary import: the caller supplies the already encoded chunks.
stmt, _ = tx.PrepareContext(ctx, kingbase.CopyInRawBinary("orders", "id", "name"))
stmt.ExecContext(ctx, payloadChunk)
stmt.ExecContext(ctx) // finish the stream
```

`CopyIn` requires a transaction. `CopyInBinary` encodes each value from the storage type the
qualified catalog reports: a domain borrows its base type, the mode scalar family is covered
(signed/unsigned `tinyint`, `bit`, microsecond or SQL Server 100 ns `time`, session-zoned mode
`timestamp`, plain-wall-clock `datetime` and eight-byte mode `date`, uuid/json/jsonb and the PG
builtins), and a column with no encoder (`numeric`, `interval`, `rowversion`, arrays, unknown
schemas) fails at prepare. The SQL Server-compatible listener stores its `timestamp` identity as
`rowversion`, so that column is refused by the typed importer and decoded as opaque bytes when
read. `Query`/`Exec` reject the row-framed COPY forms before sending anything, because only the
helper owns the import stream; a server-side `COPY ... TO <file|program>` is refused with its own
error because it returns no payload to the client.

A server-detected error during the import is a definite statement failure: the backend ends copy-in
mode, reports the error and leaves the session synchronized, so the caller can still `Rollback` the
transaction and reuse the connection. A client-side abort (`CopyFail`) likewise leaves the
transaction decision to the caller.

An explicit `FORMAT` turns an import into a payload stream: `CopyInRaw`, `CopyInRawBinary` and a
hand-written `COPY ... FROM STDIN WITH (FORMAT 'csv')` forward each `Exec` argument unchanged, so the
caller owns the framing. The option is recognised as `FORMAT csv`, `FORMAT 'csv'`, `FORMAT "csv"` and
the legacy `WITH CSV`/`WITH BINARY` spellings; an unknown format name is rejected before the statement
is sent.

When the driver frames the rows itself (no explicit `FORMAT`), it honours the statement's own
framing options and fails closed where it cannot: a `DELIMITER` byte inside a value is escaped, a
field that would be read as the declared `NULL` marker (the server compares the raw field text) is
rejected instead of importing as NULL, `DELIMITER` cannot be a backslash or a line break, and
`ENCODING` must be UTF8.

Export runs through `Query`:

```go
rows, err := db.QueryContext(ctx, `COPY (SELECT id, name FROM orders) TO STDOUT`)
var chunk []byte
var payload []byte
for rows.Next() {
    rows.Scan(&chunk)      // one protocol chunk, not one row
    payload = append(payload, chunk...)
}
```

`Exec`, a prepared statement, statement arguments, a COPY combined with any other statement and a
server-side `COPY ... TO <file>` are rejected. Closing an export early drains to a reusable session.

## Transactions, cursors, listeners and metadata

```go
tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: true})

cursor, err := kingbase.NewCursor(tx, "orders_cursor")
rows, err := cursor.Fetch(ctx, 100)
err = cursor.Close(ctx)

listener, err := kingbase.NewListener(ctx, cfg, "orders_changed")
note, err := listener.Next(ctx)   // pull-driven, bounded queue
err = listener.Close()

metadata, err := kingbase.ConnectionMetadata(conn)   // conn is a pinned *sql.Conn
```

Before a pooled connection is handed to the next user, the driver resets the session state it can
see was created: an open or failed transaction is rolled back, and a statement that changed
session state (`SET`/`RESET`, `LISTEN`/`UNLISTEN`, cursors, temporary tables, the session-scoped
advisory-lock functions) makes the checkout run a baseline reset that restores the session
authorization and settings, closes cursors, unlistens, releases session advisory locks, discards
plans and drops temporary tables without deallocating prepared statements. State a server-side
function changes outside the statement text the driver sends is not observable and is not
detected.

If a caller executes `DEALLOCATE ALL` or `DISCARD ALL`, the server removes all named prepared
statements. A cached `Stmt` re-parses itself on its next use on the same connection, so pinned and
pooled handles remain usable after a successful reset; if the reset statement failed and left the
old statement in place, the duplicate-name reply keeps the existing handle valid.

Notices are delivered to `Config.NoticeHandler` (`Notice{Severity, Code, Message}`); the default
discards them instead of writing to stderr, and a handler must not issue a command on the same
connection. A handler that panics ends the session it was reading (the panic reaches the caller of a
command; on a `Listener` reader it is reported by `Next` instead of crashing the process). A listener
that overflows its bounded queue drops the session, reports the gap with
`ErrNotificationGap` (a zero `Notification` marks it) and never grows memory or blocks the protocol
reader; reconnect cannot replay what was missed.

## Errors

Server errors decode to `*kingbase.Error` with the SQLSTATE in `Code` and the protocol fields
(`Message`, `Detail`, `Hint`, `SchemaName`, `TableName`, `ColumnName`, `ConstraintName`, …):

```go
var serverErr *kingbase.Error
if errors.As(err, &serverErr) && serverErr.Code == "23505" {
    // unique violation
}
```

If a failure happened after a command may have reached the server, the driver reports
`*kingbase.UncertainError`, retires that physical connection and does not hand `driver.ErrBadConn`
to `database/sql`, so the statement is never retried automatically. Treat it as "check the data,
then decide".

A row `Exec` on a COPY stream that already failed reports `*kingbase.UncertainError` as well: part
of the import may have reached the server, so it is not a retry-safe `driver.ErrBadConn`.

## Server-side limitations

These are properties of the reference deployment (KingbaseES V009R001C010, one installation with
four PG-wire instances on ports 54321–54324), confirmed against it on 2026-12-14. The driver fails
closed where it can; the point of this table is that a caller must not plan around a server feature
that is not there.

| Area | What the deployment provides | What that means for the driver |
|---|---|---|
| Transport / protocol | All four modes answer the Kingbase PG-derived protocol; no native MySQL endpoint, no TDS endpoint | `wire_protocol=pg` only. `wire_protocol=mysql` is rejected before a port is dialled; MySQL/TDS clients cannot connect to 54322/54324 |
| TLS | No TLS listener; every port rejects `sslmode=require` | Use `sslmode=disable` on this deployment. TLS trust policy is implemented and offline-proven, but no live TLS evidence exists (V8/O8), and there is no plaintext fallback |
| Authentication | `sys_hba.conf` enables `scram-sha-256` only | Connections authenticate with SCRAM. Cleartext/MD5/SM3 are implemented and replayed offline, but stay unproven live because the deployment does not enable them |
| Compatibility mode | `database_mode` is fixed at `initdb -m` and read-only at runtime; four modes means four instances/ports | `compatibilityMode` is a client declaration validated against the server report, never a mode switch. Ports 54321/54322/54323/54324 serve oracle/mysql/pg/sqlserver |
| SQL Server mode | T-SQL subset: `IDENTITY`, `TOP`, `ISNULL`, `LEN`, `NVARCHAR` work; `GETDATE()`/`{fn now()}` and parts of the date-function set do not; bare `COMMIT`/`ROLLBACK` are rejected; the PG `ARRAY[]` literal is rejected; a `timestamp` column is `rowversion` | The mode profile renders `BEGIN/COMMIT/ROLLBACK TRANSACTION`, keeps `sql.Out` refused as an unverified form, and reports the array rejection from the server. Full T-SQL needs the separate V9R4 SQL Server distribution |
| MySQL mode | `\|\|` is logical OR, not concatenation; `@@variable` is not supported | Write `concat()` for string concatenation and `version()`/`current_setting()` instead of `@@` variables; the driver does not translate either because that would rewrite caller SQL |
| PG mode | The `sys_*` catalog views (for example `sys_user`) do not exist; use `pg_catalog` | The driver's catalog, identity and generated-ID queries are qualified `pg_catalog` queries, so metadata capture works in this mode |
| Oracle mode | Unquoted identifiers are stored folded to lowercase, not uppercase | The driver never changes the spelling you send; quote identifiers or use lowercase consistently |
| Type catalog | Per-mode catalog names differ (`sys.longtext`/`sys.blob`/`sys.uint4` vs `pg_catalog` builtins); MySQL `longtext`/`mediumtext`/`tinytext`/`blob` are domains over `text`/`bytea` | Values decode through the validated domain link as `string`/`[]byte`; the catalog is read at connect, so a type created later needs a new physical connection |
| Typed binary COPY | Storage types without an encoder (`numeric`, `interval`, `rowversion`, arrays) exist in the modes | `CopyInBinary` rejects those columns at prepare; use text COPY, raw COPY or an explicit SQL cast as appropriate |
| Server-side COPY | `COPY ... TO <file>` / `TO PROGRAM` write on the server | The driver refuses them before sending and points to `COPY ... TO STDOUT`, which streams the payload to the client |
| GSS/SSPI | No Kerberos/SSPI infrastructure | Unsupported authentication requests fail closed; F-806 stays deferred |

## Migrating from the vendor Go SDK

This ledger maps the sampled official Go SDK surface and KingbaseES options to this module. It is
scoped to the released PG-wire target: a `defer` row is an explicit non-promise, not parity.

### Driver and configuration

| Official shape | Status | Go contract |
|---|---|---|
| `sql.Open("kingbase", dsn)` and blank import registration | keep | The driver name remains `kingbase`; the module registers it in `init`. |
| `host`, `port`, `user`, `password`, `dbname` | keep | DSN, URL and environment forms normalize through `ParseConfig`; the database key is `dbname` (the libpq and vendor spelling, not `database`), and the conventional port is only a default. |
| `compatibilityMode` / `compatibility_mode` / `compatibleMode` / `mode` / `database_mode` | keep | Aliases declare client semantics only; verified server evidence wins and a conflict fails at connect. |
| `wire_protocol` | keep | `pg` is the supported transport; `mysql` fails clearly until M5 ships. There is no auto value. |
| `sslmode`, certificate paths | keep | `require`, `verify-ca`, `verify-full`, `disable`; missing trust material is an error, never a plaintext fallback. |
| `binary_parameters` | keep | Applies to server-prepared parameters and verified explicit `$n::pg_catalog.type` targets; raw bytes without a target stay text only while valid UTF-8 without a NUL or backslash, otherwise use the binary parameter format with server inference. |
| `get_last_insert_id` / `get_auto_increment_id` | replace | Restricted opt-in generated-ID capture through one catalog-resolved `RETURNING` path in every compatibility mode; `LastInsertId` returns a typed unavailable/overflow error, never zero. |
| Explicit `nextval`/`currval` sequence calls | replace | Caller SQL on one pinned `*sql.Conn`; the driver never guesses with `MAX()` or last-sequence state and offers no portable sequence helper. |
| `client_encoding` | keep | UTF8/UTF-8 only in this release; other encodings fail before a connection is published. |
| Connector with a notice handler or other programmatic fields | replace | `ParseConfig(dsn)` then `NewConnector(cfg)` for `sql.OpenDB`; the configuration is deep-copied at construction. |

### Values and helpers

| Official shape | Status | Go contract |
|---|---|---|
| `CopyIn(table, columns...)` / `CopyInSchema` | keep | Returns a `COPY ... FROM STDIN` statement string; prepare on a pinned transaction, `Exec` rows, zero-argument `Exec` to flush and finish, then close. It is not a returned writer. |
| `CopyOut` / exporter | replace | `COPY ... TO STDOUT` through `QueryContext`: one `copy` column of protocol chunks (text or binary). `Exec`, prepared statements, arguments, a COPY combined with any other statement and `COPY ... TO <file>` fail closed; closing early drains to ReadyForQuery. |
| `QuoteIdentifier` | keep | Quotes one identifier; callers still build only bounded SQL fragments. |
| `Array` / typed arrays | replace | The generic `Array[T]` Scanner/Valuer handles rectangular text arrays; default results stay opaque text. |
| `VarChar`, `VarCharMax`, `NVarCharMax`, `NChar` | keep | Compatibility wrappers implement `driver.Valuer`/`sql.Scanner` and keep their text intent through bind. |
| `DateTime1` | keep | Wraps `time.Time`; binary/text temporal policy follows the driver's `time.Time` contract. |
| `CursorString` and refcursor helper | replace | `NewCursor(*sql.Tx, name)` keeps the owning transaction and exposes explicit `Fetch`/`FetchAll`/`Close`; the name is one quoted identifier and ownership never transfers. Automatic routine OUT cursor creation is a recorded deferral in the development plan, not a promised behaviour. |
| `sql.Out` | keep | Standard `sql.Out` for a CALL argument: the pointer is validated up front and assigned only after completion, with the single INOUT/OUT row on PG, Oracle and MySQL; the SQL Server profile rejects it with a named listener limitation (without `sql.Out` a plain Exec still succeeds). |
| `ReturnStatus`, routine conveniences | defer | `ReturnStatus` and the vendor-specific routine conveniences are deferred; an unsupported form returns a clear error. |
| `GetSchema` / DataAdapter-style metadata | not provided | No portable schema-discovery promise; use explicit catalog queries and `ConnectionMetadata`. |
| Numeric/decimal object | replace | Results are exact decimal `string`; use the caller's decimal Scanner. No hidden float conversion. |
| `civil.Date` / `civil.Time` | replace | Use `time.Time` for date/timestamp and keep time-without-date as `string`. |
| Internal connection diagnostics | replace | `ConnectionMetadata(*sql.Conn)` returns `ServerMetadata`; access it on a pinned `sql.Conn`. |
| Server notices and async messages | keep | `Config.NoticeHandler` receives decoded notices; `NewListener` owns the LISTEN/NOTIFY connection. Both are reachable without internal packages. |
| Binary COPY input | replace | Two shipped forms: `CopyInBinary` encodes Go values using the storage type the catalog reports (F-705) and `CopyInRawBinary` forwards an already encoded payload chunk by chunk (F-707). |
| Native MySQL backend | defer | Conditional M5; no automatic transport selection or downgrade. |

### Standard value boundaries

- `bool`/BIT: strict PG text `t`/`f`; a malformed known value returns `ErrValueConversion`, not a
  silent `false`.
- Integers keep `int64`; full-range `uint64` parameters use exact decimal text.
- Numeric, money, time, timetz, interval, UUID, JSON/XML and inet values keep their verified text
  form; there is no implicit JSON/XML or duration conversion.
- Date, timestamp and timestamptz use `time.Time` only for valid years 1..9999; zero/BC/infinity and
  out-of-range forms return a typed conversion error so callers can explicitly select text. The
  range applies to the instant, not to the rendered wall clock, so a UTC+8 session printing the
  last hours of 9999 with a year-10000 local date still decodes to the in-range instant. A
  non-PG `datetime` keeps its wall clock in both formats; `smalldatetime` binary stays opaque.
- Domains resolve only through validated catalog links; ambiguous or unverified identities stay
  opaque.

## Known gaps against the vendor Go SDK

The parity walk of 2026-12-02 compared this driver with the sampled vendor SDK under
`.source-code/` and with the four-mode deployment. Everything below is a deliberate difference or
an unproven claim; none of it is silent. Behaviour that only a live run can settle stays marked
unverified instead of being presented as supported.

| Area | Vendor Go SDK | This driver |
|---|---|---|
| `:1` positional bind | rewrites it to `$n` in every mode | passes through as a native bind outside PG mode; in PG mode the statement fails before sending with `statement expects 0 arguments` |
| `$name` named bind | rewrites it to `$n` | left to the server; the argument count then disagrees and the statement fails before sending |
| mixed `?` + `$n`, `:` + `@name`, `sql.Named` on a positional statement | bound positionally | rejected before sending, by design |
| SQLServer bare procedure with arguments | `Exec("proc", 1)` works | rejected before sending; `EXEC proc $1` works, and the argument-less bare name is still rewritten |
| SQLServer `sql.Out` | sets OUT/INOUT flag bits in Parse | refused in SQLServer mode; the recorded "listener limitation" is **unverified**, because this driver never sends those flags |
| `*ReturnStatus` | assigns the procedure return value | not implemented (deferred, see the migration ledger) |
| listener lifecycle | reconnects, re-issues `LISTEN`, offers dynamic `Listen`/`Ping` | one connection, no resync; an overflow retires the listener with `ErrNotificationGap` and a new one must be constructed |
| notice fields | full `*Error` (Detail, Hint, positions, Where) and a handler set at runtime | `Notice{Severity, Code, Message}`, handler fixed when the connector is built |
| `RowsAffected` for a tag without a count | `0` | `-1`, the `database/sql` "not supported" value; verified: `SET` reports `-1` |
| `Prepare` timing | lazy, a bad statement fails at first use | eager, a bad statement fails at `Prepare` |
| prepared result format | binary for a fixed OID allowlist | binary only for a column whose binary layout the driver proves (F-709) |

Three further differences are improvements over the vendor SDK and stay: `[]byte` values are
refused in row-framed COPY instead of being hex-encoded into a text column, `driver.ErrBadConn` is
never returned after a send (so `database/sql` cannot replay an executed statement), and
`sql.Out.Dest` is validated instead of silently assigning nothing.

## Examples and tests

The examples compile with the module and show the supported surface:

| Example | Shows |
|---|---|
| [`examples/basic`](../examples/basic/main.go) | open/ping, a qualified int8 parameter, text-array scan |
| [`examples/transaction`](../examples/transaction/main.go) | explicit transaction, `Exec`, `RowsAffected`, rollback |
| [`examples/copyin`](../examples/copyin/main.go) | statement-shaped COPY IN on a pinned transaction |
| [`examples/cursor`](../examples/cursor/main.go) | explicit refcursor fetch/close on its owning transaction |
| [`examples/listener`](../examples/listener/main.go) | pull-driven LISTEN/NOTIFY and gap handling |
| [`examples/metadata`](../examples/metadata/main.go) | per-connection `ServerMetadata` |

Verify the examples with `go build ./... && go vet ./...`; the offline suite is `go test ./...` and
the live acceptance suite is `go test -tags live ./live`, which needs `KINGBASE_TEST_DSN` and is
described in the [live acceptance record](go-driver-development.md#9-live-acceptance-record).
Examples do not add live evidence.

## Scope of this release

- PG wire against V9 deployments, `pg`/`oracle`/`mysql`/`sqlserver` compatibility modes.
- Live TLS acceptance is deferred by operator decision: the trust policy, certificates and
  downgrade rules are implemented and covered offline, but no TLS listener was available.
- Not in this release: the native MySQL backend (`wire_protocol=mysql`), V8R6 evidence, GSS/SSPI
  channel binding, and TLS live evidence. Each is a recorded deferral with a revisit condition in
  the [development plan](go-driver-development.md).
- The vendor conveniences the ledger marks `defer` (`*ReturnStatus`, the routine conveniences and
  automatic routine OUT cursor creation) have no counterpart here, so code that uses them does not
  compile instead of misbehaving. Branches inside shipped features that still lack a named test are
  listed as test gaps in the [development plan](go-driver-development.md#83-known-test-gaps-2026-12-14);
  a test gap is not a deferral and does not change a documented contract.
