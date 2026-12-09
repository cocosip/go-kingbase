package kingbase

import "database/sql/driver"

// binaryBytes copies a binary payload so an empty value stays a non-nil slice:
// SQL NULL is nil, an empty byte string is not.
func binaryBytes(data []byte) []byte {
	return append(make([]byte, 0, len(data)), data...)
}

// decodeValue converts one result column with no catalog-verified codec: text
// stays a string and binary stays []byte. That is the documented treatment of an
// unknown, ambiguous or user-defined type.
func decodeValue(format int16, data []byte) driver.Value {
	if format == 1 {
		return binaryBytes(data)
	}
	return string(data)
}
