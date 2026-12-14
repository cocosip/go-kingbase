package kingbase

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/cocosip/go-kingbase/internal/wire"
)

var _ driver.SessionResetter = (*conn)(nil)

// resetCleanupCeiling bounds the rollback a checkout reset performs. A wedged
// server must not block a pool checkout forever, so the ceiling applies on top
// of the caller's context rather than instead of it.
const resetCleanupCeiling = 5 * time.Second

// sessionResetSQL restores the session baseline at checkout without
// deallocating prepared statements: role/session authorization, settings,
// cursors, LISTEN registrations, session advisory locks, cached plans and
// temporary tables. DISCARD ALL is intentionally not used because it would
// deallocate the prepared statements the pool reuses.
const sessionResetSQL = "SET SESSION AUTHORIZATION DEFAULT; RESET ALL; CLOSE ALL; UNLISTEN *; " +
	"SELECT pg_catalog.pg_advisory_unlock_all(); DISCARD PLANS; DISCARD TEMP"

// sessionStateStatementWords are the statement heads that can leave session
// state behind after their transaction ends.
var sessionStateStatementWords = map[string]bool{
	"set": true, "reset": true, "discard": true,
	"listen": true, "unlisten": true,
	"declare": true, "close": true, "prepare": true, "deallocate": true,
}

// sessionStateChangingSQL reports whether a statement can change session state
// that outlives the transaction: SET/RESET, LISTEN, cursors, temporary tables
// and the session-scoped advisory lock functions. Each statement of a batch is
// examined at its own start, so the SET keyword of an UPDATE does not count.
func sessionStateChangingSQL(query string) bool {
	tokens, err := tokenizeSQL(query)
	if err != nil {
		return false
	}
	statementStart := true
	for index, token := range tokens {
		if token.kind == sqlTokenPunctuation {
			statementStart = token.text == ";"
			continue
		}
		if token.kind != sqlTokenWord {
			statementStart = false
			continue
		}
		word := strings.ToLower(token.text)
		if statementStart {
			if sessionStateStatementWords[word] {
				return true
			}
			if word == "create" && index+1 < len(tokens) {
				next := tokens[index+1]
				if next.kind == sqlTokenWord {
					kind := strings.ToLower(next.text)
					if kind == "temp" || kind == "temporary" {
						return true
					}
				}
			}
		}
		switch word {
		case "set_config", "pg_advisory_lock", "pg_advisory_lock_shared":
			return true
		}
		statementStart = false
	}
	return false
}

// markSessionStateStatement records that the connection may now carry session
// state the next checkout must reset.
func (c *conn) markSessionStateStatement(query string) {
	if sessionStateChangingSQL(query) {
		c.sessionDirty.Store(true)
	}
}

// ResetSession returns a pooled connection to a reusable state before
// checkout. An open or failed transaction is rolled back, and a session that
// observed a state-changing statement gets the baseline reset; a connection
// whose bounded reset cannot restore an idle session is retired instead of
// reused. A pinned *sql.Conn keeps its state until it is released; this reset
// runs only when database/sql reuses a connection from the pool.
func (c *conn) ResetSession(ctx context.Context) error {
	if c.netConn == nil {
		return driver.ErrBadConn
	}
	if c.txStatus != wire.StatusIdle {
		resetCtx, cancel := context.WithTimeout(ctx, resetCleanupCeiling)
		defer cancel()
		if _, err := c.ExecContext(resetCtx, transactionVerb(c.mode, "ROLLBACK"), nil); err != nil {
			// database/sql only discards a connection for ErrBadConn, so any other
			// error would pool a connection that may still be inside a transaction.
			// Retire it instead of trusting the caller to notice.
			c.retire()
			return driver.ErrBadConn
		}
		if c.txStatus != wire.StatusIdle {
			c.retire()
			return driver.ErrBadConn
		}
	}
	if !c.sessionDirty.Load() {
		return nil
	}
	return c.resetSessionState(ctx)
}

// resetSessionState applies the documented baseline reset under the cleanup
// ceiling. Any failure retires the session: a connection whose state cannot be
// restored must not reach the next user.
func (c *conn) resetSessionState(ctx context.Context) error {
	resetCtx, cancel := context.WithTimeout(ctx, resetCleanupCeiling)
	defer cancel()
	rows, err := c.querySimple(resetCtx, sessionResetSQL)
	if err != nil {
		c.retire()
		return driver.ErrBadConn
	}
	values := make([]driver.Value, 1)
	for {
		err := rows.Next(values)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = rows.Close()
			c.retire()
			return driver.ErrBadConn
		}
	}
	if err := rows.Close(); err != nil {
		c.retire()
		return driver.ErrBadConn
	}
	if c.txStatus != wire.StatusIdle {
		c.retire()
		return driver.ErrBadConn
	}
	c.sessionDirty.Store(false)
	return nil
}
