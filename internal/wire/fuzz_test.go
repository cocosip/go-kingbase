package wire

import "testing"

// FuzzDecodeErrorFields checks that arbitrary ErrorResponse payloads are either
// rejected or decoded into non-zero field codes, never a panic.
func FuzzDecodeErrorFields(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0})
	f.Add([]byte("SERROR\x00C25006\x00Mboom\x00\x00"))
	f.Add([]byte("Ddetail\x00Hhint\x00P1\x00\x00"))
	f.Fuzz(func(t *testing.T, payload []byte) {
		fields, err := DecodeErrorFields(payload)
		if err != nil {
			return
		}
		for _, field := range fields {
			if field.Code == 0 {
				t.Fatalf("decoded a zero field code from %q", payload)
			}
		}
	})
}
