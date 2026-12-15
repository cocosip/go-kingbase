package wire

import (
	"bytes"
	"errors"
	"testing"
)

// wireJoin concatenates payload fragments in order.
func wireJoin(parts ...[]byte) []byte {
	var out []byte
	for _, part := range parts {
		out = append(out, part...)
	}
	return out
}

// wireWantError fails unless err is non-nil.
func wireWantError(t *testing.T, name string, err error) {
	t.Helper()
	if err == nil {
		t.Errorf("%s accepted a malformed payload", name)
	}
}

// TestDecodeStartupParamsMalformed pins every truncation and trailing-byte
// branch of the startup decoder.
func TestDecodeStartupParamsMalformed(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
	}{
		{"empty", nil},
		{"key without terminator", wireJoin(AppendInt32(nil, ProtocolVersion), []byte("user"))},
		{"value without terminator", wireJoin(AppendInt32(nil, ProtocolVersion), []byte("user\x00db"))},
		{"trailing bytes after terminator", wireJoin(EncodeStartupPayload(nil), []byte("x"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeStartupParams(tc.payload)
			wireWantError(t, tc.name, err)
		})
	}
}

// TestDecodeAuthenticationMalformed covers the truncation branches that the
// round-trip tests cannot reach.
func TestDecodeAuthenticationMalformed(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
	}{
		{"empty", nil},
		{"short code", []byte{0, 0, 0}},
		{"sasl without terminator", wireJoin(AppendInt32(nil, AuthSASL), []byte("SCRAM-SHA-256"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeAuthentication(tc.payload)
			wireWantError(t, tc.name, err)
		})
	}
}

// TestDecodeParameterStatusMalformed covers a missing name, a missing value and
// an over-long message.
func TestDecodeParameterStatusMalformed(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
	}{
		{"empty", nil},
		{"name without terminator", []byte("server_version")},
		{"value without terminator", []byte("server_version\x0012.1")},
		{"trailing bytes", []byte("server_version\x0012.1\x00x")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := DecodeParameterStatus(tc.payload)
			wireWantError(t, tc.name, err)
		})
	}
}

// TestDecodeBackendKeyDataMalformed covers both 32-bit truncations and trailing
// bytes.
func TestDecodeBackendKeyDataMalformed(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
	}{
		{"empty", nil},
		{"truncated pid", []byte{0, 1}},
		{"missing secret", AppendInt32(nil, 11)},
		{"trailing bytes", wireJoin(AppendInt32(AppendInt32(nil, 11), 22), []byte("x"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := DecodeBackendKeyData(tc.payload)
			wireWantError(t, tc.name, err)
		})
	}
}

// TestDecodeRowDescriptionTruncations cuts a well-formed row description at
// every field boundary so each decoder step's error branch is exercised.
func TestDecodeRowDescriptionTruncations(t *testing.T) {
	full := EncodeRowDescription([]ColumnDescription{{
		Name: "id", TableOID: 1, AttrNum: 2, TypeOID: 23, TypeLen: 4, TypeMod: -1, Format: 0,
	}})
	// The message layout is count(2) name(3) tableOID(4) attrNum(2) typeOID(4)
	// typeLen(2) typeMod(4) format(2): these cut points fall inside successive
	// fields.
	for _, cut := range []int{1, 6, 9, 11, 15, 17, 21} {
		if _, err := DecodeRowDescription(full[:cut]); err == nil {
			t.Errorf("DecodeRowDescription accepted a payload truncated to %d bytes", cut)
		}
	}
	if _, err := DecodeRowDescription(full); err != nil {
		t.Fatalf("DecodeRowDescription rejected a complete payload: %v", err)
	}
}

// TestDecodeDataRowMalformed covers the count, negative-length and truncated
// value branches.
func TestDecodeDataRowMalformed(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
	}{
		{"empty", nil},
		{"negative count", []byte{0xff, 0xff}},
		{"invalid value length", wireJoin(AppendInt16(nil, 1), AppendInt32(nil, -2))},
		{"truncated value", wireJoin(AppendInt16(nil, 1), AppendInt32(nil, 5), []byte("ab"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeDataRow(tc.payload)
			wireWantError(t, tc.name, err)
		})
	}
}

