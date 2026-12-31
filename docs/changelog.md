# Changelog

Notable changes to `github.com/cocosip/go-kingbase`. Releases are git tags on
the module root, so a consumer pins one with `go get
github.com/cocosip/go-kingbase@<version>`.

## v0.4.0 — 2026-12-31

### Added

- **Live TLS acceptance.** The live suite gained `TestLiveTLSModes` (require,
  verify-ca, verify-full with the deployment CA, client certificate material and
  plaintext `disable`), `TestLiveTLSRejectsBadTrust` (missing root and untrusted
  CA fail closed) and `TestLiveTargetSessionAttrs` (read-write accepted,
  read-only rejected on the primary). The evidence matrix now records the
  verified Full trust path and the server's `pg_stat_ssl` result.
- **PG-mode vendor-compatible placeholders.** The PG profile rewrites `:n`
  positional binds (occurrence order) and `$name` named binds; compatibility
  modes keep their server-native `:n`/`@var` pass-through.
- **Offline regression cases** for re-prepare failures after
  `DEALLOCATE ALL`/`DISCARD ALL`, COPY option escape errors and upper/lowercase
  hex digits, OUT destination variants, result-drain uncertainty and session
  tokenizer edge cases.

### Changed

- **TLS acceptance and server capability status.** Live TLS is now proven on the
  TLS-enabled V9R1C010 deployment: `F-804`/`F-805` live states move to accepted,
  V8 is evidenced and O8 is closed for this deployment. The all-mode packaging
  profiles `V9-A-PG`/`V9-A-ORA`/`V9-A-MY`/`V9-A-SQL` are accepted from the
  2026-12-31 four-mode run over `sslmode=verify-full`.
- Capabilities the current deployment cannot support are marked temporarily
  unsupported: cleartext/MD5/SM3 authentication (SCRAM-only `sys_hba.conf`),
  native MySQL transport, V8R6, GSS/SSPI, single-mode packaging profiles and a
  successful read-only `target_session_attrs` selection (no replica).

### Documentation

- Status, verification and coverage records refreshed from the measured run:
  live suite 70 probes per mode (pg 62/8, oracle 53/17, mysql 56/14,
  sqlserver 55/15 passed/skipped, zero failures); offline suite 722 tests,
  combined coverage 93.2% (root 98.9%, wire 100%, auth 98.1%, sm3 97.5%).

## v0.3.0 — 2026-12-22

### Fixed

- **COPY completion errors are no longer masked by stream-state errors.** When
  the completion reader observed a malformed or missing completion, an invalid
  `ReadyForQuery` status, or the server ending the stream before the next row
  call, that call could return "COPY stream already failed" or "COPY statement
  is closed" instead of the recorded completion error. It now waits for and
  reports the completion result (including retiring the connection). Covered by
  `TestCopyCovReadResultFailures` under `-race`, including repeated runs.

### Changed

- **Go baseline raised to 1.27.0.** `go.mod` now declares `go 1.27.0`, CI and
  CodeQL install Go 1.27.x, and the README, architecture and capability matrix
  record the new baseline. The module remains standard-library only, so
  `go get -t -u` and `go mod tidy` leave no external requirements or `go.sum`.
- **Windows arm64 CI runner removed.** The hosted `windows-11-arm` job is gone;
  arm64 CI coverage remains on Linux (`ubuntu-24.04-arm`), beside the
  `ubuntu-latest`, `windows-latest` and `macos-latest` jobs. The six release
  cross-compile targets are unchanged.

### Documentation

- **Release history and status docs.** The changelog records the release
  history back to `v0.1.0` and is linked from the README; the README now names
  the `v0.3` release series, and the architecture and capability document dates
  are refreshed for the 1.27.0 baseline.

## v0.2.1 — 2026-12-17

### Fixed

- **COMMIT is bounded by the transaction context.** `BeginTx` retains its
  context on the driver transaction and `COMMIT` runs under it, so cancellation
  or deadline expiry interrupts a blocked commit and retires the connection,
  whose outcome is then uncertain. An already-canceled context sends no
  `COMMIT` and retires the connection; through `database/sql`, `Tx.Commit`
  returns the context error before calling the driver. `Rollback` still
  attempts server cleanup when the transaction context is already canceled.
  Covered by `TestCommitHonorsTransactionContext`,
  `TestCommitWithCanceledContextRetiresWithoutSending` and
  `TestRollbackAfterCanceledContextStillRollsBack`.

