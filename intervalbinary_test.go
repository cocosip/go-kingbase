package kingbase

import (
	"context"
	"database/sql"
	"encoding/binary"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

func intervalPayload(micros int64, days, months int32) []byte {
	data := make([]byte, 16)
	binary.BigEndian.PutUint64(data[:8], uint64(micros))
	binary.BigEndian.PutUint32(data[8:12], uint32(days))
	binary.BigEndian.PutUint32(data[12:16], uint32(months))
	return data
}

// TestIntervalValueAdapterRejectsMalformed pins the driver.Value adapter: a
// malformed layout reports no value instead of an empty interval.
func TestIntervalValueAdapterRejectsMalformed(t *testing.T) {
	if value, ok := intervalValue(nil); ok || value != nil {
		t.Fatalf("intervalValue(nil) = %#v, %v; want no value", value, ok)
	}
}

func TestIntervalBinaryMatchesText(t *testing.T) {
	fourHoursFiveMinutesSix := int64(4*60*60+5*60+6) * microsPerSecond
	cases := []struct {
		name   string
		micros int64
		days   int32
		months int32
		want   string
	}{
		{"mixed fields", fourHoursFiveMinutesSix, 3, 14, "1 year 2 mons 3 days 04:05:06"},
		{"negative components", -int64(1*60*60+2*60+3) * microsPerSecond, -2, -1, "-1 mons -2 days -01:02:03"},
		{"zero", 0, 0, 0, "00:00:00"},
		{"days only", 0, 1, 0, "1 day"},
		{"large hours", 25 * microsPerHour, 0, 0, "25:00:00"},
		{"fraction", 1*microsPerSecond + 123_400, 0, 0, "00:00:01.1234"},
		{"year only", 0, 0, 12, "1 year"},
		{"negative time only", -microsPerSecond, 0, 0, "-00:00:01"},
		// Spelled the way the server's interval_out prints them.
		{"negative day, positive time", fourHoursFiveMinutesSix, -1, 0, "-1 days +04:05:06"},
		{"positive day, negative time", -fourHoursFiveMinutesSix, 1, 0, "1 day -04:05:06"},
		{"negative month, positive day", fourHoursFiveMinutesSix, 3, -10, "-10 mons +3 days 04:05:06"},
		{"double negative months", 0, 0, -13, "-1 years -1 mons"},
	}
	for _, testCase := range cases {
		got, ok := intervalBinaryValue(intervalPayload(testCase.micros, testCase.days, testCase.months))
		if !ok || got != testCase.want {
			t.Errorf("%s: intervalBinaryValue = %q, %v, want %q", testCase.name, got, ok, testCase.want)
		}
	}
}

func TestIntervalBinaryRejectsMalformedLayout(t *testing.T) {
	if _, ok := intervalBinaryValue(make([]byte, 15)); ok {
		t.Error("short interval accepted")
	}
	if _, ok := intervalBinaryValue(intervalPayload(math.MinInt64, 0, 0)); ok {
		t.Error("minimum int64 time accepted")
	}
}

func TestIntervalBinaryMetadata(t *testing.T) {
	if !binaryLayoutKnown(ModePG, schemaPGCatalog, pgTypeInterval) {
		t.Fatal("interval binary layout is not known")
	}
	if got := scanType(ModePG, schemaPGCatalog, pgTypeInterval, 1); got != reflect.TypeOf("") {
		t.Errorf("interval binary scan type = %v, want string", got)
	}
}

func TestBinaryIntervalThroughRows(t *testing.T) {
	data := intervalPayload(int64(4*60*60+5*60+6)*microsPerSecond, 3, 14)
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		column := wire.ColumnDescription{Name: "i", TypeOID: 1186, TypeLen: 16, TypeMod: -1, Format: 1}
		if !serveUserSelect(peer, "SELECT i", column, data) {
			return
		}
		waitTerminate(peer)
	})
	db := sql.OpenDB(newConnector(peerConfig(t, srv, "")))
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got string
	if err := db.QueryRowContext(ctx, "SELECT i").Scan(&got); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if got != "1 year 2 mons 3 days 04:05:06" {
		t.Errorf("interval value = %q, want 1 year 2 mons 3 days 04:05:06", got)
	}
}

// TestIntervalStyleControlsPreparedFormat proves the prepared path requests
// interval text when the server does not report the postgres style, so the
// canonical binary spelling cannot disagree with a direct result.
func TestIntervalStyleControlsPreparedFormat(t *testing.T) {
	for _, tc := range []struct {
		name       string
		style      string
		exact      bool
		wantBinary bool
	}{
		{name: "postgres", style: "postgres", wantBinary: true},
		{name: "sql standard", style: "sql_standard"},
		{name: "missing report", exact: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := testpeer.Start(t, func(peer *testpeer.Conn) {
				if _, err := peer.ReadStartup(); err != nil {
					peer.Errorf("ReadStartup: %v", err)
					return
				}
				var err error
				if tc.exact {
					err = peer.StartupOKExact([][2]string{
						{"client_encoding", "UTF8"},
						{"DateStyle", "ISO"},
						{"standard_conforming_strings", "on"},
					})
				} else {
					err = peer.StartupOK([][2]string{{intervalStyleParameter, tc.style}})
				}
				if err != nil {
					peer.Errorf("StartupOK: %v", err)
					return
				}
				waitTerminate(peer)
			})
			physical, err := connectPeer(t, srv, "")
			if err != nil {
				t.Fatalf("Connect: %v", err)
			}
			verified := physical.binaryResultVerified(1186)
			if verified != tc.wantBinary {
				t.Errorf("binaryResultVerified(interval) = %t, want %t", verified, tc.wantBinary)
			}
			formats := physical.resultFormats([]wire.ColumnDescription{{
				Name: "i", TypeOID: 1186, TypeLen: 16, TypeMod: -1, Format: 0,
			}})
			gotBinary := len(formats) == 1 && formats[0] == 1
			if gotBinary != tc.wantBinary {
				t.Errorf("resultFormats = %v, want binary=%t", formats, tc.wantBinary)
			}
		})
	}
}

// TestIntervalStyleChangeRetiresConnection proves a mid-session change away
// from the canonical postgres interval spelling retires the connection so
// cached prepared result formats cannot mix binary and text spellings.
func TestIntervalStyleChangeRetiresConnection(t *testing.T) {
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		if _, ok := expectMessage(peer, wire.MsgQuery); !ok {
			return
		}
		if err := peer.WriteMessage(wire.MsgParameterStatus,
			wire.EncodeParameterStatus(intervalStyleParameter, "sql_standard")); err != nil {
			peer.Errorf("ParameterStatus: %v", err)
			return
		}
		_ = peer.CommandComplete("SET")
		_ = peer.ReadyForQuery(wire.StatusIdle)
		waitTerminate(peer)
	})
	physical, err := connectPeer(t, srv, "")
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if _, err := physical.ExecContext(context.Background(), "SET intervalstyle = 'sql_standard'", nil); err == nil ||
		!strings.Contains(err.Error(), "IntervalStyle") {
		t.Fatalf("Exec error = %v, want an unsupported IntervalStyle diagnostic", err)
	}
	if physical.netConn != nil {
		t.Error("connection was not retired after an IntervalStyle change")
	}
}
