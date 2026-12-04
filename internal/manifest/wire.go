package manifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"unicode/utf8"
)

// ValidateRequestID accepts decoded UTF-8 string IDs of at most RequestIDBytes,
// or JSON integer tokens in the interoperable range [-(2^53-1), 2^53-1].
func ValidateRequestID(id json.RawMessage) error {
	id = bytes.Trim(id, " \t\r\n")
	if len(id) == 0 || !utf8.Valid(id) || !json.Valid(id) {
		return errors.New("invalid overlay request ID")
	}
	if id[0] == '"' {
		var decoded string
		if err := json.Unmarshal(id, &decoded); err != nil || !validIDSurrogates(id) {
			return errors.New("invalid overlay request ID")
		}
		if len(decoded) > RequestIDBytes {
			return ErrLimitExceeded
		}
		return nil
	}
	const maxSafeInteger = 1<<53 - 1
	value, err := strconv.ParseInt(string(id), 10, 64)
	if err != nil || value < -maxSafeInteger || value > maxSafeInteger {
		return errors.New("invalid overlay request ID")
	}
	return nil
}

// encoding/json substitutes lone UTF-16 surrogates instead of rejecting them.
// An ID must be round-trippable without silently changing its Unicode value.
func validIDSurrogates(id []byte) bool {
	for i := 1; i < len(id)-1; i++ {
		if id[i] != '\\' {
			continue
		}
		i++
		if id[i] != 'u' {
			continue
		}
		code, err := strconv.ParseUint(string(id[i+1:i+5]), 16, 16)
		if err != nil {
			return false
		}
		i += 4
		if code < 0xd800 || code > 0xdfff {
			continue
		}
		if code >= 0xdc00 || i+6 >= len(id)-1 || id[i+1] != '\\' || id[i+2] != 'u' {
			return false
		}
		low, err := strconv.ParseUint(string(id[i+3:i+7]), 16, 16)
		if err != nil || low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}
