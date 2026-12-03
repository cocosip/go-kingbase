// Package auth implements the client-side password authentication exchanges
// used by KingbaseES PG-wire profiles: SCRAM-SHA-256 (RFC 5802/7677) and the
// KingbaseES SM3 challenge. Cryptographic work is bounded and every server
// message is validated before use.
package auth

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// SCRAMMechanism is the SASL mechanism implemented by this package.
const SCRAMMechanism = "SCRAM-SHA-256"

// SCRAM work-factor and message bounds. A server proposing values outside
// these bounds is a protocol error rather than an invitation to burn CPU.
const (
	MinSCRAMIterations = 4096
	MaxSCRAMIterations = 1000000
	maxSCRAMNonceLen   = 2048
	maxSCRAMSaltLen    = 1024
	maxSCRAMMessageLen = 16 << 10
)

// SCRAMClient is a SCRAM-SHA-256 client without channel binding, which is the
// mechanism KingbaseES offers for password authentication.
type SCRAMClient struct {
	username string
	password string
	nonce    string

	clientFirstBare string
	serverSignature []byte
}

// NewSCRAMClient creates a client with a fresh random nonce. KingbaseES
// PG-wire clients send an empty user name because the server already knows it.
func NewSCRAMClient(username, password string) (*SCRAMClient, error) {
	raw := make([]byte, 18)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("auth: generate SCRAM nonce: %w", err)
	}
	return &SCRAMClient{
		username: username,
		password: password,
		nonce:    base64.RawStdEncoding.EncodeToString(raw),
	}, nil
}

// ClientFirst returns the SASL initial response.
func (c *SCRAMClient) ClientFirst() []byte {
	c.clientFirstBare = "n=" + escapeSCRAMUsername(c.username) + ",r=" + c.nonce
	return []byte("n,," + c.clientFirstBare)
}

// HandleServerFirst validates the server-first-message and returns the
// client-final-message.
func (c *SCRAMClient) HandleServerFirst(serverFirst []byte) ([]byte, error) {
	if c.clientFirstBare == "" {
		return nil, errors.New("auth: SCRAM client-first message was not generated")
	}
	if len(serverFirst) > maxSCRAMMessageLen {
		return nil, errors.New("auth: SCRAM server-first message is too large")
	}
	attributes, err := parseSCRAMAttributes(string(serverFirst))
	if err != nil {
		return nil, err
	}
	serverNonce := attributes["r"]
	saltBase64 := attributes["s"]
	iterationsText := attributes["i"]
	if serverNonce == "" || saltBase64 == "" || iterationsText == "" {
		return nil, errors.New("auth: SCRAM server-first message lacks r, s or i")
	}
	if len(serverNonce) > maxSCRAMNonceLen {
		return nil, errors.New("auth: SCRAM nonce is too long")
	}
	if !strings.HasPrefix(serverNonce, c.nonce) || len(serverNonce) == len(c.nonce) {
		return nil, errors.New("auth: SCRAM server nonce does not extend the client nonce")
	}
	salt, err := base64.StdEncoding.DecodeString(saltBase64)
	if err != nil {
		return nil, fmt.Errorf("auth: SCRAM salt is not valid base64: %w", err)
	}
	if len(salt) == 0 || len(salt) > maxSCRAMSaltLen {
		return nil, errors.New("auth: SCRAM salt length is out of bounds")
	}
	iterations, err := strconv.Atoi(iterationsText)
	if err != nil || iterations < MinSCRAMIterations || iterations > MaxSCRAMIterations {
		return nil, fmt.Errorf("auth: SCRAM iteration count %q is out of bounds", iterationsText)
	}

	saltedPassword, err := pbkdf2.Key(sha256.New, prepareSCRAMPassword(c.password), salt, iterations, sha256.Size)
	if err != nil {
		return nil, fmt.Errorf("auth: derive SCRAM salted password: %w", err)
	}
	clientKey := hmacSum(saltedPassword, "Client Key")
	storedKey := sha256.Sum256(clientKey)
	clientFinalWithoutProof := "c=biws,r=" + serverNonce
	authMessage := c.clientFirstBare + "," + string(serverFirst) + "," + clientFinalWithoutProof
	clientSignature := hmacSum(storedKey[:], authMessage)
	clientProof := make([]byte, len(clientKey))
	for i := range clientKey {
		clientProof[i] = clientKey[i] ^ clientSignature[i]
	}
	serverKey := hmacSum(saltedPassword, "Server Key")
	c.serverSignature = hmacSum(serverKey, authMessage)

	clientFinal := clientFinalWithoutProof + ",p=" + base64.StdEncoding.EncodeToString(clientProof)
	return []byte(clientFinal), nil
}

// VerifyServerFinal checks the server-final-message, including the server
// signature, before the connection is trusted.
func (c *SCRAMClient) VerifyServerFinal(serverFinal []byte) error {
	if len(serverFinal) > maxSCRAMMessageLen {
		return errors.New("auth: SCRAM server-final message is too large")
	}
	attributes, err := parseSCRAMAttributes(string(serverFinal))
	if err != nil {
		return err
	}
	if serverError := attributes["e"]; serverError != "" {
		return fmt.Errorf("auth: server rejected SCRAM authentication: %s", serverError)
	}
	signatureBase64 := attributes["v"]
	if signatureBase64 == "" {
		return errors.New("auth: SCRAM server-final message lacks a signature")
	}
	signature, err := base64.StdEncoding.DecodeString(signatureBase64)
	if err != nil {
		return fmt.Errorf("auth: SCRAM server signature is not valid base64: %w", err)
	}
	if len(c.serverSignature) == 0 {
		return errors.New("auth: no SCRAM server signature was expected")
	}
	if subtle.ConstantTimeCompare(signature, c.serverSignature) != 1 {
		return errors.New("auth: SCRAM server signature mismatch")
	}
	return nil
}

