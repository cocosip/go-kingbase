package kingbase

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/cocosip/go-kingbase/internal/wire"
)

// stmtCloseTimeout bounds the Close round trip: the statement is dropped with the
// connection anyway, so a wedged peer must not hold the caller forever.
const stmtCloseTimeout = 5 * time.Second

var (
	_ driver.Stmt             = (*stmt)(nil)
	_ driver.StmtExecContext  = (*stmt)(nil)
	_ driver.StmtQueryContext = (*stmt)(nil)
)

// stmt is a server-side prepared statement. The server named it, owns its
// parameter count and drops it with the connection, so Close is best effort.
type stmt struct {
	conn      *conn
	name      string
	paramOIDs []uint32
	plan      placeholderPlan
	// query is the rewritten statement text, used only by mode-specific
	// generated-ID capture after an Exec.
	query string
	// generatedQuery is the safe INSERT with RETURNING appended; Exec uses it
	// through an unnamed Parse so Query keeps the caller's original statement.
	generatedQuery string
	// autoIDErr is reported only by Exec, leaving Query with explicit RETURNING
	// usable when automatic capture is enabled.
	autoIDErr error
	// resultFormats holds the per-column Bind result formats the Describe
	// reported, so a prepared result returns the same Go types a direct query
	// does instead of forcing binary for every column.
	resultFormats []int16
	// epoch is the connection's prepared-statement generation at Prepare time.
	epoch  uint64
	closed bool
}

