package kingbase

import (
	"context"
	"database/sql"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/cocosip/go-kingbase/internal/testpeer"
	"github.com/cocosip/go-kingbase/internal/wire"
)

func inetPayload(family, bits, isCIDR byte, address net.IP) []byte {
	data := []byte{family, bits, isCIDR, byte(len(address))}
	return append(data, address...)
}

// TestInetValueAdapterRejectsMalformed pins the driver.Value adapter: a
// malformed layout reports no value instead of an empty address.
func TestInetValueAdapterRejectsMalformed(t *testing.T) {
	if value, ok := inetValue(pgTypeInet, nil); ok || value != nil {
		t.Fatalf("inetValue(nil) = %#v, %v; want no value", value, ok)
	}
}

func TestInetBinaryMatchesText(t *testing.T) {
	ipv4 := net.ParseIP("192.0.2.1").To4()
	ipv6 := net.ParseIP("2001:db8::1").To16()
	cases := []struct {
		name  string
		data  []byte
		want  string
		field string
	}{
		{"inet v4 prefix", inetPayload(inetFamilyIPv4, 24, 0, ipv4), "192.0.2.1/24", pgTypeInet},
		{"inet v4 full", inetPayload(inetFamilyIPv4, 32, 0, ipv4), "192.0.2.1", pgTypeInet},
		{"cidr v4 full", inetPayload(inetFamilyIPv4, 32, 1, ipv4), "192.0.2.1/32", pgTypeCidr},
		{"inet v6 prefix", inetPayload(inetFamilyIPv6, 64, 0, ipv6), "2001:db8::1/64", pgTypeInet},
		{"inet v6 full", inetPayload(inetFamilyIPv6, 128, 0, ipv6), "2001:db8::1", pgTypeInet},
		{"cidr v6 full", inetPayload(inetFamilyIPv6, 128, 1, ipv6), "2001:db8::1/128", pgTypeCidr},
	}
	for _, testCase := range cases {
		got, ok := inetBinaryValue(testCase.field, testCase.data)
		if !ok || got != testCase.want {
			t.Errorf("%s: inetBinaryValue = %q, %v, want %q", testCase.name, got, ok, testCase.want)
		}
		if value, ok := inetValue(testCase.field, testCase.data); !ok || value != testCase.want {
			t.Errorf("%s: inetValue = %#v, %v, want %q", testCase.name, value, ok, testCase.want)
		}
	}
}

// TestInetBinaryKeepsIPv6FamilyText proves an IPv6 value keeps its IPv6 spelling.
// net.IP.String collapses an IPv4-mapped address to a bare dotted quad, which
// would make the same payload read differently from the text format and turn a
// legal `::ffff:1.2.3.4/120` into `1.2.3.4/120`.
func TestInetBinaryKeepsIPv6FamilyText(t *testing.T) {
	mapped := net.ParseIP("::ffff:1.2.3.4").To16()
	for _, testCase := range []struct {
		name string
		data []byte
		want string
	}{
		{"v4-mapped full", inetPayload(inetFamilyIPv6, 128, 0, mapped), "::ffff:1.2.3.4"},
		{"v4-mapped prefix", inetPayload(inetFamilyIPv6, 120, 0, mapped), "::ffff:1.2.3.4/120"},
		{"v4-mapped cidr", inetPayload(inetFamilyIPv6, 120, 1, mapped), "::ffff:1.2.3.4/120"},
		{"loopback", inetPayload(inetFamilyIPv6, 128, 0, net.ParseIP("::1").To16()), "::1"},
	} {
		got, ok := inetBinaryValue(pgTypeInet, testCase.data)
		if !ok || got != testCase.want {
			t.Errorf("%s: inetBinaryValue = %q, %v, want %q (the IPv6 family must not be collapsed to IPv4 text)",
				testCase.name, got, ok, testCase.want)
		}
	}
}

func TestInetBinaryRejectsMalformedLayout(t *testing.T) {
	ipv4 := net.ParseIP("192.0.2.1").To4()
	valid := inetPayload(inetFamilyIPv4, 24, 0, ipv4)
	cases := map[string][]byte{
		"short":          valid[:3],
		"bad family":     inetPayload(1, 24, 0, ipv4),
		"bits overflow":  inetPayload(inetFamilyIPv4, 33, 0, ipv4),
		"bad flag":       inetPayload(inetFamilyIPv4, 24, 2, ipv4),
		"bad addr len":   append([]byte{inetFamilyIPv4, 24, 0, 5}, ipv4...),
		"truncated data": valid[:len(valid)-1],
	}
	for name, data := range cases {
		if value, ok := inetBinaryValue(pgTypeInet, data); ok {
			t.Errorf("%s: inetBinaryValue = %q, true, want false", name, value)
		}
	}
	if _, ok := inetBinaryValue(pgTypeInet, inetPayload(inetFamilyIPv6, 64, 0, ipv4)); ok {
		t.Error("IPv4 address accepted for IPv6 family")
	}
}

func TestInetBinaryMetadata(t *testing.T) {
	for _, name := range []string{pgTypeInet, pgTypeCidr} {
		if !binaryLayoutKnown(ModePG, schemaPGCatalog, name) {
			t.Errorf("%s binary layout is not known", name)
		}
		if got := scanType(ModePG, schemaPGCatalog, name, 1); got != reflect.TypeOf("") {
			t.Errorf("%s binary scan type = %v, want string", name, got)
		}
	}
}

func TestBinaryInetThroughRows(t *testing.T) {
	data := inetPayload(inetFamilyIPv4, 24, 0, net.ParseIP("192.0.2.1").To4())
	srv := testpeer.Start(t, func(peer *testpeer.Conn) {
		if !startupOK(peer) {
			return
		}
		column := wire.ColumnDescription{Name: "a", TypeOID: 869, TypeLen: -1, TypeMod: -1, Format: 1}
		if !serveUserSelect(peer, "SELECT a", column, data) {
			return
		}
		waitTerminate(peer)
	})
	db := sql.OpenDB(newConnector(peerConfig(t, srv, "")))
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got string
	if err := db.QueryRowContext(ctx, "SELECT a").Scan(&got); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if got != "192.0.2.1/24" {
		t.Errorf("inet value = %q, want 192.0.2.1/24", got)
	}
}
