package kingbase

import (
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

// TestParameterCountLimitFailsBeforeSend proves a parameter batch larger than the
// protocol's int16 count is rejected before anything reaches the wire, rather
// than wrapping to a smaller count and desynchronizing the server.
func TestParameterCountLimitFailsBeforeSend(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = physical.Close() }()

	values := make([]driver.Value, wire.MaxShortCount+1)
	for i := range values {
		values[i] = int64(i)
	}
	_, _, err = physical.encodePlanParameters(values, nil)
	if err == nil || !strings.Contains(err.Error(), "protocol limit") {
		t.Fatalf("encodePlanParameters error = %v, want a protocol limit error", err)
	}
	if physical.netConn == nil {
		t.Error("the oversized batch retired the connection instead of failing before send")
	}
	// The largest legal batch still encodes.
	legal := make([]driver.Value, wire.MaxShortCount)
	for i := range legal {
		legal[i] = int64(i)
	}
	if params, _, err := physical.encodePlanParameters(legal, nil); err != nil || len(params) != wire.MaxShortCount {
		t.Fatalf("encodePlanParameters(%d) = %d params, %v", wire.MaxShortCount, len(params), err)
	}
}