// Prepare prepares a statement on the connection.
func (c *conn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

// PrepareContext prepares a statement within the caller budget. The server's
// ParameterDescription is the authoritative NumInput, so no placeholder
// scanning happens here.
func (c *conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := validateQueryText(query); err != nil {
		return nil, err
	}
	profile, _ := c.mode.profile()
	if err := rejectMultiStatementCopy(query, profile); err != nil {
		return nil, err
	}
	if c.netConn == nil {
		return nil, driver.ErrBadConn
	}
	c.commandSent = false
	if isCopyStatement(query) {
		return c.prepareCopyIn(ctx, query)
	}
	// Prepared statements accept ? and named placeholders too; the server's
	// ParameterDescription then reports the argument count database/sql enforces.
	plan, err := c.rewriteParameters(query)
	if err != nil {
		return nil, err
	}
	query = c.rewriteRoutine(plan.query)
	var generatedQuery string
	var autoIDErr error
	if c.cfg != nil && c.cfg.GetLastInsertID {
		rewritten, column, err := c.planGeneratedInsert(ctx, query)
		switch {
		case err != nil:
			autoIDErr = c.classifyCommandError(err)
		case column != "":
			generatedQuery = rewritten
		}
	}
	name := "kb_stmt_" + strconv.Itoa(c.nextStmtID)
	c.nextStmtID++
	if err := c.beginCommand(ctx); err != nil {
		return nil, err
	}
	c.commandSent = true
	steps := []wireStep{
		{typ: wire.MsgParse, payload: wire.EncodeParse(name, query, nil)},
		{typ: wire.MsgDescribe, payload: wire.EncodeDescribe('S', name)},
		{typ: wire.MsgSync},
	}
	if err := c.writeSteps(steps); err != nil {
		c.retire()
		return nil, c.classifyCommandError(err)
	}
	paramOIDs, columns, err := c.readPrepared()
	if err != nil {
		return nil, c.classifyCommandError(err)
	}
	return &stmt{
		conn:           c,
		name:           name,
		paramOIDs:      paramOIDs,
		plan:           plan,
		query:          query,
		generatedQuery: generatedQuery,
		autoIDErr:      autoIDErr,
		resultFormats:  c.resultFormats(columns),
		epoch:          c.stmtEpoch.Load(),
	}, nil
}

// wireStep is one frontend message in a single-flush batch.
type wireStep struct {
	typ     wire.MsgType
	payload []byte
}

// writeSteps buffers all messages and flushes once.
func (c *conn) writeSteps(steps []wireStep) error {
	for _, item := range steps {
		if err := c.writer.WriteBuffered(item.typ, item.payload); err != nil {
			return fmt.Errorf("kingbase: send statement: %w", err)
		}
	}
	if err := c.writer.Flush(); err != nil {
		return fmt.Errorf("kingbase: send statement: %w", err)
	}
	return nil
}

// readPrepared consumes the Parse/Describe response through ReadyForQuery. The
// described result columns are retained: they decide each result's Bind format,
// so a prepared statement returns the same Go type a direct one does.
func (c *conn) readPrepared() ([]uint32, []wire.ColumnDescription, error) {
	var paramOIDs []uint32
	var columns []wire.ColumnDescription
	for {
		typ, payload, err := c.reader.ReadMessage()
		if err != nil {
			c.retire()
			return nil, nil, uncertain(fmt.Errorf("kingbase: read prepare response: %w", err))
		}
		if handled, err := c.handleAsync(typ, payload); handled {
			if err != nil {
				c.retire()
				return nil, nil, uncertain(err)
			}
			continue
		}
		switch typ {
		case wire.MsgParseComplete, wire.MsgNoData:
			// Prepared succeeded; NoData means the statement returns no columns.
		case wire.MsgRowDescription:
			described, err := wire.DecodeRowDescription(payload)
			if err != nil {
				c.retire()
				return nil, nil, uncertain(fmt.Errorf("kingbase: malformed RowDescription: %w", err))
			}
			columns = described
		case wire.MsgParameterDescription:
			oids, err := wire.DecodeParameterDescription(payload)
			if err != nil {
				c.retire()
				return nil, nil, uncertain(fmt.Errorf("kingbase: malformed ParameterDescription: %w", err))
			}
			paramOIDs = oids
		case wire.MsgErrorResponse:
			serverErr := serverError(payload)
			return nil, nil, commandError(serverErr, c.drainToReady())
		case wire.MsgReadyForQuery:
			if err := c.setTxStatus(payload); err != nil {
				c.retire()
				return nil, nil, uncertain(err)
			}
			c.endCommand()
			return paramOIDs, columns, nil
		default:
			c.retire()
			return nil, nil, uncertain(fmt.Errorf("kingbase: unexpected message %q during prepare", typ))
		}
	}
}

// NumInput returns the server-reported parameter count, except in SQLServer
// mode where the profile's procedure/EXEC forms make the server count an
// unreliable contract; -1 disables database/sql's pre-check and bindValues still
// enforces the binding plan before anything is sent.
func (s *stmt) NumInput() int {
	if s.conn != nil && s.conn.mode == ModeSQLServer {
		return -1
	}
	return len(s.paramOIDs)
}

// Close drops the server statement. A retired connection drops it implicitly.
func (s *stmt) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	c := s.conn
	if c.netConn == nil {
		return nil
	}
	if c.stmtEpoch.Load() != s.epoch {
		// A user DEALLOCATE ALL/DISCARD ALL already removed the server
		// statement; there is nothing left to close.
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), stmtCloseTimeout)
	defer cancel()
	if err := c.beginCommand(ctx); err != nil {
		return nil
	}
	c.commandSent = true
	steps := []wireStep{
		{typ: wire.MsgClose, payload: wire.EncodeClose('S', s.name)},
		{typ: wire.MsgSync},
	}
	if err := c.writeSteps(steps); err != nil {
		c.retire()
		return c.classifyCommandError(err)
	}
	if err := c.drainToReady(); err != nil {
		// Close did not reach ReadyForQuery, so the wire state is unknown and
		// the connection cannot be reused.
		c.retire()
		return c.classifyCommandError(err)
	}
	return nil
}

// Exec runs the prepared statement with positional arguments.
func (s *stmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), legacyNamedValues(args))
}

// Query runs the prepared statement and returns rows.
func (s *stmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), legacyNamedValues(args))
}

