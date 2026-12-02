package kingbase

import (
	"database/sql/driver"
	"encoding/binary"
	"math"
	"strconv"
)

// intervalBinaryValue decodes PostgreSQL's interval layout (int64 microseconds,
// int32 days, int32 months) into the default postgres-style text. The binary
// form carries no IntervalStyle, so this is the canonical component order and
// spelling rather than a copy of an arbitrary server style.
func intervalBinaryValue(data []byte) (string, bool) {
	if len(data) != 16 {
		return "", false
	}
	micros := int64(binary.BigEndian.Uint64(data[0:8]))
	if micros == math.MinInt64 {
		return "", false
	}
	days := int32(binary.BigEndian.Uint32(data[8:12]))
	months := int32(binary.BigEndian.Uint32(data[12:16]))

	years := months / 12
	remainingMonths := months % 12
	out := make([]byte, 0, 40)
	negative := false
	out, negative = appendIntervalUnit(out, int64(years), "year", "years", negative)
	out, negative = appendIntervalUnit(out, int64(remainingMonths), "mon", "mons", negative)
	out, negative = appendIntervalUnit(out, int64(days), "day", "days", negative)
	if micros != 0 {
		if len(out) != 0 {
			out = append(out, ' ')
		}
		out = appendIntervalTime(out, micros, negative)
	} else if len(out) == 0 {
		return "00:00:00", true
	}
	return string(out), true
}

func intervalValue(data []byte) (driver.Value, bool) {
	value, ok := intervalBinaryValue(data)
	if !ok {
		return nil, false
	}
	return value, true
}

// appendIntervalUnit writes one date component in the server's canonical
// spelling: the singular form only for exactly 1, and a '+' in front of a
// positive component whose immediate predecessor was negative. It reports
// whether this component is negative, which is what the next one looks at.
func appendIntervalUnit(out []byte, value int64, singular, plural string, previousNegative bool) ([]byte, bool) {
	if value == 0 {
		return out, previousNegative
	}
	if len(out) != 0 {
		out = append(out, ' ')
	}
	if value > 0 && previousNegative {
		out = append(out, '+')
	}
	out = strconv.AppendInt(out, value, 10)
	out = append(out, ' ')
	if value == 1 {
		out = append(out, singular...)
	} else {
		out = append(out, plural...)
	}
	return out, value < 0
}

// appendIntervalTime writes the time component; a positive time whose immediate
// predecessor was negative carries an explicit '+'.
func appendIntervalTime(out []byte, micros int64, previousNegative bool) []byte {
	if micros < 0 {
		out = append(out, '-')
		micros = -micros
	} else if previousNegative {
		out = append(out, '+')
	}
	hours := micros / microsPerHour
	minutes := (micros % microsPerHour) / microsPerMinute
	seconds := (micros % microsPerMinute) / microsPerSecond
	if hours < 10 {
		out = append(out, byte('0'+hours/10), byte('0'+hours%10))
	} else {
		out = strconv.AppendInt(out, hours, 10)
	}
	out = append(out, ':')
	out = appendTwoDigits(out, minutes)
	out = append(out, ':')
	out = appendTwoDigits(out, seconds)
	fraction := micros % microsPerSecond
	if fraction != 0 {
		out = append(out, '.')
		out = append(out,
			byte('0'+fraction/100000),
			byte('0'+fraction/10000%10),
			byte('0'+fraction/1000%10),
			byte('0'+fraction/100%10),
			byte('0'+fraction/10%10),
			byte('0'+fraction%10))
		for out[len(out)-1] == '0' {
			out = out[:len(out)-1]
		}
	}
	return out
}