// TestDecodeCopyInResponseMalformed covers the format byte, count, negative
// count and per-column truncation branches, including the CopyOut alias.
func TestDecodeCopyInResponseMalformed(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
	}{
		{"empty", nil},
		{"missing count", []byte{0}},
		{"negative count", []byte{0, 0xff, 0xff}},
		{"truncated column format", []byte{0, 0, 1}},
		{"invalid column format", EncodeCopyInResponse(0, []int16{2})},
		{"trailing bytes", []byte{0, 0, 0, 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeCopyInResponse(tc.payload)
			wireWantError(t, tc.name, err)
		})
	}

	full := EncodeCopyInResponse(1, []int16{1, 0})
	decoded, err := DecodeCopyOutResponse(full)
	if err != nil || decoded.Format != 1 || len(decoded.ColumnFormats) != 2 || decoded.ColumnFormats[0] != 1 {
		t.Fatalf("DecodeCopyOutResponse = %+v, %v", decoded, err)
	}
	if _, err := DecodeCopyOutResponse(full[:2]); err == nil {
		t.Error("DecodeCopyOutResponse accepted a payload truncated after the format byte")
	}
}

// TestDecodeNotificationMalformed covers a truncated pid, channel and payload.
func TestDecodeNotificationMalformed(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
	}{
		{"empty", nil},
		{"missing channel", AppendInt32(nil, 7)},
		{"missing payload", wireJoin(AppendInt32(nil, 7), AppendString(nil, "chan"))},
		{"trailing bytes", wireJoin(EncodeNotificationResponse(7, "chan", "payload"), []byte("x"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeNotification(tc.payload)
			wireWantError(t, tc.name, err)
		})
	}

	empty, err := DecodeNotification(EncodeNotificationResponse(0, "", ""))
	if err != nil || empty.PID != 0 || empty.Channel != "" || empty.Payload != "" {
		t.Fatalf("DecodeNotification(empty strings) = %+v, %v", empty, err)
	}
}

// TestDecodeSASLInitialResponseRoundTrip covers the decoded data, the empty
// response and the omitted (-1) response.
func TestDecodeSASLInitialResponseRoundTrip(t *testing.T) {
	payload := EncodeSASLInitialResponse("SCRAM-SHA-256", []byte("n,,n=user,r=abc"))
	mechanism, data, err := DecodeSASLInitialResponse(payload)
	if err != nil || mechanism != "SCRAM-SHA-256" || string(data) != "n,,n=user,r=abc" {
		t.Fatalf("DecodeSASLInitialResponse = %q/%q, %v", mechanism, data, err)
	}

	mechanism, data, err = DecodeSASLInitialResponse(wireJoin(AppendString(nil, "SCRAM-SHA-256"), AppendInt32(nil, -1)))
	if err != nil || mechanism != "SCRAM-SHA-256" || data != nil {
		t.Fatalf("omitted response = %q/%q, %v", mechanism, data, err)
	}

	mechanism, data, err = DecodeSASLInitialResponse(EncodeSASLInitialResponse("SCRAM-SHA-256", nil))
	if err != nil || mechanism != "SCRAM-SHA-256" || len(data) != 0 {
		t.Fatalf("empty response = %q/%q, %v", mechanism, data, err)
	}
}

