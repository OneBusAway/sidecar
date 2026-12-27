// Package exportwindow parses creation-time bounds for response and report exports.
package exportwindow

import (
	"errors"
	"fmt"
	"time"
)

// Window bounds report creation time using the store's whole-second
// precision. Since is inclusive. Before is exclusive when set.
type Window struct {
	Since  int64
	Before *int64
}

// Parse parses optional RFC 3339 bounds shared by the admin
// HTTP endpoints and CLI. Explicit offsets make the same bounds portable.
func Parse(since, before string) (Window, error) {
	var window Window
	var start time.Time
	if since != "" {
		parsed, err := time.Parse(time.RFC3339, since)
		if err != nil {
			return Window{}, fmt.Errorf("since must be RFC 3339 with an explicit UTC offset: %w", err)
		}
		start = parsed
		window.Since = exportBoundarySecond(start)
	}
	if before != "" {
		end, err := time.Parse(time.RFC3339, before)
		if err != nil {
			return Window{}, fmt.Errorf("before must be RFC 3339 with an explicit UTC offset: %w", err)
		}
		if since != "" && !end.After(start) {
			return Window{}, errors.New("before must be later than since")
		}
		cutoff := exportBoundarySecond(end)
		window.Before = &cutoff
	}
	return window, nil
}

// exportBoundarySecond is the first stored second at or after the bound.
// It is both the first included second for Since and the first excluded
// second for Before.
func exportBoundarySecond(bound time.Time) int64 {
	seconds := bound.Unix()
	if bound.Nanosecond() != 0 {
		seconds++
	}
	return seconds
}