// ExecContext runs the prepared statement with positional arguments.
func (s *stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := s.ensurePrepared(ctx); err != nil {
		return nil, err
	}
	s.conn.markSessionStateStatement(s.query)
	args, outputs := extractOutArguments(args)
	if len(outputs) > 0 {
		return s.execRoutineWithOutputs(ctx, args, outputs)
	}
	if s.autoIDErr != nil {
		return nil, s.autoIDErr
	}
	values, err := s.bindValues(args)
	if err != nil {
		return nil, err
	}
	if s.generatedQuery != "" {
		params, formats, err := s.conn.encodeParametersWithTypes(values, s.paramOIDs)
		if err != nil {
			return nil, err
		}
		if err := s.conn.beginCommand(ctx); err != nil {
			return nil, err
		}
		s.conn.commandSent = true
		if err := s.conn.sendExtended(s.generatedQuery, params, formats, false); err != nil {
			s.conn.retire()
			return nil, s.conn.classifyCommandError(err)
		}
		return s.conn.classifyCommandResult(true)
	}
	params, formats, err := s.conn.encodeParametersWithTypes(values, s.paramOIDs)
	if err != nil {
		return nil, err
	}
	if err := s.conn.beginCommand(ctx); err != nil {
		return nil, err
	}
	s.conn.commandSent = true
	if err := s.conn.bindAndExecute(s.name, params, formats, false, nil); err != nil {
		s.conn.retire()
		return nil, s.conn.classifyCommandError(err)
	}
	commandResult, err := s.conn.classifyCommandResult(false)
	if err != nil {
		return nil, err
	}
	return commandResult, nil
}

// QueryContext runs the prepared statement and returns rows.
func (s *stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.ensurePrepared(ctx); err != nil {
		return nil, err
	}
	s.conn.markSessionStateStatement(s.query)
	// A sql.Out argument cannot be returned by a query, so it is rejected with
	// the same error the cached path reports instead of reaching the encoder as
	// an unknown parameter type.
	for _, argument := range args {
		if _, isOut := argument.Value.(outArgument); isOut {
			return nil, errOutThroughQuery
		}
	}
	values, err := s.bindValues(args)
	if err != nil {
		return nil, err
	}
	params, formats, err := s.conn.encodeParametersWithTypes(values, s.paramOIDs)
	if err != nil {
		return nil, err
	}
	if err := s.conn.beginCommand(ctx); err != nil {
		return nil, err
	}
	s.conn.commandSent = true
	if err := s.conn.bindAndExecute(s.name, params, formats, true, s.resultFormats); err != nil {
		s.conn.retire()
		return nil, s.conn.classifyCommandError(err)
	}
	columns, ready, err := s.conn.awaitExtendedDescription()
	if err != nil {
		return nil, s.conn.classifyCommandError(err)
	}
	return newRows(s.conn, columns, ready), nil
}

// ensurePrepared re-creates this statement on the same connection after a user
// DEALLOCATE ALL/DISCARD ALL advanced the connection epoch. The caller asked
// for the session-level reset, so a cached handle must be re-parsed instead of
// binding a name the server no longer knows. A duplicate-name error means the
// statement still exists (the reset statement failed before deallocating) and
// the old metadata remains valid.
func (s *stmt) ensurePrepared(ctx context.Context) error {
	c := s.conn
	if c.stmtEpoch.Load() == s.epoch {
		return nil
	}
	if c.netConn == nil || s.closed {
		return driver.ErrBadConn
	}
	if err := c.beginCommand(ctx); err != nil {
		return err
	}
	c.commandSent = true
	steps := []wireStep{
		{typ: wire.MsgParse, payload: wire.EncodeParse(s.name, s.query, nil)},
		{typ: wire.MsgDescribe, payload: wire.EncodeDescribe('S', s.name)},
		{typ: wire.MsgSync},
	}
	if err := c.writeSteps(steps); err != nil {
		c.retire()
		return c.classifyCommandError(err)
	}
	paramOIDs, columns, err := c.readPrepared()
	if err != nil {
		var serverErr *Error
		if errors.As(err, &serverErr) && serverErr.Code == "42P05" {
			s.epoch = c.stmtEpoch.Load()
			return nil
		}
		return c.classifyCommandError(err)
	}
	s.paramOIDs = paramOIDs
	s.resultFormats = c.resultFormats(columns)
	s.epoch = c.stmtEpoch.Load()
	return nil
}

// bindValues maps named/positional arguments onto the statement plan and
// enforces the server-reported parameter count.
func (s *stmt) bindValues(args []driver.NamedValue) ([]driver.Value, error) {
	values, err := s.plan.bindValues(args)
	if err != nil {
		return nil, err
	}
	if len(values) != len(s.paramOIDs) {
		return nil, fmt.Errorf("kingbase: statement expects %d parameters, got %d", len(s.paramOIDs), len(values))
	}
	return values, nil
}