### Changed

- **Canonical compatibility-mode DSN key is `compatibilityMode`.** The README,
  usage guide, architecture and capability matrix now use the
  OceanBase-compatible `compatibilityMode` spelling; `compatibility_mode`,
  `compatibleMode`, `mode` and `database_mode` remain equivalent aliases. This
  is a naming/documentation change only: lookup already folds case and ignores
  underscores.
- **LF line endings for module files.** `.gitattributes` enforces LF checkout
  for text files, with explicit rules for Go module files (`go.mod`/`go.sum`),
  so line endings and `go mod tidy -diff` stay stable on Windows.

### Documentation

- **DSN configuration reference.** The README gained a DSN configuration section
  and the usage guide documents URL and libpq `key=value` forms, escaping,
  precedence, every supported parameter with its values, defaults and
  validation, TLS trust policies, host/port list pairing and
  `target_session_attrs`, `KINGBASE_*` environment fallback, and programmatic
  `Config`/`NewConnector` usage.

## v0.2.0 — 2026-12-15

Released from the tree that passed the recorded 2026-12-15 four-mode live
acceptance run (67 probes per mode: pg 59 passed / 8 skipped, oracle 50 / 17,
mysql 53 / 14, sqlserver 52 / 15; zero failures, with the opt-in performance
baseline skipped). The release closes audit gaps in pooled-session reset, COPY
and startup validation, hardens wire, query and COPY input handling, re-parses
prepared statements after a caller's `DEALLOCATE ALL`/`DISCARD ALL`, and raises
the CI coverage floor to 90%.

### Fixed

- **Pooled sessions reset the state the driver can observe.** Before a pooled
  connection is handed to the next user, an open or failed transaction is
  rolled back. A connection that sent a state-changing statement
  (`SET`/`RESET`, `LISTEN`/`UNLISTEN`, cursor/`PREPARE`/`DEALLOCATE`/`CLOSE`,
  temporary-table forms, session advisory-lock functions including
  `pg_try_advisory_lock*`) runs a baseline reset that restores session
  authorization and settings, closes cursors, clears LISTEN registrations,
  releases session advisory locks, discards plans and drops temporary tables,
  without deallocating prepared statements. State changed inside a server-side
  function is not observable and is not detected. Covered by
  `TestResetSessionRestoresDirtySessionState`, `TestSessionStateChangingSQL`
  and live `TestLiveCheckoutResetRestoresSessionState`.
- **Prepared handles survive `DEALLOCATE ALL` and `DISCARD ALL`.** A cached
  `Stmt` re-parses itself on its next use on the same connection; a
  duplicate-name reply (`42P05`) means a failed reset left the old statement in
  place, so the existing handle stays valid. Covered by
  `TestPreparedStatementRepreparesAfterDeallocateAll`,
  `TestPreparedStatementReprepareKeepsExistingStatement` and live
  `TestLivePreparedRepreparesAfterDeallocateAll`.
- **Startup and GUC validation.** A session must report `client_encoding`,
  `DateStyle` and `standard_conforming_strings`; a missing, non-UTF8, non-ISO or
  legacy-values report is rejected at connect, and a mid-session change retires
  the connection. Prepared interval results request binary only when the server
  reports `IntervalStyle=postgres`; other or absent reports keep interval
  results in text so direct and prepared spellings agree, and a mid-session
  change away from `postgres` retires the connection. `extra_float_digits` is
  documented as server-supported but unreported by `ParameterStatus`; lowering
  it can reduce text float precision, so exact round-trips rely on the default
  or prepared binary results. Covered by `TestConnectRequiresEncodingReport`,
  `TestConnectRequiresDateStyleReport`,
  `TestConnectRequiresStandardStringLiteralsReport`,
  `TestIntervalStyleControlsPreparedFormat`,
  `TestIntervalStyleChangeRetiresConnection` and live
  `TestLiveIntervalStyleDirectPreparedParity`.