func hmacSum(key []byte, message string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(message))
	return mac.Sum(nil)
}

// prepareSCRAMPassword applies the SASLprep steps SCRAM relies on, following
// PostgreSQL's server behaviour: when the password is not valid UTF-8 or carries
// a code point SASLprep prohibits, the raw bytes are used unchanged instead of an
// error, because the server stored the password the same way and rejecting the
// credential would deny a login that works everywhere else.
//
// See the PostgreSQL SASL documentation: a password that is not valid UTF-8, or
// that contains a prohibited sequence, is used without SASLprep pre-processing.
//
// ponytail: full NFKC normalization and the bidirectional check are not applied.
// The standard library carries no normalization tables and the driver may not add
// a dependency, and the mapping below covers the steps that change a password
// rather than its encoding form. Apply both when a dependency is permitted.
func prepareSCRAMPassword(password string) string {
	if !utf8.ValidString(password) {
		return password
	}
	var out strings.Builder
	out.Grow(len(password))
	for _, char := range password {
		switch {
		case mappedToNothing(char):
			// Dropped entirely.
		case isNonASCIISpace(char):
			out.WriteByte(' ')
		case prohibitedCodePoint(char):
			// The server did not prepare this password either, so neither does
			// the client; normalizing it here would guarantee a mismatch.
			return password
		default:
			out.WriteRune(char)
		}
	}
	return out.String()
}

// isNonASCIISpace reports the RFC 3454 C.1.2 set, which SASLprep maps to a plain
// space.
func isNonASCIISpace(char rune) bool {
	switch char {
	case 0x00a0, 0x1680, 0x2000, 0x2001, 0x2002, 0x2003, 0x2004, 0x2005,
		0x2006, 0x2007, 0x2008, 0x2009, 0x200a, 0x200b, 0x202f, 0x205f, 0x3000:
		return true
	default:
		return false
	}
}

// mappedToNothing reports the RFC 3454 B.1 set: characters SASLprep removes
// before hashing.
func mappedToNothing(char rune) bool {
	switch char {
	case 0x00ad, 0x034f, 0x1806, 0x180b, 0x180c, 0x180d,
		0x200b, 0x200c, 0x200d, 0x2060, 0xfeff:
		return true
	}
	return char >= 0xfe00 && char <= 0xfe0f
}

// prohibitedCodePoint reports the RFC 3454 tables SASLprep forbids: C.2.1 and
// C.2.2 (control), C.3 (private use), C.4 and C.5 (non-character, surrogate),
// C.6 and C.7 (inappropriate for plain text or canonical representation), C.8
// (changes display direction) and C.9 (tagging).
func prohibitedCodePoint(char rune) bool {
	switch {
	case char <= 0x1f, char == 0x7f, // C.2.1 ASCII control
		char >= 0x80 && char <= 0x9f, // C.2.2 non-ASCII control
		char == 0x06dd, char == 0x070f, char == 0x180e,
		char == 0x2028, char == 0x2029,
		char >= 0x2061 && char <= 0x2063,
		char == 0x2065, char >= 0x206a && char <= 0x206f,
		char >= 0xfff9 && char <= 0xfffc,
		char >= 0x1d173 && char <= 0x1d17a,
		char >= 0xd800 && char <= 0xdfff,                               // C.5 surrogate
		char >= 0x2ff0 && char <= 0x2ffb,                               // C.7 canonical representation
		char == 0x0340, char == 0x0341, char == 0x200e, char == 0x200f, // C.8
		char >= 0x202a && char <= 0x202e,
		char == 0xe0001, char >= 0xe0020 && char <= 0xe007f, // C.9 tagging
		char >= 0xfdd0 && char <= 0xfdef, // C.4 non-characters
		char >= 0xe000 && char <= 0xf8ff, // C.3 private use
		char >= 0xf0000 && char <= 0xffffd,
		char >= 0x100000 && char <= 0x10fffd:
		return true
	}
	// C.4 continues with the last two code points of every plane.
	return char&0xffff >= 0xfffe && char >= 0x10000
}

func escapeSCRAMUsername(username string) string {
	return strings.NewReplacer("=", "=3D", ",", "=2C").Replace(username)
}

// parseSCRAMAttributes parses comma-separated one-letter attributes. Unknown
// attributes are ignored; duplicates and malformed entries are rejected.
func parseSCRAMAttributes(message string) (map[string]string, error) {
	attributes := make(map[string]string, 4)
	for _, part := range strings.Split(message, ",") {
		if part == "" {
			continue
		}
		name, value, ok := strings.Cut(part, "=")
		if !ok || name == "" {
			return nil, fmt.Errorf("auth: malformed SCRAM attribute %q", part)
		}
		if _, duplicate := attributes[name]; duplicate {
			return nil, fmt.Errorf("auth: duplicate SCRAM attribute %q", name)
		}
		if name == "m" {
			return nil, errors.New("auth: SCRAM mandatory extension is not supported")
		}
		attributes[name] = value
	}
	return attributes, nil
}