// bindAndExecute sends Bind[/Describe]/Execute/Sync for a prepared statement.
func (c *conn) bindAndExecute(statement string, params [][]byte, paramFormats []int16, describe bool, resultFormats []int16) error {
	steps := []wireStep{
		{typ: wire.MsgBind, payload: wire.EncodeBind("", statement, paramFormats, params, resultFormats)},
	}
	if describe {
		steps = append(steps, wireStep{typ: wire.MsgDescribe, payload: wire.EncodeDescribe('P', "")})
	}
	steps = append(steps,
		wireStep{typ: wire.MsgExecute, payload: wire.EncodeExecute("", 0)},
		wireStep{typ: wire.MsgSync},
	)
	return c.writeSteps(steps)
}

// classifyCommandResult finishes an exec-style response.
func (c *conn) classifyCommandResult(capture bool) (driver.Result, error) {
	result, err := c.collectCommandResult(capture)
	if err != nil {
		return nil, c.classifyCommandError(err)
	}
	return result, nil
}

func legacyNamedValues(args []driver.Value) []driver.NamedValue {
	values := make([]driver.NamedValue, len(args))
	for i, arg := range args {
		values[i] = driver.NamedValue{Ordinal: i + 1, Value: arg}
	}
	return values
}

// resultFormats selects the Bind result format for prepared statements. The
// verification level of each result column decides: only a column whose binary
// layout the driver has proven is read as binary, so a prepared statement and a
// direct one return the same Go type for the same column, and a type without a
// binary output function is never asked for one. The vendor driver draws the
// same line from a fixed OID allowlist.
//
// ponytail: columns are known only after Describe, so the prepared path asks
// once more when the first row cannot decide the format; upgrade to a
// Describe-then-Bind decision if that round trip ever shows up in profiles.
func (c *conn) resultFormats(columns []wire.ColumnDescription) []int16 {
	if c.cfg != nil && c.cfg.DisablePreparedBinaryResult {
		return nil
	}
	formats := make([]int16, len(columns))
	binary := 0
	for i, column := range columns {
		if c.binaryResultVerified(column.TypeOID) {
			formats[i] = 1
			binary++
		}
	}
	switch {
	case binary == 0:
		// No column needs binary; an empty format list already means text, and
		// it keeps the Bind message minimal.
		return nil
	case binary == len(columns):
		// One format entry applies to every column, which is the compact form
		// the server has always accepted from this driver.
		return []int16{1}
	}
	return formats
}

// binaryResultVerified reports whether this column's binary layout has a proven
// decoder, so requesting it cannot change the value the caller sees.
func (c *conn) binaryResultVerified(oid uint32) bool {
	schema, name, ok := c.codecName(oid)
	if !ok {
		return false
	}
	if schema == schemaPGCatalog && name == pgTypeInterval && !c.intervalBinaryVerified() {
		return false
	}
	return binaryLayoutKnown(c.mode, schema, name)
}

var _ driver.NamedValueChecker = (*conn)(nil)

// CheckNamedValue normalizes one argument with the standard converter before
// encoding. Names are retained so the statement plan can bind them; uint64
// values above MaxInt64 or broken Valuers fail here, before any bytes reach the
// server.
func (c *conn) CheckNamedValue(argument *driver.NamedValue) error {
	// Keep the compatibility wrappers and the full uint64 range intact until
	// binding; the default converter would collapse them into string/int64 and
	// lose the caller's target intent or reject values above MaxInt64.
	switch value := argument.Value.(type) {
	case sql.Out:
		out, err := newOutArgument(value)
		if err != nil {
			return fmt.Errorf("kingbase: parameter %d: %w", argument.Ordinal, err)
		}
		argument.Value = out
		return nil
	case uint64, VarChar, VarCharMax, NVarCharMax, NChar, DateTime1:
		return nil
	}
	value, err := driver.DefaultParameterConverter.ConvertValue(argument.Value)
	if err != nil {
		return fmt.Errorf("kingbase: parameter %d: %w", argument.Ordinal, err)
	}
	argument.Value = value
	return nil
}