- **COPY errors and stream ownership.** A server-detected error during COPY IN
  ends copy-in mode with `ReadyForQuery` and keeps the connection synchronized,
  so the caller can still roll back and reuse the session; a row `Exec` on a
  stream that already failed reports `*UncertainError` instead of the
  retry-safe `driver.ErrBadConn`. Server-side `COPY ... TO <file|program>` is
  refused with its own error before send, a COPY combined with another
  statement in one query is refused before any statement runs,
  `rowversion`/SQL Server `sys.timestamp` are rejected as typed binary COPY
  targets, and `IsValid` rejects an open result/COPY stream. COPY option
  parsing also decodes quoted/E-string/octal/hex/Unicode values, stops at a
  top-level `WHERE`, rejects empty, line-break or delimiter-containing `NULL`
  markers and non-UTF8 encodings, and typed binary COPY encoders accept full
  `uint64`/`uint4` ranges and reject out-of-range or zone-less temporals
  instead of saturating. Covered by `TestCopyToFileFailsClosed`,
  `TestCopyDirectionDetection`, `TestCopyInServerErrorKeepsTransaction`,
  `TestCopyInMidStreamServerError`, `TestCopyInCloseAfterServerEndedStream`,
  `TestCopyRejectsMultiStatementBatchBeforeSend`, `TestCopyInBinaryKinds`,
  `TestIsValidRequiresIdleState`, `TestCopyInBinaryTemporal` and live
  `TestLiveCopyInServerErrorKeepsTransaction`.
- **Wire, query and lexer input validation.** NUL query text, unterminated
  string literals, identifiers, comments and dollar-quoted bodies,
  non-contiguous explicit `$n` placeholders and COPY mixed with another
  statement are rejected before sending. Wire decoders reject malformed frames:
  `CopyInResponse` format codes outside 0/1, `Describe`/`Close` kinds outside
  `S`/`P`, negative `Execute` `maxRows`, undefined `RowDescription` format
  codes, oversized lengths and wrapping counts. SCRAM mechanism diagnostics and
  `ParameterStatus` names/values are bounded. Covered by
  `TestStatementTextRejectsNULBeforeSend`,
  `TestPlanPlaceholdersRejectsMissingExplicitIndex`,
  `TestPlanPlaceholdersRejectsUnterminatedLexemes`,
  `TestCopyRejectsMultiStatementBatchBeforeSend`,
  `TestDecodeCopyInResponseMalformed`,
  `TestDecodeDescribeAndExecuteMalformed`, `TestDecodeCloseRoundTrip`,
  `TestSessionParametersAreBounded` and
  `TestConnectSCRAMBoundsOfferedMechanismDiagnostic`.
- **Value and codec boundaries.** PostgreSQL `int2`/`int4` text decoding now
  enforces their 16/32-bit ranges, and `oid`/`xid`/`cid` accept the full
  unsigned 32-bit range as `int64`. Array encoding accepts `uint64` elements
  and refuses timestamps outside the supported year range; binary `timetz`
  rejects the boundary offsets; URL host lists are percent-decoded once; and
  equivalent boolean, timeout and encoding spellings in environment aliases
  compare equal. Covered by `TestArrayValueEncodesScalarKinds`,
  `TestArrayScanTemporalRejectsOutOfRangeYear`,
  `TestTextValueConversionErrors`, `TestTimetzBinaryMatchesText`,
  `TestURLHostListDecodesPercentEscapesOnce` and
  `TestEnvironmentAliasesWithEquivalentValuesAgree`.
- **Listener and notice handling.** A listener's terminal state wakes every
  concurrent `Next` caller. A notice-handler panic on a background reader is
  contained: a `Listener` reports it from `Next` instead of crashing the
  process, while a COPY completion surfaces it as `*UncertainError` and retires
  the connection. Covered by `TestListenerTerminalStateWakesAllWaiters`,
  `TestListenerContainsNoticeHandlerPanic`,
  `TestCopyInNoticeHandlerPanicSurfaces` and
  `TestNoticeHandlerPanicReachesCommandCaller`.
