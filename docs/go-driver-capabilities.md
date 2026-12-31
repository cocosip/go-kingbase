# KingbaseES Go Driver — Capability Matrix

> Status: initial PG-wire scope implemented and tested offline; the operator four-mode and V9-A all-mode packaging profiles are **accepted (scope-limited)** with live TLS acceptance evidenced; the exact build and driver revision of each run live in the acceptance artifacts, not in this matrix; capabilities the current deployment cannot support are marked temporarily unsupported
> Date: 2026-12-31 (TLS live acceptance and V9-A profiles accepted; Go baseline refreshed 2026-12-22)
> Companion documents: [Usage and Configuration](go-driver-usage.md) · [Architecture Design](go-driver-architecture-design.md) · [Development Plan and Progress](go-driver-development.md)

## Reading Guide

- Mode is a server compatibility property. Its exact instance/database scope is release-specific evidence (V14); no unverified DBCOMPATIBILITY syntax is required. The DSN declares/validates semantics, never changes mode.
- wire_protocol=pg is default; mysql is explicit conditional M5. No automatic handshake selection, reconnect or port fallback.
- PG catalog is a qualified server capture; static SDK OID tables are research only. Product identity and supported release capabilities are separate from a PostgreSQL-style kernel version.
- P0/P1 are required for features/profiles included in the release manifest; P1 may use only an explicitly specified safe limitation. P2 may be excluded/deferred with reason; an enabled P2 success claim requires the same applicable proof. V8R6, M5 and deferred COPY/auth extensions are outside the initial PG release until separately accepted.
- Live TLS acceptance is evidenced on the TLS-enabled deployment (2026-12-31): require, verify-ca and verify-full with the CA, client certificate material and missing/wrong-CA rejection pass on all four PG-wire instances, so F-804/F-805 are live accepted and V8 is closed for this deployment. Wrong-host verification and POSIX private-key permission modes remain offline/CI proof. Capabilities the deployment cannot support (cleartext/MD5/SM3 auth, native MySQL, GSS/SSPI, V8R6, single-mode packaging, replica-dependent read-only target selection) are marked temporarily unsupported below.
- offline = unit/replay; live = actual server; both = both required. Impl/offline/live statuses below are independent: todo/pending/pending initially. n/a live means the requirement is offline-only, not that a missing server passed.
- Aggregate live accepted requires all applicable profiles in the release manifest. A blocked/unavailable profile stays pending and cannot be advertised. Tests/provenance live in the progress tracker, with per-profile records in section 17.

DSN parsing, bounded PG-wire framing, a scripted offline peer, the startup exchange with cleartext/MD5/SM3/SCRAM authentication, TLS trust-policy negotiation, simple/extended query-or-exec, server-side prepared statement reuse with drain/retire semantics, type-catalog codecs, transactions, cancel-channel delivery with bounded synchronization, liveness/reset hooks, explicit array scanning and PG-mode generated-ID capture are implemented and tested offline. Live evidence is collected against the operator four-instance and V9-A all-mode packaging deployment over TLS and the per-pair records below name the covering test, so a pair is accepted only with its recorded command and artifact.

## 1. Connection and Configuration

| ID | Capability | Priority | Verification | Notes | Impl | Offline | Live |
|---|---|---|---|---|---|---|---|
| F-101 | DSN parsing: URL and libpq forms | P0 | offline | spaces/quotes/backslashes/empty values; a URL authority carries one `host:port` per element, a query value keeps a literal `+`, and a programmatic `Config` receives the same defaults and validation as a DSN, with an unset `SSLMode` taking `require` rather than plaintext | done | done | n/a |
| F-102 | Driver/runtime allowlist and validation | P0 | offline | Unknown driver keys fail; only listed runtime settings forwarded safely; explicit unsupported P2 options fail | done | done | n/a |
| F-103 | Whole physical Connect timeout | P0 | both | Context/timeout covers DNS through identity, mode, catalog and idle validation; close partial sessions | done | done | accepted |
| F-104 | `application_name` / `fallback_application_name` | P1 | live | verified application-name visibility per backend, not assumed PG SQL on MySQL | done | done | accepted |
| F-105 | TCP keepalive | P2 | offline | `keepalives_idle` maps onto the dialer; `keepalives_interval`/`keepalives_count` fail explicitly as unsupported parameters | done | done | n/a |
| F-106 | Multiple hosts and target_session_attrs | P2 | live | Separate opt-in target-selection policy; no protocol or port fallback. Live 2026-12-31 proves `read-write` on the primary and the `read-only` mismatch rejection (`TestLiveTargetSessionAttrs`); a successful read-only selection is temporarily unsupported without a replica | done | done | accepted |
| F-107 | Environment-variable fallback (`KINGBASE_*`) | P2 | offline | explicit parameters win and are never re-read for a configuration the parser already produced, so the connector path cannot be overridden; names are case-insensitive and aliases that differ only in case are not a conflict | done | done | n/a |
| F-108 | Parameter-name normalization | P0 | offline | lowercase + strip `_`, so `connect_timeout`/`connectTimeout` collapse; canonical `compatibilityMode` (OceanBase-compatible spelling), with `compatibility_mode`/`compatibleMode` and aliases `mode`, `database_mode` accepted | done | done | n/a |
| F-109 | Case-insensitive enum values | P0 | offline | `MYSQL` / `MySQL` / `mysql` equivalent | done | done | n/a |
| F-110 | Values that keep their case | P0 | offline | `user`, `password`, `dbname`, paths, runtime parameter values are not folded | done | done | n/a |
| F-111 | URL percent-decoding | P0 | offline | `app%40tenant` → `app@tenant`, decode before folding | done | done | n/a |
| F-112 | Duplicate parameter semantics | P1 | offline | after folding, the last occurrence wins | done | done | n/a |
| F-113 | Runtime/lexical parameter handling | P1 | both | Allowlist, exact values, safe backend configuration, refresh lexical context or retire | done | done | accepted |
| F-114 | Missing `dbname` defaults to the user name | P1 | offline | libpq convention | done | done | n/a |
| F-115 | Safe session reset before reuse | P0 | both | SessionResetter checkout timing; pinned Conn state; a cleanup ceiling of 5 seconds on top of the checkout context, dirty/poisoned retirement. A statement that changes session state (`SET`/`RESET`, `LISTEN`, cursors, temporary tables, the session advisory-lock functions) marks the connection, and the next checkout restores the session authorization and settings, closes cursors, unlistens, releases session advisory locks, discards plans and drops temporary tables without deallocating prepared statements; state changed inside a server-side function the driver cannot observe is not detected | done | done | accepted |
| F-116 | `Pinger` and `Validator` (connection liveness) | P0 | both | used by `db.Ping` and pool health checks; `Ping` is a zero-argument `SELECT 1` command on the normal send path, and `IsValid` requires a live socket, an idle transaction and no open result/COPY stream | done | done | accepted |
| F-117 | Client encoding | P0 | both | Initially UTF8/UTF-8 only; the server must report `client_encoding`, `DateStyle` and `standard_conforming_strings`, and the values must be UTF8, ISO and `on`; a missing or unsupported report fails the connect; never silently corrupt | done | done | accepted |

