package pushreg_test

import (
	"errors"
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
		name            string
		up              pushreg.Upsert
		wantErrContains string
	}{
		{"empty token", pushreg.Upsert{RegionID: 1, Token: "", OperatingSystem: pushreg.OSIOS}, ""},
		{"whitespace-only token", pushreg.Upsert{RegionID: 1, Token: "   ", OperatingSystem: pushreg.OSIOS}, "whitespace-only"},
		{"tab and newline token", pushreg.Upsert{RegionID: 1, Token: "\t\n", OperatingSystem: pushreg.OSAndroid}, "whitespace-only"},
		{"oversized token", pushreg.Upsert{RegionID: 1, Token: oversized, OperatingSystem: pushreg.OSIOS}, ""},
		{"empty os", pushreg.Upsert{RegionID: 1, Token: "secret-tok", OperatingSystem: ""}, ""},
		{"unknown os", pushreg.Upsert{RegionID: 1, Token: "secret-tok", OperatingSystem: "windows"}, ""},
		{"uppercase os", pushreg.Upsert{RegionID: 1, Token: "secret-tok", OperatingSystem: "IOS"}, ""},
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
			if tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Errorf("Validate(%q) error = %q, want %q", tc.name, err.Error(), tc.wantErrContains)
			}
		})
	}
}

// TestResolveRegister pins the spec §4 test-device rule every
// Repository.Register adapter delegates to. wantDesc is the Description the
// resolved write carries: nil keeps the stored value, "" clears it.
func TestResolveRegister(t *testing.T) {
	t.Parallel()
	ptr := func(s string) *string { return &s }
	yes, no := true, false
	none := pushreg.Registration{}
	testRow := pushreg.Registration{TestDevice: true, Description: "Aaron's iPhone"}
	plainRow := pushreg.Registration{Locale: "es-MX"}
	atCap := strings.Repeat("d", pushreg.MaxDescriptionLen)
	overCap := atCap + "d"

	cases := []struct {
		name     string
		stored   pushreg.Registration
		testDev  *bool
		desc     *string
		wantErr  error
		wantDesc *string
	}{
		// Promoting to (or staying) a test device needs a non-blank,
		// in-cap description, from the request or else the stored row.
		{"new test device, no description", none, &yes, nil, pushreg.ErrDescriptionRequired, nil},
		{"new test device, blank description", none, &yes, ptr(""), pushreg.ErrDescriptionRequired, nil},
		{"new test device, whitespace description", none, &yes, ptr("   \t"), pushreg.ErrDescriptionRequired, nil},
		{"new test device, description over cap", none, &yes, ptr(overCap), pushreg.ErrDescriptionTooLong, nil},
		{"new test device, description at cap", none, &yes, ptr(atCap), nil, ptr(atCap)},
		{"promote plain row, no description", plainRow, &yes, nil, pushreg.ErrDescriptionRequired, nil},
		{"promote plain row, whitespace description", plainRow, &yes, ptr(" \n "), pushreg.ErrDescriptionRequired, nil},
		{"promote plain row with description", plainRow, &yes, ptr("Pixel"), nil, ptr("Pixel")},
		{"test row restated, keeps stored description", testRow, &yes, nil, nil, nil},
		{"test row, sticky re-POST", testRow, nil, nil, nil, nil},
		{"test row, blank description dropped", testRow, nil, ptr(""), nil, nil},
		{"test row, whitespace description dropped", testRow, nil, ptr("   "), nil, nil},
		{"test row, description replaced", testRow, nil, ptr("Pixel"), nil, ptr("Pixel")},
		{"test row, replacement over cap", testRow, nil, ptr(overCap), pushreg.ErrDescriptionTooLong, nil},

		// An explicit test_device=false demotes and clears, whatever
		// description the request carries.
		{"demote test row", testRow, &no, nil, nil, ptr("")},
		{"demote test row, description ignored", testRow, &no, ptr("Pixel"), nil, ptr("")},
		{"new row, explicit false", none, &no, ptr("Pixel"), nil, ptr("")},

		// A row that is not and does not become a test device ignores a
		// stray description.
		{"new row, stray description", none, nil, ptr("Pixel"), nil, nil},
		{"plain row, stray description", plainRow, nil, ptr("Pixel"), nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			locale := "fr"
			in := pushreg.Upsert{
				RegionID: 7, Token: "tok", OperatingSystem: pushreg.OSIOS,
				APNSSandbox: true, KeepStoredAPNSSandbox: true,
				Locale: &locale, TestDevice: tc.testDev, Description: tc.desc,
			}
			var inDesc string
			if tc.desc != nil {
				inDesc = *tc.desc
			}

			got, err := pushreg.ResolveRegister(tc.stored, in)

			if tc.desc != nil && *tc.desc != inDesc {
				t.Errorf("ResolveRegister mutated the caller's description to %q", *tc.desc)
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if got != (pushreg.Upsert{}) {
					t.Errorf("write = %+v on error, want zero Upsert", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			switch {
			case tc.wantDesc == nil && got.Description != nil:
				t.Errorf("Description = %q, want nil (keep stored)", *got.Description)
			case tc.wantDesc != nil && got.Description == nil:
				t.Errorf("Description = nil, want %q", *tc.wantDesc)
			case tc.wantDesc != nil && *got.Description != *tc.wantDesc:
				t.Errorf("Description = %q, want %q", *got.Description, *tc.wantDesc)
			}
			// Only Description is ever rewritten; everything else passes
			// through to the write untouched.
			want := in
			want.Description = got.Description
			if got != want {
				t.Errorf("write = %+v, want %+v (only Description may change)", got, want)
			}
		})
	}
}
