package kingbase

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cocosip/go-kingbase/internal/wire"
)

var (
	_ driver.QueryerContext = (*conn)(nil)
	_ driver.ExecerContext  = (*conn)(nil)

	// errUnexpectedRowDescription reports a second RowDescription arriving
	// before the current result set completed; additional result sets are
	// consumed through NextResultSet instead.
	errUnexpectedRowDescription = errors.New("kingbase: unexpected RowDescription before the current result set completed")
)

// QueryContext runs a statement and returns its rows. Arguments use the
// extended protocol; a statement without arguments uses the simple query
// protocol.
func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := validateQueryText(query); err != nil {
		return nil, err
	}
	profile, _ := c.mode.profile()
	if err := rejectMultiStatementCopy(query, profile); err != nil {
		return nil, err
	}
	// Only a send makes the outcome uncertain, so a failure before that point
	// must not inherit the previous command's classification.
	c.commandSent = false
	for _, argument := range args {
		if _, isOut := argument.Value.(outArgument); isOut {
			return nil, errOutThroughQuery
		}
	}
	if isCopyStatement(query) {
		if isCopyToFileStatement(query) {
			return nil, errCopyToFile
		}
		if !isCopyOutStatement(query) {
			return nil, errCopyThroughExec
		}
		if len(args) > 0 {
			return nil, errCopyOutWithArgs
		}
		rows, err := c.queryCopyOut(ctx, query)
		if err != nil {
			return nil, c.classifyCommandError(err)
		}
		return rows, nil
	}
	c.markSessionStateStatement(query)
	plan, err := c.rewriteParameters(query)
	if err != nil {
		return nil, err
	}
	query = c.rewriteRoutine(plan.query)
	values, err := plan.bindValues(args)
	if err != nil {
		return nil, err
	}
	if plan.args >= 0 && plan.args != len(values) {
		return nil, fmt.Errorf("kingbase: statement expects %d arguments, got %d", plan.args, len(values))
	}
	var rows driver.Rows
	if len(values) == 0 {
		rows, err = c.querySimple(ctx, query)
	} else {
		rows, err = c.queryExtended(ctx, query, values, plan.targets)
	}
	if err != nil {
		return nil, c.classifyCommandError(err)
	}
	return rows, nil
}

// ExecContext runs a statement and returns its completion result.
func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := validateQueryText(query); err != nil {
		return nil, err
	}
	profile, _ := c.mode.profile()
	if err := rejectMultiStatementCopy(query, profile); err != nil {
		return nil, err
	}
	c.commandSent = false
	if isCopyStatement(query) {
		if isCopyToFileStatement(query) {
			return nil, errCopyToFile
		}
		if isCopyOutStatement(query) {
			return nil, errCopyOutThroughExec
		}
		return nil, errCopyThroughExec
	}
	c.markSessionStateStatement(query)
	args, outputs := extractOutArguments(args)
	if len(outputs) > 0 {
		return c.execRoutineWithOutputs(ctx, query, args, outputs)
	}
	plan, err := c.rewriteParameters(query)
	if err != nil {
		return nil, err
	}
	query = c.rewriteRoutine(plan.query)
	values, err := plan.bindValues(args)
	if err != nil {
		return nil, err
	}
	if plan.args >= 0 && plan.args != len(values) {
		return nil, fmt.Errorf("kingbase: statement expects %d arguments, got %d", plan.args, len(values))
	}
	capture := false
	if c.cfg != nil && c.cfg.GetLastInsertID {
		planned, column, err := c.planGeneratedInsert(ctx, query)
		if err != nil {
			return nil, c.classifyCommandError(err)
		}
		if column != "" {
			query = planned
			capture = true
		}
	}
	var commandResult driver.Result
	if len(values) == 0 {
		commandResult, err = c.execSimple(ctx, query, capture)
	} else {
		commandResult, err = c.execExtended(ctx, query, values, plan.targets, capture)
	}
	if err != nil {
		return nil, c.classifyCommandError(err)
	}
	return commandResult, nil
}