// TestDecodeSASLInitialResponseMalformed covers the mechanism, length and
// trailing-byte branches.
func TestDecodeSASLInitialResponseMalformed(t *testing.T) {
	mechanism := AppendString(nil, "SCRAM-SHA-256")
	cases := []struct {
		name    string
		payload []byte
	}{
		{"empty", nil},
		{"mechanism without terminator", []byte("SCRAM-SHA-256")},
		{"missing length", mechanism},
		{"negative length", wireJoin(mechanism, AppendInt32(nil, -2))},
		{"length past payload", wireJoin(mechanism, AppendInt32(nil, 2), []byte("a"))},
		{"length behind payload", wireJoin(mechanism, AppendInt32(nil, 1), []byte("ab"))},
		{"omitted response with trailing bytes", wireJoin(mechanism, AppendInt32(nil, -1), []byte("x"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := DecodeSASLInitialResponse(tc.payload)
			wireWantError(t, tc.name, err)
		})
	}
}

// TestDecodeParseMalformed covers both string truncations, the count and OID
// branches and trailing bytes.
func TestDecodeParseMalformed(t *testing.T) {
	prefix := AppendString(nil, "s1")
	cases := []struct {
		name    string
		payload []byte
	}{
		{"empty", nil},
		{"name without terminator", []byte("s1")},
		{"missing sql", prefix},
		{"missing count", wireJoin(prefix, AppendString(nil, "SELECT 1"))},
		{"negative count", wireJoin(prefix, AppendString(nil, "SELECT 1"), AppendInt16(nil, -1))},
		{"truncated oid", wireJoin(prefix, AppendString(nil, "SELECT 1"), AppendInt16(nil, 1), []byte{0, 0})},
		{"trailing bytes", wireJoin(EncodeParse("s1", "SELECT 1", nil), []byte("x"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, err := DecodeParse(tc.payload)
			wireWantError(t, tc.name, err)
		})
	}
}

// TestDecodeBindMalformed walks the decode order so every truncation branch of
// DecodeBind and its int16Slice helper is exercised.
func TestDecodeBindMalformed(t *testing.T) {
	prefix := wireJoin(AppendString(nil, ""), AppendString(nil, "s1"))
	cases := []struct {
		name    string
		payload []byte
	}{
		{"empty", nil},
		{"portal without terminator", []byte("p1")},
		{"statement without terminator", AppendString(nil, "p1")},
		{"missing format count", prefix},
		{"negative format count", wireJoin(prefix, AppendInt16(nil, -1))},
		{"truncated format", wireJoin(prefix, AppendInt16(nil, 2), AppendInt16(nil, 0))},
		{"missing parameter count", wireJoin(prefix, AppendInt16(nil, 0))},
		{"negative parameter count", wireJoin(prefix, AppendInt16(nil, 0), AppendInt16(nil, -1))},
		{"truncated parameter length", wireJoin(prefix, AppendInt16(nil, 0), AppendInt16(nil, 1), []byte{0, 0, 5})},
		{"invalid parameter length", wireJoin(prefix, AppendInt16(nil, 0), AppendInt16(nil, 1), AppendInt32(nil, -2))},
		{"truncated parameter value", wireJoin(prefix, AppendInt16(nil, 0), AppendInt16(nil, 1), AppendInt32(nil, 5), []byte("ab"))},
		{"missing result format count", wireJoin(prefix, AppendInt16(nil, 0), AppendInt16(nil, 0))},
		{"trailing bytes", wireJoin(EncodeBind("", "s1", nil, nil, nil), []byte("x"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, _, _, err := DecodeBind(tc.payload)
			wireWantError(t, tc.name, err)
		})
	}
}

// TestDecodeDescribeAndExecuteMalformed covers the kind/portal/name and maxRows
// truncations plus trailing bytes.
func TestDecodeDescribeAndExecuteMalformed(t *testing.T) {
	describe := []struct {
		name    string
		payload []byte
	}{
		{"describe empty", nil},
		{"describe kind only", []byte{'S'}},
		{"describe unknown kind", EncodeDescribe('X', "s1")},
		{"describe trailing bytes", wireJoin(EncodeDescribe('S', "s1"), []byte("x"))},
	}
	for _, tc := range describe {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := DecodeDescribe(tc.payload)
			wireWantError(t, tc.name, err)
		})
	}

	execute := []struct {
		name    string
		payload []byte
	}{
		{"execute empty", nil},
		{"execute missing max rows", AppendString(nil, "p1")},
		{"execute negative max rows", EncodeExecute("p1", -1)},
		{"execute trailing bytes", wireJoin(EncodeExecute("p1", 10), []byte("x"))},
	}
	for _, tc := range execute {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := DecodeExecute(tc.payload)
			wireWantError(t, tc.name, err)
		})
	}
}

