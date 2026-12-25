package jsonnum

import (
	"math"
	"testing"
)

func TestParseInt64(t *testing.T) {
	t.Parallel()

	cases := []struct {
		token  string
		want   int64
		wantOK bool
	}{
		{"0", 0, true},
		{"-0", 0, true},
		{"0.0", 0, true},
		{"-0.0", 0, true},
		{"0e-400", 0, true},
		{"0e999999999999999999999", 0, true},
		{"21", 21, true},
		{"21.0", 21, true},
		{"21.000", 21, true},
		{"1e3", 1000, true},
		{"1e+3", 1000, true},
		{"0.05e2", 5, true},
		{"1200e-2", 12, true},
		{"1200.000e-2", 12, true},
		{"0.000000000000000000001e21", 1, true},
		{"9223372036854775807", math.MaxInt64, true},
		{"-9223372036854775808", math.MinInt64, true},
		{"9.223372036854775807e18", math.MaxInt64, true},
		{"-9.223372036854775808e18", math.MinInt64, true},
		{"1e18", 1000000000000000000, true},
		{"9223372036854775808", 0, false},
		{"-9223372036854775809", 0, false},
		{"1e19", 0, false},
		{"1e999999999999999999999", 0, false},
		{"1.0000000000000001", 0, false},
		{"-1.0000000000000001", 0, false},
		{"1e-400", 0, false},
		{"-1e-400", 0, false},
		{"1e-999999999999999999999", 0, false},
		{"1.5", 0, false},
		{"4503599627370496.5", 0, false},
		{"1234.000e-2", 0, false},
		{"9007199254740991", MaxSafeInt, true},
		{"-9007199254740991", -MaxSafeInt, true},
		{"1.000000000000000000001e21", 0, false},
		{"", 0, false},
		{"-", 0, false},
		{"+1", 0, false},
		{"01", 0, false},
		{".5", 0, false},
		{"1.", 0, false},
		{"1e", 0, false},
		{"0e", 0, false},
		{"1e+", 0, false},
		{"1e2e3", 0, false},
	}

	for _, tc := range cases {
		t.Run(tc.token, func(t *testing.T) {
			t.Parallel()
			got, ok := ParseInt64(tc.token)
			if got != tc.want || ok != tc.wantOK {
				t.Errorf("ParseInt64(%q) = (%d, %v), want (%d, %v)", tc.token, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}