// validateQueryText rejects a NUL byte before statement text reaches a
// length-prefixed protocol field whose C-string payload would be truncated or
// reinterpreted by the server.
func validateQueryText(query string) error {
	if strings.IndexByte(query, 0) >= 0 {
		return errors.New("kingbase: SQL statement contains a NUL byte")
	}
	return nil
}

// classifyCommandError marks post-send failures as execution-uncertain. A
// server error response is a definite outcome and stays unwrapped, and
// ErrBadConn only ever comes from pre-send checks.
func (c *conn) classifyCommandError(err error) error {
	if err == nil || !c.commandSent {
		return err
	}
	if errors.Is(err, errNoticeReentry) {
		return err
	}
	return markUncertain(err)
}

// markUncertain wraps a failure that happened after a request was written,
// unless it is already classified or is a definite server error.
func markUncertain(err error) error {
	if err == nil {
		return nil
	}
	var serverErr *Error
	if errors.As(err, &serverErr) {
		return err
	}
	if errors.Is(err, driver.ErrBadConn) {
		return err
	}
	return uncertain(err)
}

// beginCommand applies the operation deadline and refuses reuse of a retired
// connection. A closed connection is a pre-execution failure, so ErrBadConn is
// safe here for database/sql to retry on another connection.
func (c *conn) beginCommand(ctx context.Context) error {
	if c.netConn == nil {
		return driver.ErrBadConn
	}
	// A notice handler runs on the protocol reader; reentering the connection
	// would wait for a response only this reader could consume.
	if c.inNotice.Load() > 0 {
		return errNoticeReentry
	}
	// A command issued while a COPY stream is open (for example a rollback)
	// first finishes that stream so the wire is back at ReadyForQuery.
	if stream := c.currentCopy(); stream != nil {
		stream.shutdown()
		if c.netConn == nil {
			return driver.ErrBadConn
		}
	}
	// The same rule covers a result set database/sql has not closed yet: finish
	// it so the pending ReadyForQuery cannot desynchronize the next command.
	if open := c.currentRows(); open != nil {
		if err := open.Close(); err != nil {
			return err
		}
		if c.netConn == nil {
			return driver.ErrBadConn
		}
	}
	c.commandSent = false
	if err := ctx.Err(); err != nil {
		return err
	}
	// A watcher left behind by an abandoned command would otherwise fire during
	// this one; only a watcher that cannot be stopped leaves an unknown state.
	if c.stopWatch != nil {
		if !c.stopWatch() {
			c.stopWatch = nil
			c.retire()
			return driver.ErrBadConn
		}
		c.stopWatch = nil
	}
	var deadline time.Time
	if operationDeadline, ok := ctx.Deadline(); ok {
		if err := c.netConn.SetDeadline(operationDeadline); err != nil {
			c.retire()
			return fmt.Errorf("kingbase: set deadline: %w", err)
		}
		deadline = operationDeadline
	} else if err := c.netConn.SetDeadline(time.Time{}); err != nil {
		c.retire()
		return fmt.Errorf("kingbase: clear deadline: %w", err)
	}
	// Cancellation sends a PG cancel request on the independent cancel channel
	// and bounds how long the original stream may take to report the aborted
	// command. The socket is captured so the watcher never races with
	// retirement.
	socket := c.netConn
	c.stopWatch = context.AfterFunc(ctx, func() {
		c.startCancel(socket, deadline)
	})
	return nil
}

// endCommand clears the operation deadline. A context that was cancelled while
// the command ran makes the protocol state uncertain, so the connection is
// retired instead of reused.
func (c *conn) endCommand() {
	if c.stopWatch != nil {
		if !c.stopWatch() {
			c.stopWatch = nil
			c.retire()
			return
		}
		c.stopWatch = nil
	}
	if c.netConn != nil {
		_ = c.netConn.SetDeadline(time.Time{})
	}
}