// TestDecodeQueryAndPasswordMalformed covers the cstring error and trailing-byte
// branches of the two string decoders.
func TestDecodeQueryAndPasswordMalformed(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
	}{
		{"empty", nil},
		{"without terminator", []byte("SELECT 1")},
		{"trailing bytes", []byte("SELECT 1\x00x")},
	}
	for _, tc := range cases {
		t.Run("query "+tc.name, func(t *testing.T) {
			_, err := DecodeQuery(tc.payload)
			wireWantError(t, tc.name, err)
		})
		t.Run("password "+tc.name, func(t *testing.T) {
			_, err := DecodePasswordMessage(tc.payload)
			wireWantError(t, tc.name, err)
		})
	}
}

// TestDecodeCopyFailMalformed covers the truncation and trailing-byte branches.
func TestDecodeCopyFailMalformed(t *testing.T) {
	for _, payload := range [][]byte{nil, []byte("reason"), []byte("reason\x00x")} {
		if _, err := DecodeCopyFail(payload); err == nil {
			t.Errorf("DecodeCopyFail accepted %q", payload)
		}
	}
}

// TestDecodeParameterDescriptionRoundTrip covers the encoder, a positive OID
// list and its truncation branches.
func TestDecodeParameterDescriptionRoundTrip(t *testing.T) {
	decoded, err := DecodeParameterDescription(EncodeParameterDescription([]uint32{23, 25}))
	if err != nil || len(decoded) != 2 || decoded[0] != 23 || decoded[1] != 25 {
		t.Fatalf("DecodeParameterDescription = %v, %v", decoded, err)
	}
	empty, err := DecodeParameterDescription(EncodeParameterDescription(nil))
	if err != nil || len(empty) != 0 {
		t.Fatalf("DecodeParameterDescription(empty) = %v, %v", empty, err)
	}

	for _, payload := range [][]byte{
		nil,
		{0xff, 0xff},
		wireJoin(AppendInt16(nil, 2), AppendInt32(nil, 23)),
		wireJoin(EncodeParameterDescription([]uint32{23}), []byte("x")),
	} {
		if _, err := DecodeParameterDescription(payload); err == nil {
			t.Errorf("DecodeParameterDescription accepted %x", payload)
		}
	}
}

// TestDecodeCloseRoundTrip covers EncodeClose and all DecodeClose branches.
func TestDecodeCloseRoundTrip(t *testing.T) {
	kind, name, err := DecodeClose(EncodeClose('P', "portal"))
	if err != nil || kind != 'P' || name != "portal" {
		t.Fatalf("DecodeClose = %q/%q, %v", kind, name, err)
	}
	for _, payload := range [][]byte{nil, []byte{'S'}, EncodeClose('X', "portal"), []byte("S\x00x")} {
		if _, _, err := DecodeClose(payload); err == nil {
			t.Errorf("DecodeClose accepted %x", payload)
		}
	}
}

// TestEncodeAuthenticationHelpers covers the response encoders that the driver
// sends back to a scripted server.
func TestEncodeAuthenticationHelpers(t *testing.T) {
	if got := EncodeAuthenticationOk(); !bytes.Equal(got, AppendInt32(nil, AuthOK)) {
		t.Errorf("EncodeAuthenticationOk = %x", got)
	}

	auth, err := DecodeAuthentication(EncodeAuthenticationSASLFinal([]byte("v=signature")))
	if err != nil || auth.Code != AuthSASLFinal || string(auth.Data) != "v=signature" {
		t.Fatalf("SASLFinal = %+v, %v", auth, err)
	}

	salt := [4]byte{9, 8, 7, 6}
	auth, err = DecodeAuthentication(EncodeAuthenticationSM3(salt))
	if err != nil || auth.Code != AuthSM3 || !bytes.Equal(auth.Salt, salt[:]) {
		t.Fatalf("SM3 = %+v, %v", auth, err)
	}

	if got := EncodeSASLResponse([]byte("client-final")); string(got) != "client-final" {
		t.Errorf("EncodeSASLResponse = %q", got)
	}
	if got := EncodeCopyData([]byte("copy")); string(got) != "copy" {
		t.Errorf("EncodeCopyData = %q", got)
	}
}

