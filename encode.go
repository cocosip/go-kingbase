package kingbase

import (
	"bytes"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/cocosip/go-kingbase/internal/wire"
)

// encodeParameter encodes one logical argument for a text-format Bind. The
// target type is inferred by the server because no parameter OIDs are sent;
// binary parameters and wrapper/default semantics are handled by the binding
// task. A []byte argument is spelled by encodeTextParameter, which knows the
// target type.
func encodeParameter(value any) ([]byte, error) {
	switch typed := value.(type) {
	case nil:
		return nil, nil
	case int64:
		return strconv.AppendInt(nil, typed, 10), nil
	case uint64:
		// Full-range unsigned values stay exact decimal text; no int64 cast.
		return strconv.AppendUint(nil, typed, 10), nil
	case float64:
		return strconv.AppendFloat(nil, typed, 'g', -1, 64), nil
	case bool:
		if typed {
			return []byte("true"), nil
		}
		return []byte("false"), nil
	case string:
		return []byte(typed), nil
	case VarChar:
		return []byte(typed), nil
	case VarCharMax:
		return []byte(typed), nil
	case NVarCharMax:
		return []byte(typed), nil
	case NChar:
		return []byte(typed), nil
	case DateTime1:
		return []byte(time.Time(typed).Format("2006-01-02 15:04:05.999999999Z07:00")), nil
	case []byte:
		// Raw bytes are the correct text spelling of a text-family target; the
		// bytea spelling is chosen by encodeTextParameter.
		return typed, nil
	case time.Time:
		// ponytail: always a zone-qualified timestamp; date/time targets are a
		// codec concern (T-009).
		return []byte(typed.Format("2006-01-02 15:04:05.999999999Z07:00")), nil
	default:
		return nil, fmt.Errorf("kingbase: unsupported parameter type %T", value)
	}
}

// encodePlanParameters encodes direct-statement parameters. An explicit
// qualified pg_catalog cast that resolves to one catalog identity names the
// target type; every other parameter keeps text encoding and server inference.
// The target names the text spelling of a []byte argument and, with binary
// parameters enabled, may select the verified binary layout. No OID is sent or
// assigned by type name alone.
func (c *conn) encodePlanParameters(values []driver.Value, targets map[int]targetRef) ([][]byte, []int16, error) {
	if c.catalog != nil && len(targets) != 0 {
		oids := make([]uint32, len(values))
		found := false
		for index, ref := range targets {
			if index < 1 || index > len(values) || ref.schema != schemaPGCatalog {
				continue
			}
			if oid, ok := c.catalog.lookup(ref.schema, ref.name); ok {
				oids[index-1] = oid
				found = true
			}
		}
		if found {
			return c.encodeParametersWithTypes(values, oids)
		}
	}
	return c.encodeParametersWithTypes(values, nil)
}

// encodeParametersWithTypes encodes a Bind batch for a prepared statement whose
// parameter OIDs are known. With binary parameters enabled, values whose target
// type has a verified binary layout are sent as binary and the rest stay text;
// the per-parameter format list makes the mixed batch explicit.
func (c *conn) encodeParametersWithTypes(values []driver.Value, oids []uint32) ([][]byte, []int16, error) {
	// The Bind message counts parameters and formats in an int16, so a larger
	// batch would wrap to a smaller count and desynchronize the server. Reject
	// it before anything is sent.
	if len(values) > wire.MaxShortCount {
		return nil, nil, fmt.Errorf("kingbase: %d parameters exceed the protocol limit of %d",
			len(values), wire.MaxShortCount)
	}
	params := make([][]byte, len(values))
	formats := make([]int16, len(values))
	useBinary := c.cfg != nil && c.cfg.BinaryParameters
	for i, value := range values {
		if useBinary && i < len(oids) && value != nil {
			data, ok, err := c.binaryParameter(oids[i], value)
			if err != nil {
				return nil, nil, err
			}
			if ok {
				params[i] = data
				formats[i] = 1
				continue
			}
		}
		data, format, err := c.encodeTextParameter(i, value, oids)
		if err != nil {
			return nil, nil, err
		}
		params[i] = data
		formats[i] = format
	}
	allText := true
	for _, format := range formats {
		if format != 0 {
			allText = false
			break
		}
	}
	if allText {
		return params, nil, nil
	}
	return params, formats, nil
}