- **Batch and result metadata.** `Exec` reports the final command tag, and a tag
  without a count reports `RowsAffected` as `-1` instead of leaving an earlier
  statement's count in place. `rows.NextResultSet` no longer consumes the next
  result set or retires a healthy connection when an asynchronous notice
  arrives before its `RowDescription`. Covered by
  `TestExecFinalTagWithoutCountReportsUnknownRowsAffected` and
  `TestRowsCovNextResultSetSkipsNoticeBeforeNextSet`.

### Changed

- **Coverage floor raised to 90%.** The offline suite gained branch tests
  across wire frames, COPY, result sets, statements, generated IDs, mode
  discovery, catalog, arrays, encoders, sessions, TLS and listeners, lifting
  the combined `./...` profile from about 77% to about 93%. CI now enforces a
  90% combined floor instead of 70%, and `goconst` is exempt for `_test.go` so
  table-driven protocol vocabulary stays readable. The remaining uncovered
  statements (unreachable defensive checks, POSIX-only branches and
  fault-injection-only paths) are recorded in the development plan.

### Documentation

- **Acceptance and deployment limits.** The development plan records the
  2026-12-15 four-mode acceptance closure (67 probes per mode, zero failures;
  F-708 Live accepted with its SQL Server scope note); the usage guide adds the
  server-side limitations of the reference deployment (no TLS listener,
  `scram-sha-256` only, the SQL Server T-SQL subset, MySQL `||`/`@@` behavior
  and typed-binary storage limits) and notes on `IntervalStyle`,
  `extra_float_digits`, `DEALLOCATE` recovery and COPY error semantics.

## v0.1.3 — 2026-12-09

### Fixed

- **SQL Server-mode character lengths.** `ColumnTypeLength` reads the declared
  character length from the sys namespace for `nvarchar`, `nchar`,
  `varcharbyte` and `bpcharbyte`; `nvarchar(max)` and numeric keep unknown
  length, and `DatabaseTypeName` keeps the `VARCHARBYTE`/`BPCHARBYTE` backend
  spelling. Covered by `TestColumnTypeLengthReportsSysModeCharacters` and live
  `TestLiveSQLServerColumnTypeLength` (SQL Server mode).
- **Configuration precedence, defaults and URL parsing.** A parsed DSN no
  longer has its explicit values re-read from `KINGBASE_*`, so the environment
  cannot override an explicit DSN value or downgrade `verify-full` TLS to
  plaintext. A hand-built `Config` gets the documented defaults (port 54321,
  TCP, keepalives, UTF8; an unset `SSLMode` selects `require` through the new
  `SSLModeUnspecified` zero value) and validates `Hosts`, `ClientEncoding`,
  `TargetSessionAttrs` and `WireProtocol`. Environment-backed fields are marked
  so the environment cannot overwrite a caller value; negative
  `connect_timeout` is rejected programmatically; `keepalives=true` with no
  `keepalives_idle` enables probes instead of disabling them;
  `KINGBASE_KEEPALIVES` is honoured for a hand-built configuration. URL
  authorities with `host:port` lists are split before `url.Parse`, unbracketed
  IPv6 authorities are rejected, and a literal `+` in a query value stays a
  plus. `NewListener` now goes through `NewConnector`, and `ResetSession` is
  bounded by the documented 5-second ceiling. Covered by
  `TestNewConnectorKeepsBoolAndEncodingFieldsOverEnvironment`,
  `TestNewConnectorRejectsNegativeConnectTimeout`,
  `TestNewConnectorAppliesDocumentedDefaults`,
  `TestNewConnectorZeroSSLModeIsNotPlaintext`,
  `TestParsedConfigMutationKeepsTLSGuard`,
  `TestParseConfigURLRejectsUnbracketedIPv6`, `TestConfigKeepAlives` and
  `TestEnvironmentKeepAlivesDisabled`.
