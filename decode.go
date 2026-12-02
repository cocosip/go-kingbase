package kingbase

import "database/sql/driver"

// decodeValue converts one result column with no catalog-verified codec: text
// stays a string and binary stays []byte. That is the documented treatment of an
// unknown, ambiguous or user-defined type.
func decodeValue(format int16, data []byte) driver.Value {
	if format == 1 {
		return append([]byte(nil), data...)
	}
	return string(data)
}
