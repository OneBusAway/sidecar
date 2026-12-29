package regions_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/regions"
)

func TestParseInstant(t *testing.T) {
	t.Parallel()

	region := regions.Region{ID: 7, Timezone: "America/Los_Angeles"}

	t.Run("requires explicit offset and names region timezone", func(t *testing.T) {
		t.Parallel()
		for _, in := range []string{
			"2026-08-15T14:00:00",
			"2026-08-15 14:00:00-07:00",
			"2026-08-15",
			"",
			"tomorrow",
		} {
			got, err := regions.ParseInstant(in, region)
			if err == nil {
				t.Errorf("ParseInstant(%q) = %v, nil; want an error", in, got)
				continue
			}
			for _, want := range []string{"RFC 3339", "explicit offset", "region 7", "America/Los_Angeles"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("ParseInstant(%q) error = %q, want substring %q", in, err.Error(), want)
				}
			}
		}
	})

	t.Run("normalizes explicit offsets to UTC", func(t *testing.T) {
		t.Parallel()
		got, err := regions.ParseInstant("2026-08-15T14:00:00-07:00", region)
		if err != nil {
			t.Fatalf("ParseInstant: %v", err)
		}
		if want := time.Date(2026, 8, 15, 21, 0, 0, 0, time.UTC); !got.Equal(want) {
			t.Errorf("= %v, want %v", got, want)
		}
		if got.Location() != time.UTC {
			t.Errorf("location = %v, want UTC", got.Location())
		}
	})

	t.Run("Z counts as an explicit offset", func(t *testing.T) {
		t.Parallel()
		got, err := regions.ParseInstant("2026-08-15T21:00:00Z", region)
		if err != nil {
			t.Fatalf("ParseInstant(Z): %v", err)
		}
		if want := time.Date(2026, 8, 15, 21, 0, 0, 0, time.UTC); !got.Equal(want) {
			t.Errorf("= %v, want %v", got, want)
		}
	})

	t.Run("unconfigured timezone reads as a sentence", func(t *testing.T) {
		t.Parallel()
		_, err := regions.ParseInstant("2026-08-15T14:00:00", regions.Region{ID: 16})
		if err == nil {
			t.Fatal("naive instant: want error, got nil")
		}
		for _, want := range []string{"RFC 3339", "explicit offset", "region 16 has no configured timezone"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want substring %q", err.Error(), want)
			}
		}
		if strings.Contains(err.Error(), "configured as") {
			t.Errorf("error = %q, want no \"configured as\" clause for empty zone", err.Error())
		}
	})

	t.Run("wraps underlying time.Parse error", func(t *testing.T) {
		t.Parallel()
		_, truncatedErr := regions.ParseInstant("2026-08-15T14:00:00-07:0", region)
		_, monthErr := regions.ParseInstant("2026-13-15T14:00:00-07:00", region)
		if truncatedErr == nil || monthErr == nil {
			t.Fatalf("want both malformed inputs to fail; got %v / %v", truncatedErr, monthErr)
		}
		if truncatedErr.Error() == monthErr.Error() {
			t.Errorf("errors are identical (%q); want underlying parse error wrapped", truncatedErr.Error())
		}
		for _, err := range []error{truncatedErr, monthErr} {
			var parseErr *time.ParseError
			if !errors.As(err, &parseErr) {
				t.Errorf("error %v does not wrap *time.ParseError", err)
			}
		}
	})
}
