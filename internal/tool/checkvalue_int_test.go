package tool

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

// type: int used to be validated through float64, which is wrong in two
// directions: 2^53+1 was accepted after being rounded to a different number
// (the tool then received the literal through SRCOS_PARAM_*, so what was
// validated and what ran disagreed), and int64 overflow was undefined.
func TestIntegerOfKeepsExactValues(t *testing.T) {
	cases := []struct {
		name    string
		in      any
		want    int64
		wantErr string // substring of the error; empty means "must be accepted"
	}{
		{"2^53+1 stays exact", json.Number("9007199254740993"), 9007199254740993, ""},
		{"2^53 stays exact", json.Number("9007199254740992"), 9007199254740992, ""},
		{"fractional literal rejected", json.Number("9007199254740992.5"), 0, "want an integer"},
		{"int64 max accepted", json.Number("9223372036854775807"), math.MaxInt64, ""},
		{"int64 min accepted", json.Number("-9223372036854775808"), math.MinInt64, ""},
		{"int64 max+1 rejected", json.Number("9223372036854775808"), 0, "64-bit"},
		{"int64 min-1 rejected", json.Number("-9223372036854775809"), 0, "64-bit"},
		{"go int", 12, 12, ""},
		{"go int64", int64(math.MaxInt64), math.MaxInt64, ""},
		{"whole float64", float64(12), 12, ""},
		{"fractional float64", 12.5, 0, "want an integer"},
		{"exponential overflow", json.Number("1e400"), 0, "64-bit"},
		{"string integer", "12", 12, ""},
		{"string with a decimal point (backward compatible)", "12.0", 12, ""},
		{"string fraction", "12.5", 0, "want an integer"},
		{"string too large for int64", "9223372036854775808", 0, "64-bit"},
		{"bool", true, 0, "want an integer"},
		{"rational literal is not an integer", "4/2", 0, "want an integer"},
		{"numeric exponential literal", json.Number("1e3"), 1000, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := integerOf(c.in)
			if c.wantErr != "" {
				if err == nil {
					t.Fatalf("integerOf(%#v) = %d, want an error containing %q", c.in, got, c.wantErr)
				}
				if !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("error = %q, want it to contain %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("integerOf(%#v): %v", c.in, err)
			}
			if got != c.want {
				t.Fatalf("integerOf(%#v) = %d, want %d", c.in, got, c.want)
			}
		})
	}
}

// The end-to-end behaviour through the public entry point: CheckValue must
// accept exactly the integers integerOf accepts, and never silently round one.
func TestCheckValueIntType(t *testing.T) {
	in := Input{Name: "n", Type: TypeInt}

	for _, ok := range []any{
		json.Number("9007199254740993"),
		json.Number("9223372036854775807"),
		json.Number("-9223372036854775808"),
		json.Number("12.0"),
	} {
		if err := in.CheckValue(ok); err != nil {
			t.Errorf("CheckValue(%#v) rejected a valid integer: %v", ok, err)
		}
	}

	for _, bad := range []struct {
		in   any
		want string
	}{
		{json.Number("9007199254740992.5"), "want an integer"},
		{json.Number("9223372036854775808"), "64-bit"},
		{json.Number("-9223372036854775809"), "64-bit"},
		{"12.5", "want an integer"},
		{"9223372036854775808", "64-bit"},
		{true, "want an integer"},
	} {
		err := in.CheckValue(bad.in)
		if err == nil {
			t.Errorf("CheckValue(%#v) accepted a non-integer", bad.in)
			continue
		}
		if !strings.Contains(err.Error(), bad.want) {
			t.Errorf("CheckValue(%#v) error = %q, want it to contain %q", bad.in, err, bad.want)
		}
	}
}

// min/max still work after the switch to exact parsing: the schema keeps
// *float64 bounds (a contract this change does not touch).
func TestCheckValueIntRespectsBounds(t *testing.T) {
	min, max := 1.0, 20.0
	in := Input{Name: "n", Type: TypeInt, Min: &min, Max: &max}

	if err := in.CheckValue(json.Number("20")); err != nil {
		t.Errorf("max boundary rejected: %v", err)
	}
	if err := in.CheckValue(json.Number("21")); err == nil {
		t.Error("value above max accepted")
	}
	if err := in.CheckValue(json.Number("0")); err == nil {
		t.Error("value below min accepted")
	}
}