- **Stricter session validation.** The driver requires `AuthenticationOk`,
  requests `DateStyle=ISO`, validates the reported `client_encoding` and
  `DateStyle` values at startup and on a mid-session change, retires the
  connection on a `client_encoding` change, and bounds `ParameterStatus` names.
  Covered by `TestConnectRequiresAuthentication`,
  `TestConnectRejectsNonISODateStyle`, `TestConnectAcceptsISODateStyle`,
  `TestDateStyleChangeRetiresConnection`, `TestEncodingChangeRetiresConnection`
  and `TestSessionParametersAreBounded`.
- **COPY framing.** Row-framed import honours the statement's own `DELIMITER`,
  `NULL` and `HEADER` (including valueless and numeric header forms), decodes
  `FORMAT E'csv'`, keeps a bare `stdin` word from selecting raw mode, escapes a
  delimiter byte as an octal unit, and rejects a value equal to the declared
  `NULL` marker instead of importing it as NULL; non-UTF8 `ENCODING` and
  backslash or line-break delimiters fail before send, and `Close` never writes
  into an ended stream. Typed binary COPY keeps the SQL Server 100 ns digit in
  `time` values and stores the eight-byte mode `date` as a wall clock rather
  than a UTC instant. Covered by `TestCopyTextFramingEscapesDelimiterValue`,
  `TestCopyTextFramingRejectsNullMarkerValue`,
  `TestCopyTextFramingRejectsUnrepresentableOptions`,
  `TestCopyTextFramingReadsValuelessHeaderOptions`,
  `TestAppendCopyTextEscapesDelimiterBytes` and `TestCopyInBinaryTemporal`.
- **Batches, placeholders, errors and listeners.** A batch's rows come from the
  first statement that returns a result set; column-less statements are skipped
  instead of announcing an empty result set that retired the connection and
  hid later statements, and mid-set server errors are retained for callers
  advancing result sets. `?` at the head of a longer operator run (`?||`,
  `?&&`) is an operand again, `@@` is no longer read as two named binds, line
  comments end at a carriage return, and a named `sql.Out` error is returned
  from prepared `Query`. Listeners reject NUL channel names, contain a
  notice-handler panic on the reader (reported by `Next`), retire the session
  with `ErrNotificationGap` when a notification was dropped during LISTEN
  setup. Covered by
  `TestNextResultSetSkipsColumnlessStatement`,
  `TestNextResultSetReportsMidSetError`,
  `TestQueryBatchSkipsColumnlessStatement`, `TestPlanPlaceholders`,
  `TestPreparedQueryRejectsOutArgument`, `TestListenerRejectsNULChannel`,
  `TestListenerContainsNoticeHandlerPanic` and
  `TestListenerReportsNotificationDuringSetup`.
- **Codec, generated-ID and decoder boundaries.** Empty binary values stay
  non-nil `[]byte` distinct from NULL; stored computed columns are excluded
  from generated-ID capture and `atttypid` is range-checked;
  `inet`/`cidr` values keep their IPv6 spelling; array timestamps decode as the
  instant they name; scaled numeric identities are read; binary timestamp
  parameters reject an out-of-range wall clock; decoder preallocation is
  bounded by the payload, an int16 count cannot wrap, and an undefined
  `RowDescription` format code is refused. SCRAM password handling applies the
  server's SASLprep mapping tables. Covered by `TestBinaryEmptyValueIsNotNil`,
  `TestLastInsertIDRejectsMissingOrAmbiguousColumn`,
  `TestInetBinaryKeepsIPv6FamilyText`,
  `TestArrayScanTemporalElementOffsets`,
  `TestLastInsertIDNumericIdentityKeepsScale`,
  `TestBinaryTimestampParameterRejectsOverflow`,
  `TestDecodeRowDescriptionRejectsUnknownFormat`,
  `TestDecodeCountsAreBoundedByPayload`, `TestShortCountRejectsOverflow` and
  `TestSCRAMPasswordAppliesMappingTables`.

### Documentation

- **README and status records.** The README states the driver is released as a
  `v0.1` series and uses `go mod tidy -diff`; the architecture, usage and
  capability documents are refreshed for the new configuration defaults, batch
  rule, COPY framing, generated-ID/catalog contracts and test-gap list.

## v0.1.2 — 2026-12-03

### Fixed

