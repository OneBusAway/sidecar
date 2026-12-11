package pushreg_test

import (
	"strings"
	"testing"

	"github.com/OneBusAway/sidecar/internal/pushreg"
)

func TestValidOS(t *testing.T) {
	t.Parallel()
	cases := []struct {
		os   string
		want bool
	}{
		{pushreg.OSIOS, true},
		{pushreg.OSAndroid, true},
		{"", false},
		{"IOS", false},
		{"windows", false},
	}
	for _, tc := range cases {
		if got := pushreg.ValidOS(tc.os); got != tc.want {
			t.Errorf("ValidOS(%q) = %v, want %v", tc.os, got, tc.want)
		}
	}
}

func TestUpsertValidate(t *testing.T) {
	t.Parallel()
	for _, os := range []string{pushreg.OSIOS, pushreg.OSAndroid} {
		up := pushreg.Upsert{RegionID: 1, Token: "valid-tok", OperatingSystem: os}
		if err := up.Validate(); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", os, err)
		}
	}

	oversized := strings.Repeat("x", pushreg.MaxTokenLen+1)
	invalid := []struct {
		name string
		up   pushreg.Upsert
	}{
		{"empty token", pushreg.Upsert{RegionID: 1, Token: "", OperatingSystem: pushreg.OSIOS}},
		{"whitespace-only token", pushreg.Upsert{RegionID: 1, Token: "   ", OperatingSystem: pushreg.OSIOS}},
		{"tab and newline token", pushreg.Upsert{RegionID: 1, Token: "\t\n", OperatingSystem: pushreg.OSAndroid}},
		{"oversized token", pushreg.Upsert{RegionID: 1, Token: oversized, OperatingSystem: pushreg.OSIOS}},
		{"empty os", pushreg.Upsert{RegionID: 1, Token: "secret-tok", OperatingSystem: ""}},
		{"unknown os", pushreg.Upsert{RegionID: 1, Token: "secret-tok", OperatingSystem: "windows"}},
		{"uppercase os", pushreg.Upsert{RegionID: 1, Token: "secret-tok", OperatingSystem: "IOS"}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.up.Validate()
			if err == nil {
				t.Fatalf("Validate(%+v) = nil, want error", tc.up)
			}
			if tc.up.Token != "" && strings.Contains(err.Error(), tc.up.Token) {
				t.Errorf("Validate error echoed secret token: %v", err)
			}
		})
	}
}