// retire closes the physical connection after an uncertain protocol or I/O
// failure. A retired connection is never reused.
func (c *conn) retire() {
	if c.stopWatch != nil {
		c.stopWatch()
		c.stopWatch = nil
	}
	if c.netConn != nil {
		_ = c.netConn.Close()
		c.netConn = nil
	}
}

// handleAsync consumes legal asynchronous messages and reports whether it did.
func (c *conn) handleAsync(typ wire.MsgType, payload []byte) (bool, error) {
	switch typ {
	case wire.MsgNoticeResponse:
		return true, c.dispatchNotice(payload)
	case wire.MsgParameterStatus:
		name, value, err := wire.DecodeParameterStatus(payload)
		if err != nil {
			return true, fmt.Errorf("kingbase: malformed ParameterStatus: %w", err)
		}
		// A setting that changes how the server parses string literals makes the
		// session context unverifiable; retire instead of continuing under
		// unknown lexical rules.
		if name == stringLiteralParameter {
			if err := checkStringLiteralMode(value); err != nil {
				return true, err
			}
		}
		// The text decoders and the parameter writer both assume UTF-8, so a
		// mid-session encoding change retires the connection like the startup
		// check would have refused it.
		if strings.EqualFold(name, startupEncoding) && !isUTF8(value) {
			return true, fmt.Errorf("kingbase: server client_encoding %s is not supported (only UTF8)", boundedValue(value))
		}
		// The text date decoders understand ISO layouts only, so a mid-session
		// style change retires the connection like a literal-mode change.
		if strings.EqualFold(name, dateStyleParameter) {
			if err := checkDateStyle(value); err != nil {
				return true, err
			}
		}
		if strings.EqualFold(name, intervalStyleParameter) &&
			!strings.EqualFold(strings.TrimSpace(value), "postgres") {
			return true, fmt.Errorf("kingbase: server IntervalStyle %s is not supported mid-session; prepared interval results would change spelling", boundedValue(value))
		}
		if err := c.setParameter(name, value); err != nil {
			return true, err
		}
		return true, nil
	case wire.MsgNotificationResponse:
		// A listener session owns notification delivery after setup; one that
		// arrives while another command runs cannot be queued, so the drop is
		// recorded instead of hidden.
		c.noticeDropped.Store(true)
		return true, nil
	default:
		return false, nil
	}
}

func (c *conn) setTxStatus(payload []byte) error {
	if len(payload) != 1 {
		return fmt.Errorf("kingbase: malformed ReadyForQuery")
	}
	switch payload[0] {
	case wire.StatusIdle, wire.StatusInTransaction, wire.StatusFailedTransaction:
		c.txStatus = payload[0]
		return nil
	default:
		return fmt.Errorf("kingbase: malformed ReadyForQuery status %q", payload[0])
	}
}

func (c *conn) querySimple(ctx context.Context, query string) (driver.Rows, error) {
	if err := c.beginCommand(ctx); err != nil {
		return nil, err
	}
	c.commandSent = true
	if err := c.writer.WriteMessage(wire.MsgQuery, wire.EncodeQuery(query)); err != nil {
		c.retire()
		return nil, fmt.Errorf("kingbase: send query: %w", err)
	}
	columns, terminal, err := c.awaitFirstResult()
	if err != nil {
		return nil, err
	}
	return newRows(c, columns, terminal), nil
}

// resultOwner is a result stream that owns the wire until it is closed: an
// ordinary result set or a COPY TO STDOUT chunk stream.
type resultOwner interface {
	Close() error
}

// currentRows returns the result stream database/sql has not closed yet, if any.
func (c *conn) currentRows() resultOwner {
	c.rowsMu.Lock()
	defer c.rowsMu.Unlock()
	return c.activeRows
}