- **Generated-ID capture uses one `RETURNING` path in every mode.**
  `get_last_insert_id=yes` now captures direct and prepared `Exec` through a
  single catalog-resolved `RETURNING "<column>"` path instead of the
  MySQL-only `SELECT LAST_INSERT_ID()` read (which could report a successful
  `0`, while Oracle and SQL Server silently captured nothing). The resolver
  accepts any non-empty `attidentity` marker, covers PG integers, numeric
  identities and verified mode integral codecs, and still parses the captured
  value as an exact `int64` with typed unavailable/overflow errors. Covered by
  `TestLastInsertIDCaptureRunsInEveryMode`,
  `TestLastInsertIDPreparedExecRunsInEveryMode`,
  `TestGeneratedColumnTypeCoversModeIntegrals` and live
  `TestLiveGeneratedIDInEveryMode`.
- **Rollback, trailing errors and prepared result types.** `Commit` on a
  transaction the server aborted now returns `ErrTransactionRolledBack` when
  the server answers with a `ROLLBACK` tag instead of reporting success. A
  trailing server error in a batched `Query` now reaches `rows.Err()` and
  `HasNextResultSet` instead of only surfacing from a discarded `Close`.
  Prepared statements keep their `Describe` output and request binary results
  only for columns whose layout is proven, so `Query` and `Prepare` + `Query`
  return the same Go type for types such as `macaddr` and `_int4`. Covered by
  `TestCommitRolledBackTransactionReportsError`,
  `TestNextResultSetTrailingError`,
  `TestArrayPreparedResultFormatContract` and `TestPreparedStatementRoundTrip`.
- **Wide session years.** The 1..9999 temporal range is applied to the instant
  rather than the rendered wall clock, so a UTC+8 session printing
  `9999-12-31T23:59:59Z` as a year-10000 local stamp still decodes; a real
  year-10000 instant, BC form and offset-less form without a session zone
  still return `ErrValueConversion`. Covered by
  `TestTimestamptzWideSessionYear` and live
  `TestLiveTimestamptzLastValidInstant`.
- **Review-round fixes.** A leading column-less statement in a batch keeps the
  later result set; the session parameter map is guarded against a concurrent
  notice frame and bounded; COPY format detection recognizes every spelling of
  `FORMAT`, forwards raw payloads verbatim and rejects an unknown format name
  before send; `verify-ca` without `sslrootcert` is an error; a failed
  `ResetSession` returns `ErrBadConn` so the pool discards the connection;
  `stmt.Close` is bounded, abandoned COPY OUT streams are drained before the
  next command, and a notification consumed during LISTEN setup is reported as
  a gap; wire decoders bound error fields, SASL mechanisms and length fields
  without signed overflow; `sql.Out` through `Query` fails closed; `float4`
  text matches binary, date parameters keep the calendar day, malformed bytea
  hex is an error, RFC interval text keeps the server's signs and plurals, the
  SQL Server routine rewrite leaves bare SQL statements alone, and
  `NewConnector` applies the parser's NUL, port, TLS and network validation.
  Covered by `TestQueryBatchKeepsLaterResultSet`,
  `TestSessionParametersAreBounded`, `TestLiveCopyInCSVFormatKeepsValues`,
  `TestCopyOutRowsOwnTheWire`, `TestResetSessionReportsBadConn`,
  `TestCopyInCompletionIsBounded`,
  `TestListenerReportsNotificationDuringSetup`,
  `TestDecodeErrorFieldsIsBounded`, `TestDecodeSASLMechanismsIsBounded`,
  `TestDecoderBytesRejectsOversizedLength`, `TestQueryRejectsOutArgument`,
  `TestFloat4TextMatchesBinary`, `TestDateTargetTextMatchesBinary`,
  `TestDecodeByteaRejectsMalformedHex`,
  `TestRoutineConvenienceLeavesStatementsAlone` and
  `TestNewConnectorValidatesConfiguration`.

### Changed

- **Breaking: `[]byte` row values in row-framed COPY are rejected.** The text
  framing cannot tell a literal from a bytea escape, so a `[]byte` row value
  that used to be sent literally now fails; use `CopyInRaw` for bytes the
  caller has already encoded.