## 2. Mode Selection

| ID | Capability | Priority | Verification | Notes | Impl | Offline | Live |
|---|---|---|---|---|---|---|---|
| F-201 | Auto mode from authoritative server evidence | P0 | both | Validated startup/query report; bounded PG candidate chain; native bootstrap separately verified; no bare-name inference | done | done | accepted |
| F-202 | Explicit mode declaration and validation | P0 | both | Check known server conflicts; unavailable discovery records modeVerified=false; no fabricated actualMode | done | done | accepted |
| F-207 | Mode probe failure contract | P0 | both | Auto unknown fails; distinguish empty/missing/permission/timeout; no PG default or catalog-mode guess | done | done | accepted |
| F-208 | Connector mode/protocol pinning | P1 | offline | Protocol fixed by configuration; authoritative mode conflicts fail; no greeting memo | done | done | n/a |
| F-209 | Per-connection state isolation | P0 | offline | concurrent modes with `-race`; no process-global mutable state | done | done | n/a |

## 3. Type Catalog

| ID | Capability | Priority | Verification | Notes | Impl | Offline | Live |
|---|---|---|---|---|---|---|---|
| F-212 | Unknown type/OID handling | P0 | offline | a type the driver has no codec for decodes as `string`/`[]byte`; absent OID has empty DatabaseTypeName; ScanType follows actual text string/binary bytes; malformed frames still error | done | done | n/a |
| F-214 | Qualified registry and fixture provenance | P0 | both | Synthetic/SDK fixtures distinct from actual server captures; live captures include namespace/shape/query/product provenance | done | done | accepted |
| F-215 | Required connect-time qualified catalog | P0 | both | Namespace names, typtype, element/base/length/delimiter/row links before user SQL; bounded capture; no fixed row-count promise | done | done | accepted |
| F-216 | Ambiguous names and user types | P0 | offline | OID plus qualified identity/shape; app.int/year/bit never acquire built-in codecs or select mode | done | done | n/a |
| F-217 | Verified alternate catalog queries | P0 | both | PG full-shape then accepted sys equivalent for missing-object cases; two-column fallback cannot enable required codecs | done | done | accepted |
| F-220 | Qualified profile/catalog validation | P0 | both | Only live-verified required shape rules; year/int markers do not determine mode or create arbitrary conflicts | done | done | accepted |
| F-221 | Bounded protocol/endpoint diagnostics | P0 | offline | Configured transport only; sanitized capped prefix; no zero-wait peek, cross-protocol reconnect, port scan or downgrade | done | done | n/a |
| F-218 | Catalog refresh boundary | P1 | both | New physical connection after type-changing DDL; stale/unknown OIDs safe; no mid-reader reload | done | done | accepted |

## 4. Type Encoding and Decoding

| ID | Capability | Priority | Verification | Notes | Impl | Offline | Live |
|---|---|---|---|---|---|---|---|
| F-301 | Core scalar types | P0 | both | bool/int/float/numeric/text/bytea/date/time/timestamp/interval/uuid/json/xml/inet; standard driver values; text/binary parity for implemented formats; unknown binary remains bytes. Prepared interval results use text unless the server reports `IntervalStyle=postgres`, so the binary canonical spelling cannot disagree with other server styles | done | done | accepted |
| F-302 | Mode-specific codecs | P0 | both | tinyint/smallint/int/bigint/real/float/bit/datetime/year/money/binary/varbinary/nchar/nvarchar/longtext family/blob/uint4/uint8 with verified identity/range and standard values. MySQL tinyint/uint4 int64, uint8 exact text, datetime wall-clock time.Time in both formats, binary/varbinary []byte, nchar/nvarchar string; the MySQL `longtext`/`mediumtext`/`tinytext`/`blob` family is verified live as sys domains over `text`/`bytea`, so it decodes through the validated base link in text and prepared results; SQLServer bit bool and money exact 4-decimal text; MySQL BIT is a bit string and stays exact hex text or raw bytes (no codec is claimed, so it is never a bool); a blob column is a domain over bytea whose output always uses the bytea escape format, which decodeBytea unescapes | done | done | accepted |
| F-303 | Mode semantics at standard value boundary | P0 | both | tinyint range checked then int64 (signed Oracle/MySQL, unsigned SQLServer); SQLServer boolean BIT bool; MySQL BIT stays bit-string text/bytes so NullBool cannot accept it; date time.Time, time text, datetime time.Time in both formats (its binary payload is the same plain wall-clock stamp); smalldatetime binary stays opaque | done | done | accepted |
| F-304 | Array/domain/composite contracts | P1 | both | Validated links; opaque default text; explicit Array Scanner/Valuer for rectangular 1-D/multi-D, empty/NULL arrays and NULL elements; dimensions/lower bounds preserved; bounded recursion | done | done | accepted |
| F-305 | Binary parameters/results and text option | P1 | both | Verified type/format only; disable_prepared_binary_result parity; no unconditional bytea target. A text-format `[]byte` is spelled by its verified target (`\x<hex>` for bytea/blob, `0x<hex>` for the variable-length sys binary/varbinary, raw text otherwise) and falls back to the binary parameter format when no target is known and the bytes are not text-safe (UTF-8 without a NUL byte or a backslash) | done | done | accepted |
| F-306 | Timezone and temporal meaning | P0 | both | Date/wall time distinct from instants; session zone/DST/precision; no implicit shift. Non-PG datetime text and binary are the same plain wall clock (smalldatetime binary stays opaque), PG date/timestamp/timestamptz keep their verified layouts, and a zone-less timestamptz text resolves through the startup-reported session TimeZone with no UTC assumption | done | done | accepted |
| F-307 | Actual uppercase DatabaseTypeName | P1 | both | Backend/catalog name without length; no unified PG relabel; absent OID empty | done | done | accepted |
| F-308 | Honest column metadata | P1 | both | Nullable is always unknown `(true,false)` because RowDescription carries no flag; real ScanType, character lengths for character types only (pg_catalog and the SQLServer-mode sys character families) and precision | done | done | accepted |
| F-309 | YEAR standard value | P1 | both | int64 for validated live forms; malformed/truncated/overflow input rejected by the server domain; MySQL-mode live YYYY/YYYY-MM-DD forms pass through the validated int4 domain link | done | done | accepted |
| F-310 | Numeric/temporal conversion boundaries | P0 | both | Full uint64/decimal/NaN/infinity/zero/BC/precision/negative-time/DST/locale cases; no truncation. MySQL uint4 checks the 32-bit bound and uint8 stays exact text up to 2^64-1. Text float precision follows the server's `extra_float_digits`, which the protocol does not report; the driver does not change it, so exact round-trips need the session default or prepared binary results | done | done | accepted |