// setActiveRows records the result stream that owns the wire until it is
// drained. A COPY TO STDOUT stream registers here too, so a command issued while
// it is still open finishes it instead of reading its payload as the response.
func (c *conn) setActiveRows(owner resultOwner) {
	c.rowsMu.Lock()
	c.activeRows = owner
	c.rowsMu.Unlock()
}

// clearActiveRows forgets a result stream that no longer owns the wire.
func (c *conn) clearActiveRows(owner resultOwner) {
	c.rowsMu.Lock()
	if c.activeRows == owner {
		c.activeRows = nil
	}
	c.rowsMu.Unlock()
}

// commandError joins an already seen server error with a later read or drain
// failure, so a FATAL followed by EOF keeps its SQLSTATE and classification.
func commandError(first, rest error) error {
	if first == nil {
		return rest
	}
	if rest == nil {
		return first
	}
	return errors.Join(first, rest)
}

// awaitFirstResult consumes messages until the first result description or a
// terminal response. A terminal response is fully drained before returning.
func (c *conn) awaitFirstResult() ([]wire.ColumnDescription, bool, error) {
	for {
		typ, payload, err := c.reader.ReadMessage()
		if err != nil {
			c.retire()
			return nil, false, fmt.Errorf("kingbase: read query response: %w", err)
		}
		if handled, err := c.handleAsync(typ, payload); handled {
			if err != nil {
				c.retire()
				return nil, false, err
			}
			continue
		}
		switch typ {
		case wire.MsgRowDescription:
			columns, err := wire.DecodeRowDescription(payload)
			if err != nil {
				c.retire()
				return nil, false, fmt.Errorf("kingbase: malformed RowDescription: %w", err)
			}
			return columns, false, nil
		case wire.MsgCommandComplete, wire.MsgEmptyQueryResponse:
			// A statement without result columns completed. A later statement in
			// the same simple query may still carry a result set, so keep reading
			// instead of reporting an empty result and discarding its rows.
			continue
		case wire.MsgReadyForQuery:
			if err := c.setTxStatus(payload); err != nil {
				c.retire()
				return nil, false, err
			}
			c.endCommand()
			return nil, true, nil
		case wire.MsgErrorResponse:
			serverErr := serverError(payload)
			return nil, false, commandError(serverErr, c.drainToReady())
		case wire.MsgCopyInResponse, wire.MsgCopyOutResponse, wire.MsgCopyData, wire.MsgCopyDone:
			c.retire()
			return nil, false, errUnexpectedCopyResponse
		default:
			c.retire()
			return nil, false, fmt.Errorf("kingbase: unexpected message %q before a result", typ)
		}
	}
}

func (c *conn) queryExtended(ctx context.Context, query string, values []driver.Value, targets map[int]targetRef) (driver.Rows, error) {
	params, formats, err := c.encodePlanParameters(values, targets)
	if err != nil {
		return nil, err
	}
	if err := c.beginCommand(ctx); err != nil {
		return nil, err
	}
	c.commandSent = true
	if err := c.sendExtended(query, params, formats, true); err != nil {
		return nil, err
	}
	columns, ready, err := c.awaitExtendedDescription()
	if err != nil {
		return nil, err
	}
	return newRows(c, columns, ready), nil
}

func (c *conn) execSimple(ctx context.Context, query string, capture bool) (driver.Result, error) {
	if err := c.beginCommand(ctx); err != nil {
		return nil, err
	}
	c.commandSent = true
	if err := c.writer.WriteMessage(wire.MsgQuery, wire.EncodeQuery(query)); err != nil {
		c.retire()
		return nil, fmt.Errorf("kingbase: send query: %w", err)
	}
	return c.collectCommandResult(capture)
}

func (c *conn) execExtended(ctx context.Context, query string, values []driver.Value, targets map[int]targetRef, capture bool) (driver.Result, error) {
	params, formats, err := c.encodePlanParameters(values, targets)
	if err != nil {
		return nil, err
	}
	if err := c.beginCommand(ctx); err != nil {
		return nil, err
	}
	c.commandSent = true
	if err := c.sendExtended(query, params, formats, false); err != nil {
		return nil, err
	}
	return c.collectCommandResult(capture)
}

