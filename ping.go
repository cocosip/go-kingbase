package kingbase

import (
	"context"
	"database/sql/driver"

	"github.com/cocosip/go-kingbase/internal/wire"
)

var (
	_ driver.Pinger    = (*conn)(nil)
	_ driver.Validator = (*conn)(nil)
)

// Ping verifies that the physical connection still answers. A failed ping is
// reported as-is; the connection is retired by the failing command path.
func (c *conn) Ping(ctx context.Context) error {
	rows, err := c.QueryContext(ctx, "SELECT 1", nil)
	if err != nil {
		return err
	}
	return rows.Close()
}

// IsValid reports whether the connection can be reused without a round trip.
// A connection with an open transaction, a retired socket, an unknown
// transaction state or a result/COPY stream still owning the wire is not
// reusable.
func (c *conn) IsValid() bool {
	if c.netConn == nil || c.txStatus != wire.StatusIdle {
		return false
	}
	return c.currentRows() == nil && c.currentCopy() == nil
}