## 5. Execution and Binding

| ID | Capability | Priority | Verification | Notes | Impl | Offline | Live |
|---|---|---|---|---|---|---|---|
| F-401 | Simple query and extended protocol | P0 | both | prepared-statement reuse; one-shot extended and server-side prepare with reuse; a cached handle re-parses itself after `DEALLOCATE ALL`/`DISCARD ALL` (a duplicate-name reply keeps the existing server statement) | done | done | accepted |
| F-402 | Placeholder lexer and binding plan | P0 | offline | One style; quotes/backticks/brackets/dollar/comments/operators/settings; repeated/reversed names/indexes expand correctly; PG profile rewrites `:n` positional binds (occurrence order) and `$name` named binds, while compatibility modes pass native `:n`/`@var` through with the server-owned count | done | done | n/a |
| F-403 | Logical NumInput and call validation | P0 | both | Unique names/max contiguous dollar index; the SQLServer profile reports -1 and `bindValues` still rejects a count that disagrees with the logical plan before sending | done | done | accepted |
| F-404 | NamedValue/Valuer/NULL conversion | P1 | both | Preserve wrapper target metadata; nil/Null validity, full uint64 range, Valuer once per logical argument; ordinary Valuers resolve once and the SDK wrappers keep their qualified target until Bind | done | done | accepted |
| F-405 | Qualified target OID inference | P0 | both | Explicit verified target or inference; byte/bool/bytes wrappers cannot hardcode same-named user targets | done | done | accepted |
| F-406 | Multiple results and terminal errors | P1 | both | NextResultSet/early Close drains all trailers; trailing errors preserved before outputs/success | done | done | accepted |
| F-407 | Cancellation and synchronization | P0 | both | PG cancel EOF plus original ReadyForQuery barriers; races/timeout retire; MySQL aborts until control path accepted | done | done | accepted |
| F-408 | Session lexical settings | P0 | both | Verified quote/backslash/question/comment rules; context updates or reject/retire; no stale rewrite cache | done | done | accepted |

## 6. Stored Procedures and OUT Parameters

| ID | Capability | Priority | Verification | Notes | Impl | Offline | Live |
|---|---|---|---|---|---|---|---|
| F-501 | SQLServer fixed routine status | P0 | both | Per accepted invocation; unbound status discarded without failure. The measured listener returns no output result set for the driver's parameterized CALL form, and Exec discards that status while keeping the connection reusable. The driver never sends the vendor's OUT/INOUT Parse flag bits, so this is a property of the accepted form, not a proven absence of the capability | done | done | accepted |
| F-502 | OUT/INOUT assignment | P0 | both | Checked sql.Out conversion after complete results; incomplete/cancelled call has no valid outputs; live direct and prepared CALL assign the single INOUT row in PG/Oracle/MySQL, while SQLServer mode is refused client-side as an unverified form (see F-501) | done | done | accepted |
| F-503 | SQLServer routine-name convenience | P1 | both | Profile-gated parsed qualified identifier; no arbitrary SQL concatenation; the live argument-less bare-name call becomes EXEC in SQLServer mode. The bare name **with arguments** is rejected before sending, because binding happens before the routine rewrite; use `EXEC name $1` instead | done | done | accepted |
| F-504 | Non-SQLServer routine forms | P1 | both | Accepted forms are mode-specific: PG/Oracle/MySQL return the INOUT row for bound parameters, native `:n`/`@var` placeholders pass through, and the listeners reject MySQL `@var` OUT forms with a server error that the driver surfaces (no silent assignment) | done | done | accepted |
| F-505 | OUT tinyint signedness/range | P1 | both | Checked uint8/int8 destinations; NULL/overflow explicit | done | done | accepted |
| F-506 | Refcursor ownership and lifecycle | P1 | both | Pinned session/transaction, explicit fetch/close, multiple cursor and cancellation handling | done | done | accepted |

## 7. Auto-Increment and Sequences

| ID | Capability | Priority | Verification | Notes | Impl | Offline | Live |
|---|---|---|---|---|---|---|---|
| F-601 | Safe opt-in generated identity | P0 | both | Verified one generated integral column on supported single-row INSERT; never RETURNING * or column-one guess. One catalog-resolved RETURNING path serves every compatibility mode, so no mode needs a post-exec connection-scoped read | done | done | accepted |
| F-602 | Generated-ID type/range coverage | P0 | both | Checked exact int64 only; unsigned high-bit/float/nonintegral/ambiguous IDs unavailable or overflow; explicit Query for other values. The accepted generated column families are the PG integers, a numeric identity (integral by construction) and the verified mode integral codecs, and each captured value still has to parse as an exact int64 | done | done | accepted |
| F-603 | Generated tinyint conversion | P0 | both | Apply accepted mode range and exact int64 conversion; a tinyint generated column value is decoded by the mode codec with the signed (Oracle/MySQL) or unsigned (SQLServer) 8-bit range, and its RETURNING text converts to int64 with overflow rejection. Live proof on the four-mode run through `TestLiveMySQLGeneratedID` (tinyint identity) and `TestLiveGeneratedIDInEveryMode` | done | done | accepted |
| F-604 | Unavailable/overflow LastInsertId | P0 | offline | Typed error, not zero; preserve RowsAffected; reject unsafe requested rewrite before executing | done | done | n/a |
| F-605 | Sequence access boundaries | P1 | both | Explicit verified SQL on owning connection; no MAX/last-sequence identity guess; no portable GetSchema promise | done | done | accepted |

## 8. Transactions, COPY, Notifications