// sendExtended writes one Parse/Bind[/Describe]/Execute/Sync batch with a
// single flush. A failed send may leave the protocol state unknown, so the
// connection is retired.
func (c *conn) sendExtended(query string, params [][]byte, formats []int16, describe bool) error {
	type step struct {
		typ     wire.MsgType
		payload []byte
	}
	steps := []step{
		{typ: wire.MsgParse, payload: wire.EncodeParse("", query, nil)},
		{typ: wire.MsgBind, payload: wire.EncodeBind("", "", formats, params, nil)},
	}
	if describe {
		steps = append(steps, step{typ: wire.MsgDescribe, payload: wire.EncodeDescribe('P', "")})
	}
	steps = append(steps,
		step{typ: wire.MsgExecute, payload: wire.EncodeExecute("", 0)},
		step{typ: wire.MsgSync},
	)
	for _, item := range steps {
		if err := c.writer.WriteBuffered(item.typ, item.payload); err != nil {
			c.retire()
			return fmt.Errorf("kingbase: send query: %w", err)
		}
	}
	if err := c.writer.Flush(); err != nil {
		c.retire()
		return fmt.Errorf("kingbase: send query: %w", err)
	}
	return nil
}

func (c *conn) awaitExtendedDescription() ([]wire.ColumnDescription, bool, error) {
	for {
		typ, payload, err := c.reader.ReadMessage()
		if err != nil {
			c.retire()
			return nil, false, fmt.Errorf("kingbase: read query response: %w", err)
		}
		if handled, err := c.handleAsync(typ, payload); handled {
			if err != nil {
				c.retire()
				return nil, false, err
			}
			continue
		}
		switch typ {
		case wire.MsgParseComplete, wire.MsgBindComplete, wire.MsgParameterDescription,
			wire.MsgCloseComplete:
			continue
		case wire.MsgRowDescription:
			columns, err := wire.DecodeRowDescription(payload)
			if err != nil {
				c.retire()
				return nil, false, fmt.Errorf("kingbase: malformed RowDescription: %w", err)
			}
			return columns, false, nil
		case wire.MsgNoData:
			// No result columns; Execute still follows with its completion.
			return nil, false, nil
		case wire.MsgCommandComplete, wire.MsgEmptyQueryResponse:
			return nil, true, c.drainToReady()
		case wire.MsgErrorResponse:
			serverErr := serverError(payload)
			return nil, true, commandError(serverErr, c.drainToReady())
		case wire.MsgCopyInResponse, wire.MsgCopyOutResponse, wire.MsgCopyData, wire.MsgCopyDone:
			c.retire()
			return nil, false, errUnexpectedCopyResponse
		default:
			c.retire()
			return nil, false, fmt.Errorf("kingbase: unexpected message %q before a result", typ)
		}
	}
}

