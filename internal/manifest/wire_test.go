package manifest

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestValidateRequestID(t *testing.T) {
	quoted := func(value string) string {
		t.Helper()
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	for _, tt := range []struct {
		name  string
		id    string
		ok    bool
		limit bool
	}{
		{"empty string", `""`, true, false},
		{"string", `"request"`, true, false},
		{"max decoded ASCII", quoted(strings.Repeat("a", RequestIDBytes)), true, false},
		{"max escaped ASCII", `"` + strings.Repeat(`\u0061`, RequestIDBytes) + `"`, true, false},
		{"max escaped controls", quoted(strings.Repeat("\x00", RequestIDBytes)), true, false},
		{"max UTF8", quoted(strings.Repeat("é", RequestIDBytes/2)), true, false},
		{"max supplementary UTF8", quoted(strings.Repeat("😀", RequestIDBytes/4)), true, false},
		{"decoded ASCII overflow", quoted(strings.Repeat("a", RequestIDBytes+1)), false, true},
		{"decoded UTF8 overflow", quoted(strings.Repeat("é", RequestIDBytes/2+1)), false, true},
		{"escaped overflow", `"` + strings.Repeat(`\u0061`, RequestIDBytes+1) + `"`, false, true},
		{"valid surrogate pair", `"\ud83d\ude00"`, true, false},
		{"escaped slash", `"\/"`, true, false},
		{"literal backslash", `"\\ud800"`, true, false},
		{"replacement character", `"�"`, true, false},
		{"unpaired high surrogate", `"\ud800"`, false, false},
		{"unpaired low surrogate", `"\udc00"`, false, false},
		{"high surrogate with wrong pair", `"\ud800\u0061"`, false, false},
		{"invalid raw UTF8", "\"\xff\"", false, false},
		{"zero", "0", true, false},
		{"negative integer", "-42", true, false},
		{"maximum safe integer", "9007199254740991", true, false},
		{"minimum safe integer", "-9007199254740991", true, false},
		{"unsafe positive", "9007199254740992", false, false},
		{"unsafe negative", "-9007199254740992", false, false},
		{"integer overflow", "18446744073709551615", false, false},
		{"fraction", "1.5", false, false},
		{"decimal integer", "1.0", false, false},
		{"exponent", "1e2", false, false},
		{"leading zero", "01", false, false},
		{"plus", "+1", false, false},
		{"null", "null", false, false},
		{"boolean", "true", false, false},
		{"object", "{}", false, false},
		{"array", "[]", false, false},
		{"missing", "", false, false},
		{"JSON whitespace", " \t1\r\n", true, false},
		{"non JSON whitespace", "\u00a01", false, false},
		{"multiple values", `"first" "second"`, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRequestID(json.RawMessage(tt.id))
			if (err == nil) != tt.ok || errors.Is(err, ErrLimitExceeded) != tt.limit {
				t.Fatalf("ValidateRequestID() = %v, want valid=%v limit=%v", err, tt.ok, tt.limit)
			}
		})
	}
}