// TestEncodeNoticeResponse covers the notice encoder through the error-field
// decoder.
func TestEncodeNoticeResponse(t *testing.T) {
	fields := []ErrorField{{Code: ErrorSeverity, Value: "WARNING"}}
	decoded, err := DecodeErrorFields(EncodeNoticeResponse(fields...))
	if err != nil || len(decoded) != 1 || decoded[0] != fields[0] {
		t.Fatalf("EncodeNoticeResponse = %+v, %v", decoded, err)
	}
}

// wireFailWriter fails every write so the writer's error branches run.
type wireFailWriter struct{ err error }

func (w wireFailWriter) Write([]byte) (int, error) { return 0, w.err }

// TestReadMessageTruncatedHeader covers a header split across reads.
func TestReadMessageTruncatedHeader(t *testing.T) {
	for _, data := range [][]byte{{'Z'}, {'Z', 0}, {'Z', 0, 0}, {'Z', 0, 0, 0}} {
		if _, _, err := NewReader(bytes.NewReader(data), 0).ReadMessage(); err == nil {
			t.Errorf("ReadMessage accepted a %d-byte header", len(data))
		}
	}
}

// TestWriterErrorPaths covers the write-error and flush branches of every Writer
// method.
func TestWriterErrorPaths(t *testing.T) {
	sentinel := errors.New("write failed")
	large := make([]byte, 1<<13) // Larger than bufio's buffer, so Write hits the peer directly.
	small := []byte("tiny")

	cases := []struct {
		name string
		call func(*Writer) error
	}{
		{"WriteMessage direct", func(w *Writer) error { return w.WriteMessage(MsgQuery, large) }},
		{"WriteMessage flush", func(w *Writer) error { return w.WriteMessage(MsgQuery, small) }},
		{"WriteBuffered direct", func(w *Writer) error { return w.WriteBuffered(MsgQuery, large) }},
		{"WriteStartup direct", func(w *Writer) error { return w.WriteStartup(large) }},
		{"WriteStartup flush", func(w *Writer) error { return w.WriteStartup(small) }},
		{"WriteRaw direct", func(w *Writer) error { return w.WriteRaw(large) }},
		{"WriteRaw flush", func(w *Writer) error { return w.WriteRaw(small) }},
		{"Flush", func(w *Writer) error {
			if err := w.WriteBuffered(MsgQuery, small); err != nil {
				t.Fatalf("WriteBuffered: %v", err)
			}
			return w.Flush()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(NewWriter(wireFailWriter{sentinel})); !errors.Is(err, sentinel) {
				t.Fatalf("error = %v, want %v", err, sentinel)
			}
		})
	}
}

// TestWriteBufferedAndStartupFrames pins the bytes each writer method emits and
// that WriteBuffered does not flush on its own.
func TestWriteBufferedAndStartupFrames(t *testing.T) {
	var buf bytes.Buffer
	writer := NewWriter(&buf)
	if err := writer.WriteBuffered(MsgBind, []byte("body")); err != nil {
		t.Fatalf("WriteBuffered: %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("WriteBuffered flushed %d bytes", buf.Len())
	}
	if err := writer.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if want := encodeMessage(MsgBind, []byte("body")); !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("buffered frame = %x, want %x", buf.Bytes(), want)
	}

	buf.Reset()
	startup := EncodeStartupPayload(nil)
	if err := writer.WriteStartup(startup); err != nil {
		t.Fatalf("WriteStartup: %v", err)
	}
	if want := encodeStartup(startup); !bytes.Equal(buf.Bytes(), want) {
		t.Errorf("startup frame = %x, want %x", buf.Bytes(), want)
	}

	buf.Reset()
	if err := writer.WriteRaw([]byte{'S'}); err != nil {
		t.Fatalf("WriteRaw: %v", err)
	}
	if !bytes.Equal(buf.Bytes(), []byte{'S'}) {
		t.Errorf("raw bytes = %x", buf.Bytes())
	}
}