// collectCommandResult consumes a command response through ReadyForQuery and
// returns the last completion tag. A trailing error wins over success. When
// capture is set, the first row of the appended RETURNING is decoded as the
// generated ID while remaining rows are drained.
func (c *conn) collectCommandResult(capture bool) (driver.Result, error) {
	result := &result{rowsAffected: -1}
	var firstErr error
	rows := 0
	for {
		typ, payload, err := c.reader.ReadMessage()
		if err != nil {
			c.retire()
			return nil, commandError(firstErr, fmt.Errorf("kingbase: read command response: %w", err))
		}
		if handled, err := c.handleAsync(typ, payload); handled {
			if err != nil {
				c.retire()
				return nil, commandError(firstErr, err)
			}
			continue
		}
		switch typ {
		case wire.MsgCommandComplete:
			tag, err := wire.DecodeCommandComplete(payload)
			if err != nil {
				c.retire()
				return nil, fmt.Errorf("kingbase: malformed CommandComplete: %w", err)
			}
			result.tag = tag
			if affected, ok := parseCommandTag(tag); ok {
				result.rowsAffected = affected
			} else {
				// Exec reports the final command tag, not a count left over
				// from an earlier statement in the same simple-query batch.
				result.rowsAffected = -1
			}
		case wire.MsgRowDescription:
			if !capture {
				continue
			}
			columns, err := wire.DecodeRowDescription(payload)
			if err != nil {
				c.retire()
				return nil, fmt.Errorf("kingbase: malformed RowDescription: %w", err)
			}
			if len(columns) != 1 {
				result.lastInsertIDErr = fmt.Errorf("%w: RETURNING returned %d columns", ErrLastInsertIDUnavailable, len(columns))
			}
		case wire.MsgDataRow:
			if !capture {
				continue
			}
			rows++
			if rows > 1 {
				result.lastInsertIDErr = fmt.Errorf("%w: RETURNING returned multiple rows", ErrLastInsertIDUnavailable)
				continue
			}
			columns, err := wire.DecodeDataRow(payload)
			if err != nil {
				c.retire()
				return nil, fmt.Errorf("kingbase: malformed DataRow: %w", err)
			}
			if len(columns) != 1 {
				result.lastInsertIDErr = fmt.Errorf("%w: RETURNING returned %d values", ErrLastInsertIDUnavailable, len(columns))
				continue
			}
			if columns[0].Null {
				result.lastInsertIDErr = fmt.Errorf("%w: generated ID is NULL", ErrLastInsertIDUnavailable)
				continue
			}
			id, err := parseGeneratedIDValue(columns[0].Data)
			if err != nil {
				result.lastInsertIDErr = err
				continue
			}
			result.lastInsertID = id
			result.lastInsertIDValid = true
		case wire.MsgEmptyQueryResponse, wire.MsgParseComplete, wire.MsgBindComplete,
			wire.MsgNoData, wire.MsgParameterDescription, wire.MsgCloseComplete:
			// Exec discards rows, for example INSERT ... RETURNING.
		case wire.MsgErrorResponse:
			if firstErr == nil {
				firstErr = serverError(payload)
			}
		case wire.MsgReadyForQuery:
			if err := c.setTxStatus(payload); err != nil {
				c.retire()
				return nil, err
			}
			c.endCommand()
			if firstErr != nil {
				return nil, firstErr
			}
			if capture && rows == 0 && result.lastInsertIDErr == nil {
				result.lastInsertIDErr = fmt.Errorf("%w: INSERT returned no generated ID", ErrLastInsertIDUnavailable)
			}
			return result, nil
		case wire.MsgCopyInResponse, wire.MsgCopyOutResponse, wire.MsgCopyData, wire.MsgCopyDone:
			c.retire()
			return nil, errUnexpectedCopyResponse
		default:
			c.retire()
			return nil, fmt.Errorf("kingbase: unexpected message %q during command", typ)
		}
	}
}

