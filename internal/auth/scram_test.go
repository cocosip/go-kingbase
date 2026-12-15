package auth

import (
	"encoding/base64"
	"strings"
	"testing"
)

// RFC 7677 section 3 test vector for SCRAM-SHA-256.
const (
	scramTestClientFirst = "n,,n=user,r=rOprNGfwEbeRWgbNEkqO"
	scramTestServerFirst = "r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0," +
		"s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096"
	scramTestClientFinal = "c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0," +
		"p=dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ="
	scramTestServerFinal = "v=6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4="
	scramTestPassword    = "pencil"
)

func newTestSCRAMClient() *SCRAMClient {
	return &SCRAMClient{
		username: "user",
		password: scramTestPassword,
		nonce:    "rOprNGfwEbeRWgbNEkqO",
	}
}

func TestSCRAMRFCVector(t *testing.T) {
	client := newTestSCRAMClient()
	if got := string(client.ClientFirst()); got != scramTestClientFirst {
		t.Fatalf("client-first = %q, want %q", got, scramTestClientFirst)
	}
	final, err := client.HandleServerFirst([]byte(scramTestServerFirst))
	if err != nil {
		t.Fatalf("HandleServerFirst: %v", err)
	}
	if string(final) != scramTestClientFinal {
		t.Fatalf("client-final = %q, want %q", final, scramTestClientFinal)
	}
	if err := client.VerifyServerFinal([]byte(scramTestServerFinal)); err != nil {
		t.Fatalf("VerifyServerFinal: %v", err)
	}
}

// TestSCRAMPasswordAppliesMappingTables proves the SASLprep mapping steps are
// applied to the password before it is hashed: a soft hyphen disappears and a
// non-ASCII space becomes a plain space, so a password the server prepared
// matches.
func TestSCRAMPasswordAppliesMappingTables(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		input string
		want  string
	}{
		{"ascii unchanged", scramTestPassword, scramTestPassword},
		{"soft hyphen dropped", "pen\u00adcil", "pencil"},
		{"zero width space dropped", "pen\u200bcil", "pencil"},
		{"zwj dropped", "pen\u200dcil", "pencil"},
		{"bom dropped", "pen\ufeffcil", "pencil"},
		{"nbsp becomes space", "pen\u00a0cil", "pen cil"},
		{"ideographic space", "pen\u3000cil", "pen cil"},
		{"narrow nbsp", "pen\u202fcil", "pen cil"},
		{"accented kept", "pençil", "pençil"},
		{"emoji kept", "pencil🔑", "pencil🔑"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			got := PrepareSCRAMPassword(testCase.input)
			if got != testCase.want {
				t.Errorf("PrepareSCRAMPassword(%q) = %q, want %q", testCase.input, got, testCase.want)
			}
		})
	}
}

// TestSCRAMPasswordKeepsProhibitedInputRaw proves a password carrying a control,
// private-use, surrogate or tagging character is used unchanged, exactly as the
// PostgreSQL server stored it. Rejecting it, or normalizing it, would deny a
// login that works with every other client.
func TestSCRAMPasswordKeepsProhibitedInputRaw(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		input string
	}{
		{"ascii control", "pencil\x00"},
		{"tab", "pen\tcil"},
		{"delete", "pencil\x7f"},
		{"c1 control", "pen\u0085cil"},
		{"private use", "pen\ue000cil"},
		{"non-character", "pen\ufdd0cil"},
		{"bmp non-character FFFE", "pen\ufffecil"},
		{"bmp non-character FFFF", "pen\uffffcil"},
		{"mapped plus prohibited", "pen\u00adcil\ufffe"},
		{"bidi override", "pen\u202ecil"},
		{"left-to-right mark", "pen\u200ecil"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if got := PrepareSCRAMPassword(testCase.input); got != testCase.input {
				t.Fatalf("PrepareSCRAMPassword(%q) = %q, want the raw password", testCase.input, got)
			}
		})
	}
	// Invalid UTF-8 is likewise used unchanged.
	invalid := "pen\xffcil"
	if got := PrepareSCRAMPassword(invalid); got != invalid {
		t.Fatalf("PrepareSCRAMPassword(invalid UTF-8) = %q, want the raw bytes", got)
	}
}

// TestSCRAMRFCVectorStillMatches proves the RFC 7677 vector is unchanged by the
// preparation step: an ASCII password prepares to itself.
func TestSCRAMRFCVectorStillMatches(t *testing.T) {
	if got := PrepareSCRAMPassword(scramTestPassword); got != scramTestPassword {
		t.Fatalf("PrepareSCRAMPassword(%q) = %q; the RFC vector password must prepare to itself", scramTestPassword, got)
	}
}

func TestSCRAMServerFinalError(t *testing.T) {
	client := newTestSCRAMClient()
	client.ClientFirst()
	if _, err := client.HandleServerFirst([]byte(scramTestServerFirst)); err != nil {
		t.Fatalf("HandleServerFirst: %v", err)
	}
	if err := client.VerifyServerFinal([]byte("e=invalid-proof")); err == nil ||
		!strings.Contains(err.Error(), "invalid-proof") {
		t.Fatalf("error = %v, want server-side rejection message", err)
	}
}