| ID | Capability | Priority | Verification | Notes | Impl | Offline | Live |
|---|---|---|---|---|---|---|---|
| F-701 | TxOptions and transaction lifecycle | P0 | both | LevelDefault, four explicit levels, unsupported error, ReadOnly, commit/rollback/cancel recovery; SQLServer mode uses BEGIN/COMMIT/ROLLBACK TRANSACTION because the live listener rejects the bare verbs. The driver transaction retains the BeginTx context and bounds COMMIT with it: cancellation interrupts a blocked commit and retires the session, direct driver Commit with an already-canceled context sends no COMMIT, and Rollback detaches only when its context is already canceled so server cleanup still runs (`TestCommitHonorsTransactionContext`, `TestCommitWithCanceledContextRetiresWithoutSending`, `TestRollbackAfterCanceledContextStillRollsBack`). Context-cancelled COMMIT is offline-proven; the recorded live transaction acceptance predates that path | done | done | accepted |
| F-702 | CopyIn/CopyInSchema text import | P1 | both | Statement-string helpers; Tx.Prepare/Exec/flush/Close; identifiers, NULL/escaping, completion/trailing errors; a `[]byte` value is rejected because the text framing cannot distinguish a literal from a bytea escape; a server-detected error leaves the synchronized connection for the caller's rollback | done | done | accepted |
| F-703 | LISTEN/NOTIFY | P2 | both | Async parsing; bounded 256-message queue, overflow gap/reconnect, no replay, nil gap marker | done | done | accepted |
| F-704 | NOTICE/WARNING callbacks | P2 | both | Default discard; no stderr, same-connection reentrancy forbidden | done | done | accepted |
| F-705 | Binary COPY import | P2 | both | `CopyInBinary(table, columns...)` resolves each target column's storage type through a qualified catalog query (a domain over a base type borrows that base) and encodes values in that representation (header once, per-row field count and lengths, trailer before CopyDone); the mapping covers the verified scalar family, including the mode signed/unsigned `tinyint`, SQL Server `bit`, the SQL Server 100 ns `time`, the session-zoned mode `timestamp` and the plain-wall-clock `datetime`. The SQL Server-compatible `timestamp` identity is `sys.rowversion`, which is opaque and has no encoder; `rowversion` and a SQL Server-mode `sys.timestamp` are refused at prepare together with `numeric`, `interval`, arrays and unknown schemas, and a value that does not fit aborts with CopyFail | done | done | accepted |
| F-706 | COPY output | P2 | both | `COPY ... TO STDOUT` through `QueryContext` returns one `copy` column of protocol chunks (text or binary, payload opaque, `KBCOPY` vendor header); `Exec`, prepared, argumented, multi-statement and server-side `COPY TO file`/`TO PROGRAM` forms fail closed, the file/program form with its own error naming the supported form; early Close drains to ReadyForQuery | done | done | accepted |
| F-707 | Raw COPY streams | P2 | both | `CopyInRaw`/`CopyInRawBinary` (+ schema variants) emit `COPY ... FROM STDIN WITH (FORMAT ...)`; an explicit FORMAT (`FORMAT word`, `FORMAT 'word'`, `FORMAT "word"` or the legacy `WITH CSV`/`WITH BINARY`) makes each Exec one payload chunk forwarded unchanged (caller owns framing and the vendor header), row-framed mode still rejects binary, a non-`STDIN` source or an unknown format name fails before the statement is sent; no backup/CDC/cross-version promise | done | done | accepted |
| F-708 | Commit reports a server-side rollback | P0 | both | The server answers COMMIT inside an aborted transaction with a ROLLBACK completion tag; that is reported as `ErrTransactionRolledBack` instead of success, because telling a caller its writes are durable when they were discarded is a data-loss report. `TestCommitRolledBackTransactionReportsError`; live `TestLiveCommitRolledBackTransactionReportsError` forces a statement-aborted transaction on pg/oracle/mysql. SQLServer mode keeps a failed statement's transaction active, so the ROLLBACK-tag path is not applicable there | done | done | accepted |
| F-709 | Result format agreed between direct and prepared statements | P0 | both | A prepared result asks for binary only for a column whose binary layout the driver has proven, so `Query` and `Prepare`+`Query` return the same Go type (measured: `macaddr` and `_int4` were `string` direct and `[]uint8` prepared). The vendor driver draws the same line from a fixed OID allowlist. `TestArrayPreparedResultFormatContract`, `TestPreparedStatementRoundTrip`; live-verified | done | done | accepted |

## 9. Authentication and Security

| ID | Capability | Priority | Verification | Notes | Impl | Offline | Live |
|---|---|---|---|---|---|---|---|
| F-801 | Cleartext and MD5 auth | P0 | both | Only accepted server request forms; offline transcripts plus per-profile live proof. Live state is temporarily unsupported by the current deployment (`sys_hba.conf` enables only `scram-sha-256`); the implementation stays offline-proven | done | done | pending |
| F-802 | SCRAM-SHA-256 auth | P0 | both | Signature/nonce/iterations/salt/attribute limits and negative vectors | done | done | accepted |
| F-803 | SM3 password auth | P0 | both | Exact evidenced method; does not imply cryptographic TLS or arbitrary variants. Live state is temporarily unsupported by the current deployment (`sys_hba.conf` enables only `scram-sha-256`); the implementation stays offline-proven | done | done | pending |
| F-804 | Explicit TLS trust policy | P0 | both | require plus configured existing root verifies CA; verify-ca/full; no downgrade; explicit missing files fail. Live 2026-12-31: require/verify-ca/verify-full with CA, missing root and untrusted CA rejection on all four instances (`TestLiveTLSModes`, `TestLiveTLSRejectsBadTrust`); wrong-host verification stays offline | done | done | accepted |
| F-805 | Private-key/certificate handling | P1 | both | Strict POSIX private-key permissions only; readable public certs accepted; Windows cases separate. Live 2026-12-31 loads client certificate/key material over verify-full (`TestLiveTLSModes`); POSIX permission branches stay offline/CI | done | done | accepted |
| F-806 | Additional auth/security extensions | P2 | both | GSS/SSPI/SCRAM-PLUS etc temporarily unsupported by the current deployment (no Kerberos/SSPI infrastructure) and deferred by T-059; unsupported form fails; no downgrade | todo | pending | pending |

## 10. Errors and Diagnostics

