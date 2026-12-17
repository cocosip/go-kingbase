package kingbase

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"

	"github.com/cocosip/go-kingbase/internal/wire"
)

var _ driver.ConnBeginTx = (*conn)(nil)

// Begin starts a transaction with default options.
func (c *conn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

// BeginTx starts a transaction. The PG-wire profiles accept the four standard
// isolation levels and READ ONLY; anything else is rejected before sending.
func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.netConn == nil {
		return nil, driver.ErrBadConn
	}
	if c.txStatus != wire.StatusIdle {
		return nil, fmt.Errorf("kingbase: transaction already in progress")
	}
	beginSQL, err := beginStatement(c.mode, opts)
	if err != nil {
		return nil, err
	}
	if _, err := c.ExecContext(ctx, beginSQL, nil); err != nil {
		return nil, err
	}
	if c.txStatus != wire.StatusInTransaction {
		c.retire()
		return nil, fmt.Errorf("kingbase: server did not enter a transaction")
	}
	return &tx{conn: c, ctx: ctx}, nil
}

// beginStatement renders the BEGIN statement for the requested options.
// SQLServer compatibility mode requires BEGIN TRANSACTION; the accepted
// isolation/read-only suffix is the same as the other modes.
func beginStatement(mode CompatibilityMode, opts driver.TxOptions) (string, error) {
	keyword := "BEGIN"
	if mode == ModeSQLServer {
		keyword = "BEGIN TRANSACTION"
	}
	parts := []string{keyword}
	switch sql.IsolationLevel(opts.Isolation) {
	case sql.LevelDefault:
	case sql.LevelReadUncommitted:
		parts = append(parts, "ISOLATION LEVEL READ UNCOMMITTED")
	case sql.LevelReadCommitted:
		parts = append(parts, "ISOLATION LEVEL READ COMMITTED")
	case sql.LevelRepeatableRead:
		parts = append(parts, "ISOLATION LEVEL REPEATABLE READ")
	case sql.LevelSerializable:
		parts = append(parts, "ISOLATION LEVEL SERIALIZABLE")
	default:
		return "", fmt.Errorf("kingbase: unsupported isolation level %d", opts.Isolation)
	}
	if opts.ReadOnly {
		parts = append(parts, "READ ONLY")
	}
	return strings.Join(parts, " "), nil
}

type tx struct {
	conn *conn
	ctx  context.Context
}

var _ driver.Tx = (*tx)(nil)

// transactionVerb renders a terminal transaction word for the mode. The live
// V009R001C010 SQLServer-mode listener rejects a bare COMMIT/ROLLBACK, so that
// profile uses the TRANSACTION form.
func transactionVerb(mode CompatibilityMode, verb string) string {
	if mode == ModeSQLServer {
		return verb + " TRANSACTION"
	}
	return verb
}

// Commit commits the transaction under the context supplied to BeginTx. A
// retired connection is reported as ErrBadConn without replaying the COMMIT,
// since no statement was attempted. If the context is canceled before COMMIT
// is sent, no commit is attempted; if it fails after a send, the session is
// retired and the durable outcome is reported as uncertain.
func (t *tx) Commit() error {
	return t.conn.finishTransaction(t.ctx, transactionVerb(t.conn.mode, "COMMIT"))
}

// Rollback rolls the transaction back. When the transaction context has
// already been canceled, cleanup is detached so the server can still abort the
// open transaction instead of leaving it for the next borrower.
func (t *tx) Rollback() error {
	ctx := t.ctx
	if ctx.Err() != nil {
		ctx = context.WithoutCancel(ctx)
	}
	return t.conn.finishTransaction(ctx, transactionVerb(t.conn.mode, "ROLLBACK"))
}

func (c *conn) finishTransaction(ctx context.Context, command string) error {
	if c.netConn == nil {
		return driver.ErrBadConn
	}
	commandResult, err := c.ExecContext(ctx, command, nil)
	if err != nil {
		if ctx.Err() != nil {
			c.retire()
		}
		return err
	}
	if c.txStatus != wire.StatusIdle {
		c.retire()
		return fmt.Errorf("kingbase: transaction did not close after %s", command)
	}
	// The server answers COMMIT in a failed transaction with a ROLLBACK
	// completion tag. Reporting that as a successful commit would tell the
	// caller its writes are durable when they were discarded.
	if completed, ok := commandResult.(*result); ok &&
		strings.HasPrefix(strings.ToUpper(command), "COMMIT") &&
		strings.HasPrefix(strings.ToUpper(completed.tag), "ROLLBACK") {
		return fmt.Errorf("%w: %s", ErrTransactionRolledBack, command)
	}
	return nil
}