// encodeTextParameter encodes one argument that the verified binary layout did
// not claim, and reports the parameter format it chose. A []byte argument is
// spelled by its target (see bytesTextPrefix); without a verified target the
// text bytes are sent when the text format can carry them and the binary
// payload otherwise.
func (c *conn) encodeTextParameter(index int, value driver.Value, oids []uint32) ([]byte, int16, error) {
	raw, ok := value.([]byte)
	if !ok {
		// A verified date target reads the text as a calendar date; sending a
		// zone-qualified timestamp would let the server truncate in the session
		// zone, which is a different day from the one the binary layout keeps.
		if moment, isMoment := parameterMoment(value); isMoment && c.dateTarget(index, oids) {
			return moment.AppendFormat(nil, dateLayouts[0]), 0, nil
		}
		data, err := encodeParameter(value)
		return data, 0, err
	}
	prefix, verified := c.bytesTextPrefix(index, oids)
	switch {
	case verified && prefix != "":
		if len(raw) == 0 {
			// An empty text value is the empty binary value; a bare prefix
			// would be a zero-digit hex literal.
			return raw, 0, nil
		}
		return appendHexLiteral(nil, prefix, raw), 0, nil
	case verified, textSafeBytes(raw):
		return raw, 0, nil
	}
	// The text format cannot carry these bytes (the server parses it as UTF-8
	// and rejects an embedded NUL), so send the value as the target type's
	// binary payload: every binary type takes its raw bytes. A fixed-width
	// numeric target would misread them, but passing such bytes to it is the
	// caller's error, and the text format could not carry them anyway.
	return raw, 1, nil
}

// parameterMoment returns the instant a time-valued parameter carries, for the
// drivers that wrap time.Time.
func parameterMoment(value driver.Value) (time.Time, bool) {
	switch typed := value.(type) {
	case time.Time:
		return typed, true
	case DateTime1:
		return time.Time(typed), true
	}
	return time.Time{}, false
}

// dateTarget reports whether the parameter's verified target is the calendar
// date type.
func (c *conn) dateTarget(index int, oids []uint32) bool {
	if index >= len(oids) || oids[index] == 0 {
		return false
	}
	schema, name, ok := c.codecName(oids[index])
	return ok && schema == schemaPGCatalog && name == pgTypeDate
}

// bytesTextPrefix reports how a verified target parses a []byte argument's text
// form: the bytea hex prefix for bytea/blob, the sys binary family's 0x prefix
// for binary/varbinary, and no prefix (the raw text spelling) for every other
// verified type.
func (c *conn) bytesTextPrefix(index int, oids []uint32) (prefix string, verified bool) {
	if index >= len(oids) || oids[index] == 0 {
		return "", false
	}
	schema, name, ok := c.codecName(oids[index])
	if !ok {
		return "", false
	}
	switch name {
	case pgTypeBytea:
		return `\x`, true
	case sysTypeBinary, sysTypeVarbinary:
		if schema == schemaSys {
			return "0x", true
		}
	}
	return "", true
}

// textSafeBytes reports whether an untargeted []byte can keep the text spelling.
// The text parameter format carries valid UTF-8 without an embedded NUL, and a
// backslash is excluded because a bytea target would read its text input as the
// escape format and silently decode `\\` and `\ooo` sequences.
func textSafeBytes(raw []byte) bool {
	return utf8.Valid(raw) && bytes.IndexByte(raw, 0) < 0 && bytes.IndexByte(raw, '\\') < 0
}

// appendHexLiteral appends the hex text literal <prefix><hex> of the bytes.
func appendHexLiteral(dst []byte, prefix string, raw []byte) []byte {
	dst = append(dst, prefix...)
	start := len(dst)
	dst = append(dst, make([]byte, hex.EncodedLen(len(raw)))...)
	hex.Encode(dst[start:], raw)
	return dst
}

// binaryParameter encodes one value in its target type's verified binary
// layout. A false boolean means "not handled here; use the text encoding".
func (c *conn) binaryParameter(oid uint32, value driver.Value) ([]byte, bool, error) {
	schema, name, ok := c.codecName(oid)
	if !ok || schema != schemaPGCatalog {
		return nil, false, nil
	}
	switch name {
	case pgTypeBool:
		return boolParameter(value)
	case pgTypeInt2, pgTypeInt4, pgTypeInt8, pgTypeOid, pgTypeXid, pgTypeCid:
		return integerParameter(name, value)
	case pgTypeFloat4, pgTypeFloat8:
		return floatParameter(name, value)
	case pgTypeText, pgTypeVarchar, pgTypeBpchar, pgTypeChar, pgTypeName, pgTypeJSON, pgTypeJSONB:
		return textParameter(name, value)
	case pgTypeBytea:
		return bytesParameter(value)
	case pgTypeTimestamp, pgTypeTimestamptz:
		return timestampParameter(name, value)
	case pgTypeDate:
		return dateParameter(value)
	}
	return nil, false, nil
}

func boolParameter(value driver.Value) ([]byte, bool, error) {
	flag, ok := value.(bool)
	if !ok {
		return nil, false, nil
	}
	if flag {
		return []byte{1}, true, nil
	}
	return []byte{0}, true, nil
}