- **Breaking: `sslmode=verify-ca` requires `sslrootcert`.** A `verify-ca`
  connection without a configured root certificate now fails instead of
  verifying against another trust pool.

### Documentation

- **Vendor SDK parity gaps and test gaps recorded.** The usage guide gained a
  "Known gaps against the vendor Go SDK" table (bind spellings, SQL Server
  routines and `sql.Out`, `*ReturnStatus`, listener lifecycle, notice fields,
  `RowsAffected` and eager `Prepare`), and the development plan records the
  2026-12-02 parity-gap/classification table and the 2026-12-03 test-gap list
  and deferral boundaries. Parameter docs spell the database key `dbname` and
  mark `keepalives_interval`/`keepalives_count` as rejected.

## v0.1.1 — 2026-12-01

### Fixed

- **`[]byte` parameters are spelled by their verified target.** A `[]byte`
  argument is sent as `\x<hex>` for `bytea` (and its `blob` domain) and
  `0x<hex>` for the sys `binary`/`varbinary` shapes, and as raw text for every
  other verified type. Without a target, bytes stay text only while they are
  valid UTF-8 without a NUL or backslash; otherwise the binary parameter format
  is used, so arbitrary `bytea`/`blob` payloads need no cast and no
  `binary_parameters` setting. Covered by
  `TestBytesTextPrefixPinsVerifiedTargetSpelling` and live
  `TestLiveByteaTextParameter` (all four modes).
- **Column length reports characters, not catalog bytes.**
  `ColumnTypeLength` reports a declared character count only for
  `varchar`/`char`/`bpchar` and stays unknown for fixed-width and unbounded
  types, so a `bigint` or `timestamptz` column no longer exposes its catalog
  byte width. Covered by `TestColumnTypeLengthReportsCharactersOnly`.
- **Blob escape format decoded.** `decodeBytea` unescapes the legacy escape
  format a `blob` domain emits (doubled backslashes and octal byte escapes)
  back to raw bytes. Covered by `TestDecodeByteaEscapeFormat`.

### Changed

- **Release workflow mentions.** Generated release notes escape `@` in commit
  subjects so a subject such as "bind @name" no longer pings that GitHub user.

## v0.1.0 — 2026-12-01

First release: a pure-Go `database/sql` driver for KingbaseES PG-wire (V9)
deployments. Module `github.com/cocosip/go-kingbase`, package and driver name
`kingbase`, Go 1.26.0 baseline, standard library only. The initial scope covers
URL and libpq `key=value` DSN parsing with `KINGBASE_*` environment fallback,
opt-in multi-host selection with `target_session_attrs`, TLS trust policies
(`require`, `verify-ca`, `verify-full`, `disable`) with client certificates and
no plaintext fallback, cleartext/MD5/SCRAM-SHA-256/SM3 authentication,
startup-verified compatibility modes (`auto`, `pg`, `oracle`, `mysql`,
`sqlserver`) and a connect-time qualified `pg_catalog` type catalog that keeps
unknown, ambiguous or unverified types opaque.

On top of that it ships simple and extended query protocols, server-prepared
statements with binary parameters and per-column binary results,
`?`/`:name`/`@name` placeholder planning with `$n` pass-through, `uint64` and
SDK-wrapper parameter support, `Array[T]`, `sql.Out` (PG, Oracle and MySQL),
transactions with isolation levels and read-only, cancellation, multiple
result sets, opt-in generated-ID capture, explicit refcursor helpers, COPY IN
(text row framing, typed binary and raw payloads) and COPY OUT through
`Query`, a dedicated LISTEN/NOTIFY listener, notice handlers,
`ConnectionMetadata`, and `*kingbase.Error`/`*kingbase.UncertainError`
diagnostics. The driver was validated by the offline suite and a scope-limited
live acceptance on an operator four-instance V9 deployment in all four modes.
Live TLS acceptance is deferred because the deployment has no TLS listener,
only `scram-sha-256` authentication is enabled there, and the native MySQL
transport, V8R6, GSS/SSPI and live TLS remain out of scope; the development
plan and capability matrix hold the evidence records.