func TestSCRAMServerSignatureMismatch(t *testing.T) {
	client := newTestSCRAMClient()
	client.ClientFirst()
	if _, err := client.HandleServerFirst([]byte(scramTestServerFirst)); err != nil {
		t.Fatalf("HandleServerFirst: %v", err)
	}
	wrong := "v=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	if err := client.VerifyServerFinal([]byte(wrong)); err == nil ||
		!strings.Contains(err.Error(), "signature mismatch") {
		t.Fatalf("error = %v, want signature mismatch", err)
	}
}

func TestSCRAMRejectsMalformedServerFirst(t *testing.T) {
	cases := []struct {
		name    string
		message string
		want    string
	}{
		{"nonce mismatch", "r=otherNonce,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096", "nonce"},
		{"nonce extension missing", "r=rOprNGfwEbeRWgbNEkqO,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096", "nonce"},
		{"low iterations", "r=rOprNGfwEbeRWgbNEkqOAAAA,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=1000", "iteration"},
		{"high iterations", "r=rOprNGfwEbeRWgbNEkqOAAAA,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=1000001", "iteration"},
		{"bad salt", "r=rOprNGfwEbeRWgbNEkqOAAAA,s=%%%,i=4096", "base64"},
		{"missing attribute", "r=rOprNGfwEbeRWgbNEkqOAAAA,i=4096", "lacks"},
		{"duplicate attribute", "r=a,r=b,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096", "duplicate"},
		{"mandatory extension", "m=ext,r=rOprNGfwEbeRWgbNEkqOAAAA,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096", "extension"},
		{"malformed attribute", "r", "malformed"},
		{"oversized", "r=" + strings.Repeat("x", maxSCRAMMessageLen), "too large"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestSCRAMClient()
			client.ClientFirst()
			_, err := client.HandleServerFirst([]byte(tc.message))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestSCRAMRequiresClientFirst(t *testing.T) {
	client := newTestSCRAMClient()
	if _, err := client.HandleServerFirst([]byte(scramTestServerFirst)); err == nil ||
		!strings.Contains(err.Error(), "client-first") {
		t.Fatalf("error = %v, want client-first ordering error", err)
	}
}

func TestSCRAMUsernameEscaping(t *testing.T) {
	client, err := NewSCRAMClient("a=b,c", "pw")
	if err != nil {
		t.Fatalf("NewSCRAMClient: %v", err)
	}
	if first := string(client.ClientFirst()); !strings.HasPrefix(first, "n,,n=a=3Db=2Cc,r=") {
		t.Errorf("client-first = %q, want escaped user name", first)
	}
}

func TestNewSCRAMClientRandomNonce(t *testing.T) {
	first, err := NewSCRAMClient("", "pw")
	if err != nil {
		t.Fatalf("NewSCRAMClient: %v", err)
	}
	second, err := NewSCRAMClient("", "pw")
	if err != nil {
		t.Fatalf("NewSCRAMClient: %v", err)
	}
	firstMessage := string(first.ClientFirst())
	if firstMessage == string(second.ClientFirst()) {
		t.Fatal("two clients generated the same nonce")
	}
	if !strings.HasPrefix(firstMessage, "n,,n=,r=") {
		t.Errorf("client-first = %q, want empty user name", firstMessage)
	}
}

// TestSCRAMServerFirstBounds covers the nonce and salt size limits that reject
// a server trying to make the client hash an unreasonable amount of data.
func TestSCRAMServerFirstBounds(t *testing.T) {
	cases := []struct {
		name    string
		message string
		want    string
	}{
		{
			name:    "nonce too long",
			message: "r=" + strings.Repeat("x", maxSCRAMNonceLen+1) + ",s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096",
			want:    "nonce is too long",
		},
		{
			name: "salt too long",
			message: "r=" + newTestSCRAMClient().nonce + "A,s=" +
				base64.StdEncoding.EncodeToString(make([]byte, maxSCRAMSaltLen+1)) + ",i=4096",
			want: "salt length",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestSCRAMClient()
			client.ClientFirst()
			_, err := client.HandleServerFirst([]byte(tc.message))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

// TestSCRAMVerifyServerFinalMalformed covers every rejection branch of the
// server-final check: oversize, malformed attributes, missing signature, bad
// base64, an unsolicited signature and a too-large message.
func TestSCRAMVerifyServerFinalMalformed(t *testing.T) {
	cases := []struct {
		name    string
		message string
		// handshake runs the client up to a derived server signature.
		handshake bool
		want      string
	}{
		{"oversized", "v=" + strings.Repeat("x", maxSCRAMMessageLen), true, "too large"},
		{"malformed attribute", "v", true, "malformed"},
		{"missing signature", ",,", true, "lacks a signature"},
		{"bad base64", "v=%%%", true, "not valid base64"},
		{"unsolicited signature", "v=AAAA", false, "no SCRAM server signature was expected"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestSCRAMClient()
			client.ClientFirst()
			if tc.handshake {
				if _, err := client.HandleServerFirst([]byte(scramTestServerFirst)); err != nil {
					t.Fatalf("HandleServerFirst: %v", err)
				}
			}
			err := client.VerifyServerFinal([]byte(tc.message))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
		})
	}
}