func integerParameter(name string, value driver.Value) ([]byte, bool, error) {
	number, ok := value.(int64)
	if !ok {
		return nil, false, nil
	}
	switch name {
	case pgTypeInt2:
		if number < math.MinInt16 || number > math.MaxInt16 {
			return nil, false, fmt.Errorf("kingbase: parameter %d overflows int2", number)
		}
		return binary.BigEndian.AppendUint16(nil, uint16(number)), true, nil
	case pgTypeInt8:
		return binary.BigEndian.AppendUint64(nil, uint64(number)), true, nil
	case pgTypeOid, pgTypeXid, pgTypeCid:
		// System identifiers are unsigned 32-bit values.
		if number < 0 || number > math.MaxUint32 {
			return nil, false, fmt.Errorf("kingbase: parameter %d overflows oid", number)
		}
		return binary.BigEndian.AppendUint32(nil, uint32(number)), true, nil
	default:
		if number < math.MinInt32 || number > math.MaxInt32 {
			return nil, false, fmt.Errorf("kingbase: parameter %d overflows int4", number)
		}
		return binary.BigEndian.AppendUint32(nil, uint32(number)), true, nil
	}
}

func floatParameter(name string, value driver.Value) ([]byte, bool, error) {
	number, ok := value.(float64)
	if !ok {
		return nil, false, nil
	}
	if name == pgTypeFloat8 {
		return binary.BigEndian.AppendUint64(nil, math.Float64bits(number)), true, nil
	}
	converted := float32(number)
	if !math.IsInf(number, 0) && math.IsInf(float64(converted), 0) {
		return nil, false, fmt.Errorf("kingbase: parameter %v overflows real", number)
	}
	return binary.BigEndian.AppendUint32(nil, math.Float32bits(converted)), true, nil
}

func textParameter(name string, value driver.Value) ([]byte, bool, error) {
	text, ok := value.(string)
	if !ok {
		return nil, false, nil
	}
	if name == pgTypeJSONB {
		return append([]byte{1}, text...), true, nil
	}
	return []byte(text), true, nil
}

func bytesParameter(value driver.Value) ([]byte, bool, error) {
	bytes, ok := value.([]byte)
	if !ok {
		return nil, false, nil
	}
	return bytes, true, nil
}

func timestampParameter(name string, value driver.Value) ([]byte, bool, error) {
	moment, ok := value.(time.Time)
	if !ok {
		return nil, false, nil
	}
	// The wire carries an int64 of microseconds. UnixMicro wraps silently outside
	// that range, so an unrepresentable instant is rejected here instead of being
	// sent as a far-off timestamp.
	if !representableTimestamp(moment) {
		return nil, false, fmt.Errorf("kingbase: timestamp parameter %s overflows timestamp", moment)
	}
	micros := timestampParameterMicros(moment, name == pgTypeTimestamptz)
	return binary.BigEndian.AppendUint64(nil, uint64(micros)), true, nil
}

func dateParameter(value driver.Value) ([]byte, bool, error) {
	moment, ok := value.(time.Time)
	if !ok {
		return nil, false, nil
	}
	// A date is a calendar day, so the caller's wall-clock fields are kept.
	year, month, day := moment.Date()
	midnight := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	days := (midnight.Unix() - pgEpoch.Unix()) / 86400
	if days < math.MinInt32 || days > math.MaxInt32 {
		return nil, false, fmt.Errorf("kingbase: date parameter %s overflows date", moment)
	}
	return binary.BigEndian.AppendUint32(nil, uint32(int32(days))), true, nil
}

// timestampParameterMicros encodes a timestamp parameter as microseconds since
// the PG epoch. A timestamp without time zone carries the caller's wall-clock
// fields, so it is not converted through UTC; a timestamptz carries the instant.
func timestampParameterMicros(moment time.Time, withTimeZone bool) int64 {
	if !withTimeZone {
		moment = time.Date(moment.Year(), moment.Month(), moment.Day(),
			moment.Hour(), moment.Minute(), moment.Second(), moment.Nanosecond(), time.UTC)
	}
	return moment.UTC().UnixMicro() - pgEpoch.UnixMicro()
}

// timestampBounds are the outermost instants whose distance from the PG epoch
// fits in the int64 microseconds the wire format carries. Computing them from
// the limits rather than writing prose keeps the check exact at the boundary.
var (
	maxTimestampInstant = time.Unix(pgEpoch.Unix()+timestampMaxSeconds, timestampMaxNanos).UTC()
	minTimestampInstant = time.Unix(pgEpoch.Unix()+timestampMinSeconds, timestampMinNanos).UTC()
)

const (
	timestampMaxSeconds = int64(math.MaxInt64) / 1_000_000
	timestampMaxNanos   = int64(math.MaxInt64) % 1_000_000 * 1_000
	timestampMinSeconds = int64(math.MinInt64) / 1_000_000
	timestampMinNanos   = int64(math.MinInt64) % 1_000_000 * 1_000
)

// representableTimestamp reports whether moment fits the wire's int64
// microseconds, so an instant that UnixMicro would wrap is rejected.
func representableTimestamp(moment time.Time) bool {
	return !moment.Before(minTimestampInstant) && !moment.After(maxTimestampInstant)
}
