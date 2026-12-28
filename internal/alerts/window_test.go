package alerts_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/alerts"
)

func TestValidateWindowPrecision(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 15, 8, 0, 0, 0, time.UTC)
	base := time.Date(2026, 8, 15, 8, 0, 0, 0, time.UTC)
	tzPlus := time.FixedZone("UTC+5:45", 5*3600+45*60)

	t.Run("rejects same-second subsecond interval", func(t *testing.T) {
		t.Parallel()
		start := base.Add(100 * time.Millisecond)
		end := base.Add(900 * time.Millisecond)
		err := alerts.ValidateWindow(start, &end, now)
		if !errors.Is(err, alerts.ErrInvalid) {
			t.Fatalf("err = %v, want alerts.ErrInvalid", err)
		}
		if !strings.Contains(err.Error(), "whole-second precision") || !strings.Contains(err.Error(), "must be after start") {
			t.Errorf("err = %q, want whole-second precision explanation", err)
		}
	})

	t.Run("rejects same-second non-UTC interval", func(t *testing.T) {
		t.Parallel()
		start := base.In(tzPlus).Add(200 * time.Millisecond)
		end := base.In(tzPlus).Add(800 * time.Millisecond)
		err := alerts.ValidateWindow(start, &end, now)
		if !errors.Is(err, alerts.ErrInvalid) {
			t.Fatalf("err = %v, want alerts.ErrInvalid", err)
		}
		if !strings.Contains(err.Error(), "whole-second precision") {
			t.Errorf("err = %q, want whole-second precision explanation", err)
		}
	})

	t.Run("rejects equal seconds and inverted endpoints", func(t *testing.T) {
		t.Parallel()
		endEq := base
		if err := alerts.ValidateWindow(base, &endEq, now); !errors.Is(err, alerts.ErrInvalid) {
			t.Errorf("equal endpoints: err = %v, want ErrInvalid", err)
		} else if strings.Contains(err.Error(), "whole-second precision") {
			t.Errorf("equal endpoints err = %q should not mention subsecond precision", err)
		}
		endBefore := base.Add(-time.Second)
		if err := alerts.ValidateWindow(base, &endBefore, now); !errors.Is(err, alerts.ErrInvalid) {
			t.Errorf("end before start: err = %v, want ErrInvalid", err)
		} else if strings.Contains(err.Error(), "whole-second precision") {
			t.Errorf("end before start err = %q should not mention subsecond precision", err)
		}
	})

	t.Run("accepts subsecond endpoints crossing whole-second boundary", func(t *testing.T) {
		t.Parallel()
		start := base.Add(900 * time.Millisecond)
		end := base.Add(1100 * time.Millisecond)
		if err := alerts.ValidateWindow(start, &end, now); err != nil {
			t.Fatalf("crossing whole second: %v", err)
		}
	})

	t.Run("accepts open-ended alert and rejects out-of-range start", func(t *testing.T) {
		t.Parallel()
		if err := alerts.ValidateWindow(base.Add(500*time.Millisecond), nil, now); err != nil {
			t.Fatalf("open-ended: %v", err)
		}
		tooEarly := time.Date(1999, 12, 31, 23, 59, 59, 900_000_000, time.UTC)
		if err := alerts.ValidateWindow(tooEarly, nil, now); !errors.Is(err, alerts.ErrInvalid) {
			t.Errorf("pre-minStart: err = %v, want ErrInvalid", err)
		}
		tooLate := now.AddDate(10, 0, 0).Add(time.Second)
		if err := alerts.ValidateWindow(tooLate, nil, now); !errors.Is(err, alerts.ErrInvalid) {
			t.Errorf("over 10y out: err = %v, want ErrInvalid", err)
		}
	})
}