// drainToReady consumes the remaining command response through ReadyForQuery.
// Unexpected rows mean an additional result set, which this task does not
// consume, so the connection is retired instead of reused.
func (c *conn) drainToReady() error {
	var firstErr error
	for {
		typ, payload, err := c.reader.ReadMessage()
		if err != nil {
			c.retire()
			return commandError(firstErr, fmt.Errorf("kingbase: drain response: %w", err))
		}
		if handled, err := c.handleAsync(typ, payload); handled {
			if err != nil {
				c.retire()
				return commandError(firstErr, err)
			}
			continue
		}
		switch typ {
		case wire.MsgReadyForQuery:
			if err := c.setTxStatus(payload); err != nil {
				c.retire()
				return err
			}
			c.endCommand()
			return firstErr
		case wire.MsgErrorResponse:
			if firstErr == nil {
				firstErr = serverError(payload)
			}
		case wire.MsgCommandComplete, wire.MsgEmptyQueryResponse, wire.MsgParseComplete,
			wire.MsgBindComplete, wire.MsgNoData, wire.MsgParameterDescription,
			wire.MsgCloseComplete:
			continue
		case wire.MsgRowDescription, wire.MsgDataRow:
			// Additional result sets are legal; drain them instead of retiring.
			continue
		case wire.MsgCopyInResponse, wire.MsgCopyOutResponse, wire.MsgCopyData, wire.MsgCopyDone:
			c.retire()
			if firstErr == nil {
				firstErr = errUnexpectedCopyResponse
			}
			return firstErr
		default:
			c.retire()
			if firstErr == nil {
				firstErr = fmt.Errorf("kingbase: unexpected message %q while draining", typ)
			}
			return firstErr
		}
	}
}

// drainCurrentResult consumes rows of the current result set through its
// CommandComplete. It reports whether ReadyForQuery was already reached.
func (c *conn) drainCurrentResult() (bool, error) {
	for {
		typ, payload, err := c.reader.ReadMessage()
		if err != nil {
			c.retire()
			return false, fmt.Errorf("kingbase: drain rows: %w", err)
		}
		if handled, err := c.handleAsync(typ, payload); handled {
			if err != nil {
				c.retire()
				return false, err
			}
			continue
		}
		switch typ {
		case wire.MsgDataRow:
			continue
		case wire.MsgCommandComplete, wire.MsgEmptyQueryResponse:
			return false, nil
		case wire.MsgErrorResponse:
			return false, serverError(payload)
		case wire.MsgReadyForQuery:
			if err := c.setTxStatus(payload); err != nil {
				c.retire()
				return true, err
			}
			c.endCommand()
			return true, nil
		case wire.MsgRowDescription:
			c.retire()
			return false, errUnexpectedRowDescription
		case wire.MsgCopyInResponse, wire.MsgCopyOutResponse, wire.MsgCopyData, wire.MsgCopyDone:
			c.retire()
			return false, errUnexpectedCopyResponse
		default:
			c.retire()
			return false, fmt.Errorf("kingbase: unexpected message %q while draining rows", typ)
		}
	}
}

// result is one command completion. A generated ID is captured only when the
// caller requested it and the rewritten INSERT returned a row.
type result struct {
	// tag is the last command completion tag, kept so a caller can tell what the
	// server actually did (COMMIT answered with ROLLBACK is a rolled-back
	// transaction, not a committed one).
	tag               string
	rowsAffected      int64
	lastInsertID      int64
	lastInsertIDValid bool
	lastInsertIDErr   error
}

var _ driver.Result = (*result)(nil)

// LastInsertId reports the captured generated ID, or a typed unavailable or
// overflow error. It never substitutes a misleading zero.
func (r *result) LastInsertId() (int64, error) {
	if r.lastInsertIDErr != nil {
		return 0, r.lastInsertIDErr
	}
	if !r.lastInsertIDValid {
		return 0, ErrLastInsertIDUnavailable
	}
	return r.lastInsertID, nil
}

// RowsAffected returns the parsed affected-row count, or -1 when the tag does
// not carry one.
func (r *result) RowsAffected() (int64, error) {
	return r.rowsAffected, nil
}

// parseCommandTag extracts an affected-row count from a completion tag.
func parseCommandTag(tag string) (int64, bool) {
	fields := strings.Fields(tag)
	switch {
	case len(fields) == 3 && fields[0] == "INSERT":
		if affected, err := strconv.ParseInt(fields[2], 10, 64); err == nil {
			return affected, true
		}
	case len(fields) == 2:
		switch fields[0] {
		case "UPDATE", "DELETE", "SELECT", "MOVE", "FETCH", "COPY", "MERGE":
			if affected, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
				return affected, true
			}
		}
	}
	return -1, false
}
