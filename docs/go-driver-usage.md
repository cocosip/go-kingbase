# KingbaseES Go Driver — Usage and Configuration

> Status: describes the released PG-wire behaviour. Where status or scope matters, the
> [capability matrix](go-driver-capabilities.md) and the
> [live acceptance record](go-driver-development.md#94-accepted-profile-operator-four-mode-run-2026-11-26)
> and its [TLS re-acceptance](go-driver-development.md#941-tls-enabled-re-acceptance-2026-12-31)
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

## Configuration

`sql.Open("kingbase", dsn)` parses and validates the DSN before opening a physical connection.
Two DSN shapes are accepted:

- **URL:** `kingbase://user:password@host:54321/dbname?compatibilityMode=pg&sslmode=require`.
  The `kingbase`, `postgres` and `postgresql` schemes are accepted. URL-escape credentials and
  option values; a `+` in a query value is a literal plus, so write a space as `%20`.
- **libpq `key=value`:** `host=db.example.com port=54321 user=app password='s3cret with space'
  dbname=app sslmode=disable`. Pairs are whitespace-separated; single-quote a value or
  backslash-escape characters to keep spaces or explicit empty strings.

The examples above are placeholders. Build credential-bearing URLs with `url.UserPassword` (or
a `Config`) rather than concatenating credentials by hand.

Parameter names are case-insensitive and ignore underscores: `connect_timeout` and
`connectTimeout` are the same key. The tables below use the lowercase snake_case spelling,
except `compatibilityMode`, which keeps the OceanBase-compatible spelling; `compatibility_mode`,
`compatibleMode`, `mode` and `database_mode` name the same key. Values keep their case and bytes
except where an option lists enumerated or boolean values. Enumerated values are case-insensitive;
booleans accept `yes`/`no`, `true`/`false`, `on`/`off` and `1`/`0` in either case. A value
containing a NUL byte is rejected, and unknown parameters fail at `sql.Open` instead of being
ignored.

When a normalized key occurs more than once in one DSN, including through aliases, its last
occurrence wins. In a URL, a query parameter also overrides the same field taken from the
authority (`user`, `password`, `host`, `port` or `dbname`). `sql.Open` itself does not dial; a
missing `user`, network, authentication and session-validation errors surface when the first
physical connection is opened (for example by `PingContext`).

### Parameter reference

#### Connection and identity

| Parameter | Values | Default | Use |
|---|---|---|---|
| `user` | user name | none | Required for a physical connection. Case and characters are preserved; quote it in the `key=value` form or percent-encode it in a URL. |
| `password` | password | empty | May be empty when the server accepts that identity. An explicit empty value still blocks `KINGBASE_PASSWORD` fallback. It is never written to driver diagnostics. |
| `dbname` | database name | `user` | Database to select. The key is `dbname`; there is no `database` alias. An omitted or empty value falls back to `user`. |
| `host` | host name or IP, or a comma-separated host list | `localhost` | A list is paired in order with `port`; omit it to use `localhost`. A single absolute Unix-socket directory (for example `/var/run/kingbase`) is accepted on non-Windows platforms and uses `<host>/.s.PGSQL.<port>`; it cannot be combined with other hosts or TLS material and requires `sslmode=disable` or no explicit `sslmode`. Unix-socket hosts are rejected on Windows. |
| `port` | `1`-`65535`, or a comma-separated port list | `54321` | With a host list, a shorter port list repeats its last entry for the remaining hosts; a port list longer than the host list is rejected. In a URL host list, every host must carry a port or none may. |

#### Mode, transport and TLS

| Parameter | Values | Default | Use |
|---|---|---|---|
| `compatibilityMode` | `auto`, `pg`, `oracle`, `mysql`, `sqlserver` | `auto` | Declares the client semantics. `auto` discovers the mode from authoritative server evidence; an explicit value is pinned and must match the server report or connect fails. It never changes the server mode. Aliases: `compatibility_mode`, `compatibleMode`, `mode`, `database_mode`. |
| `wire_protocol` | `pg`, `mysql` | `pg` | Selects the transport independently of the compatibility mode. `pg` is the only implemented transport; `mysql` is rejected before a socket is opened until a native MySQL backend ships. There is no `auto` value. |
| `sslmode` | `disable`, `require`, `verify-ca`, `verify-full` | `require` on TCP; `disable` for a Unix-socket host | Selects the TLS trust policy described below. A requested TLS mode never falls back to plaintext. |
| `sslrootcert` | path to a PEM CA bundle | unset | Loaded at connect; an unreadable file or a file with no certificates is an error. Optional chain verification for `require`, required for `verify-ca`, and the trust anchors for `verify-full` (system roots are used when omitted). |
| `sslcert` | path to a PEM client certificate chain | unset | Must be configured together with `sslkey`; is not valid with `sslmode=disable` or a Unix socket. Loaded at connect. |
| `sslkey` | path to the client private key | unset | Must be configured together with `sslcert`. On POSIX systems the key file must not be group- or other-accessible; on Windows file ACLs remain the operator's responsibility. |

TLS trust policy in detail:

- `disable` connects in plaintext. Supplying `sslrootcert`, `sslcert` or `sslkey` with it is an
  error rather than silently ignored.
- `require` performs TLS and fails if the listener does not offer TLS. Without `sslrootcert` it
  validates neither the server certificate nor its host name; with `sslrootcert` it validates the
  certificate chain but not the host name.
- `verify-ca` requires `sslrootcert` and validates the certificate chain against it, without
  checking the host name.
- `verify-full` validates both the certificate chain and the host name (each endpoint's host
  name in a host list). It uses `sslrootcert` when configured and the system root pool otherwise.

#### Session and startup settings

| Parameter | Values | Default | Use |
|---|---|---|---|
| `client_encoding` | `utf8`, `utf-8` | `utf8` | Only UTF8 is implemented; any other value is rejected before connecting. The driver sends UTF8 and verifies the session settings described below at connect. |
| `application_name` | string | unset | Reported to the server as the startup `application_name`. An empty value is treated as unset and allows `fallback_application_name` to be used. |
| `fallback_application_name` | string | unset | Stand-in `application_name` used only when `application_name` is empty; when both are empty, no application name is sent. It is not a connection-failure fallback. |
| `options` | startup options string | unset | Forwarded verbatim as the startup parameter `options` when non-empty; the server interprets the option string. Quote it in `key=value` form or percent-encode it in a URL when it contains spaces. |
| `search_path` | schema list | unset | Forwarded verbatim as the startup parameter `search_path` when non-empty. Commonly a comma-separated list of schemas; the server resolves the names. |

#### Timeouts and TCP keepalive

| Parameter | Values | Default | Use |
|---|---|---|---|
| `connect_timeout` | non-negative integer seconds | `0` (no DSN limit) | Bounds the complete initialization of one physical connection: DNS, dial, TLS, authentication, session checks and catalog load. All candidate hosts share one budget. An earlier caller context deadline wins. It does not limit commands after connect. Write `10` for ten seconds, not `10s`. |
| `keepalives` | boolean | `true` | Enables TCP keepalive probes on the connection's `net.Dialer`; `false` (or `0`) disables them. |
| `keepalives_idle` | non-negative integer seconds | `0` (Go dialer default) | Idle time before keepalive probes while `keepalives` is enabled. `0` selects the dialer's default interval; a negative value is rejected. It has no effect when keepalives are disabled. |

`keepalives_interval` and `keepalives_count` are recognised parameter names but are rejected as
unsupported by this driver (F-105), not ignored.

#### Target selection

| Parameter | Values | Default | Use |
|---|---|---|---|
| `target_session_attrs` | `any`, `read-write`, `read-only` | `any` | Opt-in per-candidate check after authentication using `SHOW transaction_read_only`. `any` performs no check; `read-write` requires a writable session (`transaction_read_only=off`); `read-only` requires a read-only session (`on`). An unrecognised report or a mismatch rejects that candidate, and the next host in the list is tried under the same `connect_timeout` budget. `primary`, `standby` and `prefer-standby` are rejected as unsupported until live cluster evidence exists. |

#### Statement parameters and generated IDs

| Parameter | Values | Default | Use |
|---|---|---|---|
| `binary_parameters` | boolean | `false` | Requests binary parameter format only where the target type has a verified binary layout: server-prepared parameter OIDs and verified explicit `$n::pg_catalog.type` targets. Other parameters stay text, and each parameter carries its own format. Untargeted `[]byte` values follow the text/binary rule in [Values, types and arrays](#values-types-and-arrays). |
| `disable_prepared_binary_result` | boolean | `false` | When `true`, prepared statements request text results for every column. When `false`, prepared-result columns whose binary layout is verified are requested in binary and the rest stay text. |
| `get_last_insert_id` | boolean | `false` | Enables generated-ID capture in every compatibility mode; alias `get_auto_increment_id`. The captured column is a catalog-verified identity or sequence-generated integral column; a stored computed column is derived from the row and is not one. While enabled, an `INSERT` whose target has no verifiable generated column is rejected before it is sent, so the option is for workloads whose inserts do return an ID. |

### Environment fallback

The same parameter names can come from the environment with a `KINGBASE_` prefix
(`KINGBASE_HOST`, `KINGBASE_PASSWORD`, `KINGBASE_SSLMODE`, …). Environment values fill only
parameters the DSN did not set: an explicit DSN value always wins, including an explicitly empty
password. Values from the environment go through the same validation as DSN values, errors name
the variable, and two aliases of one parameter with disagreeing values are an error. Unknown
`KINGBASE_*` variables are ignored; libpq `PG*` variables are not read.

### Session validation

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

The driver retains the context passed to `BeginTx` and uses it for COMMIT, so cancellation or deadline expiry interrupts a COMMIT already in progress and retires the connection because a sent COMMIT then has an uncertain outcome. A direct driver `Commit` with an already-canceled context sends no COMMIT and retires that connection; through `database/sql`, `Tx.Commit` itself returns the context error before calling the driver, and the package's cancellation rollback handles cleanup. The driver `Rollback` still attempts server cleanup when its transaction context is already canceled; a transport failure or a completion that leaves the session non-idle retires the connection.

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
four PG-wire instances on ports 54321–54324), confirmed against it on 2026-12-31. The driver fails
closed where it can; the point of this table is that a caller must not plan around a server feature
that is not there.

| Area | What the deployment provides | What that means for the driver |
|---|---|---|
| Transport / protocol | All four modes answer the Kingbase PG-derived protocol; no native MySQL endpoint, no TDS endpoint | `wire_protocol=pg` only. `wire_protocol=mysql` is rejected before a port is dialled; MySQL/TDS clients cannot connect to 54322/54324 |
| TLS | `ssl = on` for all four instances with one shared self-signed CA; server certificate SAN includes `172.16.2.101`, `127.0.0.1` and `localhost`; `sslmode=disable` remains accepted | Use `sslmode=require` for encryption, or `verify-full` with `sslrootcert=ca.crt` for identity; `verify-ca` also requires the CA. Live acceptance evidence (require/verify-ca/verify-full, client material, missing/wrong CA rejection) is under `live/artifacts/` (V8) |
| Authentication | `sys_hba.conf` enables `scram-sha-256` only | Connections authenticate with SCRAM. Cleartext/MD5/SM3 are implemented and replayed offline, but their live proof is temporarily unsupported because the deployment does not enable those methods |
| Compatibility mode | `database_mode` is fixed at `initdb -m` and read-only at runtime; four modes means four instances/ports | `compatibilityMode` is a client declaration validated against the server report, never a mode switch. Ports 54321/54322/54323/54324 serve oracle/mysql/pg/sqlserver |
| SQL Server mode | T-SQL subset: `IDENTITY`, `TOP`, `ISNULL`, `LEN`, `NVARCHAR` work; `GETDATE()`/`{fn now()}` and parts of the date-function set do not; bare `COMMIT`/`ROLLBACK` are rejected; the PG `ARRAY[]` literal is rejected; a `timestamp` column is `rowversion` | The mode profile renders `BEGIN/COMMIT/ROLLBACK TRANSACTION`, keeps `sql.Out` refused as an unverified form, and reports the array rejection from the server. Full T-SQL needs the separate V9R4 SQL Server distribution |
| MySQL mode | `\|\|` is logical OR, not concatenation; `@@variable` is not supported | Write `concat()` for string concatenation and `version()`/`current_setting()` instead of `@@` variables; the driver does not translate either because that would rewrite caller SQL |
| PG mode | The `sys_*` catalog views (for example `sys_user`) do not exist; use `pg_catalog` | The driver's catalog, identity and generated-ID queries are qualified `pg_catalog` queries, so metadata capture works in this mode |
| Oracle mode | Unquoted identifiers are stored folded to lowercase, not uppercase | The driver never changes the spelling you send; quote identifiers or use lowercase consistently |
| Type catalog | Per-mode catalog names differ (`sys.longtext`/`sys.blob`/`sys.uint4` vs `pg_catalog` builtins); MySQL `longtext`/`mediumtext`/`tinytext`/`blob` are domains over `text`/`bytea` | Values decode through the validated domain link as `string`/`[]byte`; the catalog is read at connect, so a type created later needs a new physical connection |
| Typed binary COPY | Storage types without an encoder (`numeric`, `interval`, `rowversion`, arrays) exist in the modes | `CopyInBinary` rejects those columns at prepare; use text COPY, raw COPY or an explicit SQL cast as appropriate |
| Server-side COPY | `COPY ... TO <file>` / `TO PROGRAM` write on the server | The driver refuses them before sending and points to `COPY ... TO STDOUT`, which streams the payload to the client |
| GSS/SSPI | No Kerberos/SSPI infrastructure | Unsupported authentication requests fail closed; F-806 stays deferred |
| Target selection | One read-write primary per mode; no replica/standby instance | `target_session_attrs=read-write` succeeds and `read-only` is rejected on the primary (live-proven); a successful read-only selection is temporarily unsupported until a replica exists |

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
| `:1` positional bind | rewrites it to `$n` in every mode | PG profile rewrites `:n` positional binds to `$n` in occurrence order; compatibility modes keep the server's native `:n`/`@var` pass-through with the server-owned count |
| `$name` named bind | rewrites it to `$n` | PG profile binds `$name` as a named placeholder like `:name`; compatibility modes leave it to the server (no `$name` rewrite) |
| mixed `?` + `$n`, `:` + `@name`, `sql.Named` on a positional statement | bound positionally | rejected before sending, by design |
| SQLServer bare procedure with arguments | `Exec("proc", 1)` works | rejected before sending; `EXEC proc $1` works, and the argument-less bare name is still rewritten |
| SQLServer `sql.Out` | sets OUT/INOUT flag bits in Parse | temporarily unsupported on the SQL Server-compatible listener for the driver's parameterized CALL form; the vendor OUT-flag form is **unverified**, because this driver never sends those flags |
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
- Live TLS acceptance is proven on the TLS-enabled deployment: require, verify-ca, verify-full
  with the deployment CA, client certificate material and missing/wrong-CA rejection are live
  evidence (V8); the trust policy has no plaintext fallback.
- Temporarily unsupported by the current server deployment: cleartext/MD5/SM3 authentication
  (`sys_hba.conf` enables only `scram-sha-256`), the native MySQL backend (`wire_protocol=mysql`,
  no native endpoint), V8R6 evidence, GSS/SSPI channel binding (no Kerberos/SSPI), single-mode
  packaging profiles and a successful read-only `target_session_attrs` selection (no replica).
  The driver fails closed for these forms and keeps any offline proof scoped as such.
- The vendor conveniences the ledger marks `defer` (`*ReturnStatus`, the routine conveniences and
  automatic routine OUT cursor creation) have no counterpart here, so code that uses them does not
  compile instead of misbehaving. Branches inside shipped features that still lack a named test are
  listed as test gaps in the [development plan](go-driver-development.md#83-known-test-gaps-2026-12-31);
  a test gap is not a deferral and does not change a documented contract.