| ID | Capability | Priority | Verification | Notes | Impl | Offline | Live |
|---|---|---|---|---|---|---|---|
| F-901 | Full mapping of server error fields | P0 | both | `errors.As` | done | done | accepted |
| F-902 | Error/operation classification | P1 | offline | Execution uncertainty separate from retry safety; redacted config/protocol/catalog/cancel errors | done | done | n/a |
| F-903 | Safe retirement without duplicate execution | P0 | both | After possible execution mark invalid without ErrBadConn matching; only retry-safe boundaries may signal ErrBadConn. A row `Exec` on an already failed COPY stream is reported as `*UncertainError`, because earlier rows may have reached the server and the connection is retired | done | done | accepted |
| F-1001 | Verified connection diagnostics | P1 | both | Configured/observed mode/protocol, source/verification, raw kernel/product release and capability profile; documented accessor | done | done | accepted |
| F-1002 | Public API migration ledger/examples | P1 | offline | Keep/replace/defer official helpers and options; compiling examples required after implementation | done | done | n/a |

## 11. Quality Assurance

| ID | Capability | Priority | Verification | Notes | Impl | Offline | Live |
|---|---|---|---|---|---|---|---|
| F-1101 | Unit/contract suite | P0 | offline | Coverage floor at least 90 percent on the combined `./...` profile plus named risk tests; percentage alone is not acceptance. The profile also counts the example programs and the test-only peer harness, which have no meaningful tests, so the product packages alone measure higher (root 98.9% on the 2026-12-31 revision, 93.2% combined; wire 100%, auth 98.1%, sm3 97.5%). The branches measured without a named case are recorded as test gaps in [plan section 8.3](go-driver-development.md#83-known-test-gaps-2026-12-31), not as acceptance claims | done | done | n/a |
| F-1102 | Fake-server/failure suite | P0 | offline | Fragmentation, sizes/counts/EOF, auth faults, async rows, trailing errors, reset/cancel/retry races | done | done | n/a |
| F-1103 | Scoped real-server profile matrix | P0 | live | V9 profiles first; exact accepted edition/release/mode/wire; unavailable profile pending, V8R6 later | done | done | accepted |
| F-1104 | Concurrency tests | P0 | both | multiple modes interleaved + `-race` | done | done | accepted |
| F-1105 | Performance baseline | P2 | live | Actual single-row/COPY workloads measured on the deployment (`TestLivePerformanceBaseline`, opt-in `KINGBASE_TEST_PERF=1`, log-only with `perf-<mode>.json`); explicitly deferrable outside release blockers | done | done | accepted |
| F-1106 | Repository lint rules | P0 | offline | Run existing .golangci.yml once product module exists | done | done | n/a |
| F-1107 | Toolchain/platform/package release contract | P0 | offline | Go 1.27.0; module github.com/cocosip/go-kingbase from Git origin; Apache-2.0; all six release targets (linux/windows/darwin × amd64/arm64) cross-compile and vet clean, CI runs the ubuntu/windows/macOS-arm64 hosted images plus the arm64 Linux image on Go 1.27.x; stdlib-only core; package smoke checks at T-051/T-053, and an external module consumes the package through `go doc`/`go vet` | done | done | n/a |

## 12. MySQL Transport Backend (conditional)

For deployments whose native MySQL endpoint is established by V12/V15 (Architecture Appendix C). Packaging and compatibility names do not prove listener availability. Selected only by explicit wire_protocol=mysql; excluded from initial PG release.

The current V9R1C010 all-mode deployment exposes PG-derived listeners on all four
modes only (no native MySQL endpoint), so F-241–F-249 are **temporarily
unsupported** in this environment and stay `todo/pending/pending`; the offline
configuration rejection F-240 remains shipped.

| ID | Capability | Priority | Verification | Notes | Impl | Offline | Live |
|---|---|---|---|---|---|---|---|
| F-240 | Explicit transport selection | P1 | offline | wire_protocol=mysql only; default pg; no auto/peek/reconnect; unsupported backend clear error | done | done | n/a |
| F-241 | MySQL handshake/capability negotiation | P1 | both | Implemented flags only; multi-results and PS multi-results separate; charset, AuthSwitch/MoreData, bounded header | todo | pending | pending |
| F-242 | MySQL auth plugins | P1 | both | Verified native/caching_sha2 paths; protected full auth, no downgrade or unverified key retrieval | todo | pending | pending |
| F-243 | MySQL in-band TLS | P1 | both | Independent SSLRequest/handshake/trust acceptance; same configured CA policy, no plaintext fallback | todo | pending | pending |
| F-244 | Native prepared query/binding | P1 | both | COM_QUERY/PREPARE/EXECUTE/CLOSE; SQL plus expanded/reordered argument plan; no interpolation | todo | pending | pending |
| F-245 | Native result/state parsing | P1 | both | Text/binary NULL/unsigned flags; negotiated EOF/OK; all results/status/warnings before reuse | todo | pending | pending |
| F-246 | Native column metadata/codecs | P1 | both | Actual uppercase MySQL types; standard values, exact numerics/temporals; byte/char units | todo | pending | pending |
| F-247 | Verified native bootstrap | P1 | both | No PG catalog; independently verify identity/mode/encoding; conflict fails, not metadata warning | todo | pending | pending |
| F-248 | Native packet framing and budgets | P1 | both | 0xffffff continuation/empty terminator; split headers, sequence/wrap, length/allocation/EOF limits | todo | pending | pending |
| F-249 | Native lifecycle/reset/transaction/cancel | P1 | both | Accepted status/idle/reset/handles; initially cancellation aborts; uncertain completion never retries | todo | pending | pending |

## 13. Live Verification Requirements

The [V1–V19 evidence ledger](go-driver-development.md#5-live-verification) records the 2026-11-25, 2026-11-26 and 2026-12-31 four-mode runs: V1–V6, V8–V10, V12, V14 and V16–V19 are evidenced on this deployment, V7 is evidenced for the enabled method set (only SCRAM is enabled; cleartext/MD5/SM3 are temporarily unsupported by the server configuration), and V11/V13/V15 remain later-scope items. The operator four-instance and V9-A all-mode packaging profiles are accepted as recorded in section 17; live TLS acceptance covered require/verify-ca/verify-full with CA, client material and missing/wrong-CA rejection, while wrong-host verification and POSIX key permission modes stay offline/CI proof. Not-applicable is allowed only for a named excluded profile/feature with reason, never lack of infrastructure. V11/V13 apply to later V8 scope; V15 and native cases of V8/V19 apply when M5 enters the release manifest. Authentication/COPY/notification cases follow enabled features; unsupported extensions remain unclaimed.

| ID | Item | Required evidence | Blocks |
|---|---|---|---|
| V1 | Authoritative mode discovery per scoped V9 mode/edition | Capture startup/query values, ordinary-role permissions, empty/unknown/conflicting results; no type-marker fallback | F-201, F-202, F-207, F-220 |
| V2 | Qualified catalog shape and access | Capture exact PG/sys query objects, namespace names, shape/link fields and errors as ordinary role; two-column data cannot pass | F-215, F-216, F-217, F-307 |
| V3 | Actual catalog fixture provenance | Record server product/edition/mode/protocol/query/time and raw shape; compare registry; keep SDK constants separate | F-214, F-215 |
| V4 | Verified qualified built-ins | Check required namespace/name/shape, same-named app types and ambiguous candidates; absence is not a mode switch | F-212, F-216, F-220, F-302 |
| V5 | Routine/OUT/refcursor matrix | Mode plus invocation plus wire; source examples/paths, scalar/NULL/INOUT/status/multiple results/trailing errors/cursor owner cleanup | F-501, F-502, F-503, F-504, F-505, F-506 |
| V6 | Generated identities and explicit sequences | Non-first identity, ambiguous/missing identity, existing RETURNING, multirow/CTE/conflict rejection before execution, int64 overflow, sequence ownership | F-601, F-602, F-603, F-604, F-605 |
| V7 | Every enabled PG auth method | Cleartext/MD5/SCRAM/SM3 transcripts and server identity; unsupported variants explicit; no downgrade | F-801, F-802, F-803 |
| V8 | TLS trust/material/platform matrix | Each sslmode, configured CA with require, missing CA, wrong host, public cert/private-key permissions; native MySQL separately | F-804, F-805, F-243 |
| V9 | Text COPY and asynchronous delivery | Prepare/Exec/flush/Close errors, NULL/escaping, cancel/tx state; notifications during reading, queue overflow/reconnect gaps | F-702, F-703, F-704 |
| V10 | YEAR/binary format conventions | Actual type formats by qualified profile; full syntax, 0x/no-prefix cases, binary/text equivalence | F-309, F-303, F-305 |
| V11 | V8R6 profile acceptance (later scope) | Exact sub-release, modes, auth/handshake/identity/catalog; do not inherit V9 coverage | F-201, F-215, F-1103 |
| V12 | Actual deployed protocol listeners | Administrator-confirmed endpoint/configuration plus positive client handshake; no fixed-port/packaging assumption or driver port scan | F-221, F-240 |
| V13 | Legacy compatible_level meaning (later scope) | Version-specific official docs and observed values; do not require two differently aged GUCs on one release | F-201, F-408 |
| V14 | Mode storage scope and immutability | Read release-specific official initialization docs/pg_settings context and target connection reports; no assumed DBCOMPATIBILITY DDL | F-201, F-202, F-220 |
| V15 | Native MySQL backend profile | Independently establish bootstrap SQL/identity/mode, auth/TLS, prepared/binary rows, identities/errors, capabilities/framing and endpoint families | F-240–F-249 |
| V16 | Product identity and whole initialization budget | Verify bounded version query/raw release parsing; fast auth then stalled mode/catalog, partial init and deadline cleanup | F-103, F-1001 |
| V17 | Catalog lifecycle after DDL/pool reuse | New/drop/changed type OIDs, stale pooled snapshot, safe opaque fallback, explicit drain/close/reopen, no mid-reader query | F-214, F-218 |
| V18 | Scalar/temporal/lexical boundary acceptance | Exact numeric/uint64/decimal/money, zero/infinite/BC/duration/DST, encoding and session quote/question/comment settings | F-117, F-301, F-302, F-304, F-306, F-310, F-408 |
| V19 | Session/transaction/cancel recovery | Pinned state, runtime/application settings, reset coverage/handles, read-only/default/unsupported levels, close/drain/trailing errors/cancel races; native backend independently | F-104, F-113, F-115, F-116, F-401, F-406, F-407, F-506, F-701, F-249 |

## 14. Non-Goals and Explicit Deferrals

- A second connection pool, ORM/provider, SQL dialect translation and database administration are outside this driver. database/sql integration remains required.
- No built-in product OID table, arbitrary business-SQL translation or automatic protocol/port fallback.
- V8R6 is later scope; native MySQL is conditional M5. Neither is advertised by passing V9 PG tests.
- GSS/SSPI channel binding (F-806) and the native MySQL backend (M5) stay outside the initial PG release. LISTEN/NOTIFY, keepalive, multi-host, environment fallback and the opt-in benchmark are P2 features that ship with the Live states their section 17 records list, and none of them blocks the release.
- Compression, LOCAL INFILE, multi-statement execution, unverified long-data streaming and control-query cancellation are not enabled on native MySQL.
- A separate EF provider is future work, not a Go driver acceptance requirement. No ADO.NET-specific APIs are mechanically copied.
- Test gaps inside shipped features are not deferrals and not live-proof gaps: they are recorded with their reason in the [development plan section 8.3](go-driver-development.md#83-known-test-gaps-2026-12-31).

## 15. Delivery Milestones

| Milestone | Exit criteria |
|---|---|
| M0 skeleton | Offline DSN/auth/query/core value/failure replay works; no live support claim |
| M1 catalog layer | Qualified registry and hostile/real-provenance fixture logic passes offline; live catalog proof remains M3 |
| M2 mode behaviour | Scoped types/binding/routines/identity/transactions/COPY pass named offline cases; no pending-live item is called accepted |
| M3 live acceptance | Every included feature has required proof on each manifest V9 profile; P0/P1 cannot be deferred within scope; enabled P2 needs the same proof; applicable V1–V19 closed, missing evidence blocks, excluded-profile N/A has reason |
| M4 release quality | Scoped F-1101/F-1102/F-1103/F-1104/F-1106/F-1107 and migration/examples pass; O1/O7 closed; P2 baseline/other deferrals explicit, never silently required or passed |
| M5 MySQL transport (conditional) | F-240–F-249 implemented/offline/live accepted per native manifest; V12/V15/V19 closed, O6 resolved; cannot borrow PG acceptance |

## 16. Requirement Traceability

| Requirement | Capabilities |
|---|---|
| V9 all-mode and actual single-mode profiles | F-201, F-202, F-214, F-215, F-220, F-302, F-1103 |
| Explicit compatibility declaration and transport | F-101, F-102, F-202, F-221, F-240 |
| Server identity and no manual OID-version selection | F-1001, F-214, F-215, F-216, F-218 |
| Case-insensitive DSN without value corruption | F-108–F-112 |
| Shared mode-safe internals and pool lifecycle | F-115, F-208, F-209, F-303, F-903 |
| Exact values, binding, routine/cursor and identities | F-301–F-310, F-402–F-408, F-501–F-506, F-601–F-605 |
| Native MySQL when independently accepted | F-240–F-249, V12, V15, V19 |
| V8R6 later, separate manifest | F-1103, V11, V13 |
| Migration and release evidence | F-1002, F-1101–F-1107 |

Ranges above denote existing IDs in that interval, not invented capabilities. Every concrete feature has at least one T-task owner in the progress tracker.

## 17. Release Profiles and Evidence Records

These are requested target profiles, not a support list. Exact product/edition/release must replace TBD before acceptance; if a combination does not exist, document evidence and explicitly exclude it instead of manufacturing a Cartesian-product result. Changing scope must update all three documents and the public support list; untested targets cannot disappear merely to turn M3 green.

| Profile | Requested deployment/mode | Wire | Release scope | Exact product/build | Acceptance |
|---|---|---|---|---|---|
| V9-OPERATOR-4M | operator deployment: one V9 installation, four instances (pg/oracle/mysql/sqlserver) | pg | first-release target | recorded per run in `evidence-<mode>.json` (`version()`/`server_version` plus the driver revision); the driver gates on nothing here | **accepted (scope-limited)**; re-verified 2026-12-31 over `sslmode=verify-full` (pg 62/8, oracle 53/17, mysql 56/14, sqlserver 55/15 passed/skipped, zero failures; artifacts `live/artifacts/operator-<mode>/`) |
| V9-A-PG | all-mode packaging initialized as PG | pg | first-release target | KingbaseES V009R001C010 all-mode package, PG-mode instance; exact revision in artifacts | **accepted (scope-limited)** 2026-12-31 over `sslmode=verify-full` (pg 62/8 passed/skipped, zero failures; artifacts `live/artifacts/pg/`) |
| V9-A-ORA | all-mode packaging initialized as Oracle | pg | first-release target | KingbaseES V009R001C010 all-mode package, Oracle-mode instance; exact revision in artifacts | **accepted (scope-limited)** 2026-12-31 over `sslmode=verify-full` (oracle 53/17 passed/skipped, zero failures; artifacts `live/artifacts/oracle/`) |
| V9-A-MY | all-mode packaging initialized as MySQL | pg | first-release target | KingbaseES V009R001C010 all-mode package, MySQL-mode instance; exact revision in artifacts | **accepted (scope-limited)** 2026-12-31 over `sslmode=verify-full` (mysql 56/14 passed/skipped, zero failures; artifacts `live/artifacts/mysql/`) |
| V9-A-SQL | all-mode packaging initialized as SQLServer | pg | first-release target | KingbaseES V009R001C010 all-mode package, SQLServer-mode instance; exact revision in artifacts | **accepted (scope-limited)** 2026-12-31 over `sslmode=verify-full` (sqlserver 55/15 passed/skipped, zero failures; artifacts `live/artifacts/sqlserver/`) |
| V9-S-ORA | actual Oracle single-mode packaging | pg | first-release target if confirmed available | TBD | **temporarily unsupported**: the deployment uses the all-mode package only; no single-mode packaging instance is available |
| V9-S-MY | actual MySQL single-mode packaging | pg | first-release target if confirmed available | TBD | **temporarily unsupported**: the deployment uses the all-mode package only; no single-mode packaging instance is available |
| V9-S-SQL | actual SQLServer single-mode packaging | pg | first-release target if confirmed available | TBD | **temporarily unsupported**: the deployment uses the all-mode package only; no single-mode packaging instance is available |
| V8-LATER | concrete V8R6 build/mode to be selected | pg | later, excluded initially | TBD | **temporarily unsupported**: later scope, excluded initially |
| MYSQL-M5 | each confirmed native-endpoint family separately | mysql | conditional, excluded initially | TBD | **temporarily unsupported**: all four modes expose PG-derived wire; no native MySQL endpoint exists on this deployment |

For every scoped (feature,profile) pair with live/both verification, the default was pending; the
override records below carry the accepted set. Each record names the profile, the covering live
test, the artifact (`live/artifacts/<mode>/`, local and gitignored), the capture time
(recorded in the artifact), the driver revision recorded in each artifact and the role (`system` for the suite, plus a
temporary ordinary login for the V2 capture). Aggregate Live is accepted for this profile only
under the scope limits recorded in the [live acceptance record](go-driver-development.md#96-scope-limits).

The deployment provides one V9R1C010 all-mode installation with four PG-wire instances and TLS
enabled (`sslmode=verify-full` with the deployment CA). It does not provide additionally enabled auth
methods (`sys_hba.conf` is SCRAM-only), a replica/standby, a native MySQL endpoint, GSS/SSPI
infrastructure, V8R6 or single-mode packaging. The pending Live rows below (F-801, F-803, F-243,
F-241–F-242, F-244–F-249, F-806) and the `V9-S-*`/`MYSQL-M5` profile rows are **temporarily
unsupported** for this environment and keep their recorded `pending` states;
[development plan section 8.1](go-driver-development.md#81-verification-environment-availability-2026-12-31)
records each environment-blocked proof.

| Feature(s) | Covering live test(s) | Profiles |
|---|---|---|
| F-201, F-202, F-207 | `TestLiveSmoke`, `TestLiveExplicitModeConflict`, `TestLiveCatalogAndBuiltins` | all four |
| F-103, F-116, F-221, F-1001 | `TestLiveSmoke` (connect under budget, `Ping`, wire report, identity) | all four |
| F-104 | `TestLiveApplicationName`, `TestLiveFallbackApplicationName` | all four |
| F-113 | `TestLiveRuntimeParameterForwarding` | all four |
| F-117 | `TestLiveSmoke` (startup encoding verification must pass for any connection) | all four |
| F-214, F-215, F-216, F-217, F-220, F-307 | `TestLiveEvidenceMatrix`, `TestLiveCatalogBuiltinShapes`, `TestLiveCatalogAndBuiltins`, `TestLiveOrdinaryRoleCatalog` | all four |
| F-218 | `TestLiveCatalogChangedOID`, `TestLiveCatalogPoolReuse`, `TestLiveCatalogLifecycle` | all four for the refreshed-OID probes; lifecycle probe on pg |
| F-301, F-306, F-310 | `TestLiveBoundaryValues`, `TestLiveTimezoneAndDST`, `TestLiveEvidenceMatrix` boundary map, `TestLiveIntervalStyleDirectPreparedParity` | boundary map all four; the two focused probes on pg; interval parity on all four |
| F-302, F-303, F-305, F-309 | `TestLiveModeTypeCodecs`, `TestLiveBinaryParameters`, `TestLiveMySQLLongtextFamily` (sys text-domain family, direct and prepared) | all four; the longtext family probe is mysql |
| F-304 | `TestLiveArraysAndBinaryPrepared` | pg/oracle/mysql; the SQLServer listener rejects the PG `ARRAY[]` literal (recorded) |
| F-308 | `TestLiveColumnMetadata`, `TestLiveSQLServerColumnTypeLength` (DDL-created sys character columns; passed in sqlserver mode on 2026-12-03) | all four; the DDL probe is sqlserver |
| F-401, F-403, F-404, F-408 | `TestLiveSmoke`, `TestLiveTransactionPreparedAndNamed`, `TestLiveNumInputSQLServer`, `TestLiveModePlaceholderAndQuoting`, `TestLiveManyParameters` (200 explicit binds), `TestLiveUnicodeIdentifiers` (multibyte quoted identifier and value), `TestLivePreparedRepreparesAfterDeallocateAll` | all four |
| F-405 | `TestLiveBinaryParameters`, `TestLiveByteaTextParameter` (bytea/blob/varbinary payloads without a cast) | all four |
| F-406 | `TestLiveMultipleResultSets` | all four |
| F-407 | `TestLiveCancelAndRecovery` | all four |
| F-501, F-502, F-504, F-505 | `TestLiveRoutineOutAssignment`, `TestLiveRoutineExecDiscardsStatus`, `TestLiveSQLServerRoutineOutUnsupported` | OUT assignment pg/oracle/mysql; the SQLServer limitation is measured |
| F-503 | `TestLiveSQLServerRoutineConvenience` | sqlserver |
| F-506 | `TestLiveCopyInAndCursor` | pg (cursor probe); COPY checks in all four |
| F-601, F-602, F-603 | `TestLiveGeneratedID`, `TestLiveMySQLGeneratedID` | pg and mysql forms |
| F-605 | `TestLiveSequenceOwnership` | all four |
| F-701 | `TestLiveTransactionOptions`, `TestLiveReadOnlyTransactionEnforcement`, `TestLiveTransactionPreparedAndNamed` | all four |
| F-702 | `TestLiveCopyInAndCursor`, `TestLiveLargePayloadRoundTrip` (20-row × 128 KiB batch beyond the flush buffer, 1.8 MiB text and 1 MiB bytea parameter round trip), `TestLiveCopyInServerErrorKeepsTransaction` | all four |
| F-703 | `TestLiveListenerNotification` | pg |
| F-704 | `TestLiveNoticeHandler` | all four |
| F-709 | `TestLiveBoundaryValues`, `TestLiveModeTypeCodecs` (direct and prepared results compared per mode) | all four |
| F-801 / F-803 | none | pending — temporarily unsupported: the current server enables only `scram-sha-256` |
| F-802 | every live connection authenticated with `scram-sha-256` | all four (enabled method set) |
| F-804 | `TestLiveTLSModes` (require, verify-ca, verify-full with CA, client material, disable), `TestLiveTLSRejectsBadTrust` (missing root, untrusted CA) | all four |
| F-805 | `TestLiveTLSModes` client-certificate subtest; POSIX private-key permission branches stay offline/CI | all four (client material); offline/CI permissions |
| F-243 | offline only | pending — temporarily unsupported: native MySQL endpoint absent (M5) |
| F-901, F-903 | `TestLiveServerErrorFields`, `TestLiveBackendTerminationRecovery` (server-side kill: next command fails, no replay, fresh connection works) | all four |
| F-708 | `TestLiveCommitRolledBackTransactionReportsError` (a failed statement aborts the transaction, COMMIT returns `ErrTransactionRolledBack`, the connection stays usable) | pg/oracle/mysql; SQLServer mode keeps the transaction active after a statement error and does not return a ROLLBACK completion |
| F-1104 | `TestLiveCrossModeConcurrency` (two DSNs, `-race`, 8 workers per pool), `TestLivePoolConcurrency` (four-connection pool, 8 workers × 20 queries) | the recorded runs covered pg+oracle, pg+mysql and mysql+sqlserver |
| F-706 | `TestLiveCopyOut` (chunk stream, `KBCOPY` binary header, error recovery, `Exec` rejection) | all four |
| F-115 | `TestLiveCheckoutResetRollsBackTransaction` (pinned `Conn` reset before reuse), `TestLiveCheckoutResetRestoresSessionState` (a pooled `SET search_path` is gone before the next checkout) | all four |
| F-1103 | the recorded four-mode acceptance command and its `evidence-<mode>.json` artifacts | all four |
| F-707 | `TestLiveCopyInRawRoundTrip` (COPY OUT payload re-imported verbatim, text and binary, malformed payload aborts) | all four |
| F-705 | `TestLiveCopyInBinaryTyped` (typed rows read back per column, NULL row, prepare-time rejection, out-of-range abort), `TestLiveCopyInBinaryScalarTypes` (uuid/json/jsonb/timestamp/time; SQL Server `datetime` for `rowversion`), `TestLiveCopyInBinaryModeTypes` (signed/unsigned tinyint, bit, datetime), `TestLiveSQLServerRowversionIsOpaque` (a real `rowversion` column is refused at prepare) | all four; the rowversion probe is sqlserver |
| F-106 | `TestLiveMultiHostFailover` (unresolvable first candidate, all-failing aggregate), `TestLiveTargetSessionAttrs` (read-write accepted, read-only rejected on the primary) | all four; a successful read-only target selection is temporarily unsupported without a replica |
| F-1105 | `TestLivePerformanceBaseline` (`KINGBASE_TEST_PERF=1`, log-only) | all four |

Live states that stay pending for this profile, with the reason:

| Feature | Reason |
|---|---|
| F-801, F-803 (cleartext/MD5, SM3) | temporarily unsupported by the current deployment: `sys_hba.conf` enables only `scram-sha-256`; implemented and replayed offline |
| F-806 (GSS/SSPI/channel binding) | temporarily unsupported: the deployment has no Kerberos/SSPI infrastructure; formally deferred by T-059 |
| F-241–F-242, F-244–F-249 (native MySQL) | temporarily unsupported: all four modes use the PG-derived protocol, no native MySQL endpoint; conditional M5 scope, nothing claimed from PG-wire evidence |
| F-243 (native MySQL TLS) | temporarily unsupported: native MySQL backend absent (M5) |
