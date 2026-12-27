package ghostbus

import (
	"errors"
	"fmt"
	"time"
)

// ExportWindow selects reports by creation time and reported route or stop.
// Since is inclusive and Before is exclusive at whole-second precision.
// An empty route or stop ID leaves that field unrestricted.
type ExportWindow struct {
	Since   int64
	Before  *int64
	RouteID string
	StopID  string
}

// WithLocation adds exact reported route and stop IDs to the export window.
func (w ExportWindow) WithLocation(routeID, stopID string) (ExportWindow, error) {
	if len(routeID) > MaxIdentifierLen || len(stopID) > MaxIdentifierLen {
		return ExportWindow{}, fmt.Errorf("route_id and stop_id must be at most %d bytes", MaxIdentifierLen)
	}
	w.RouteID, w.StopID = routeID, stopID
	return w, nil
}

// ParseExportWindow parses optional RFC 3339 bounds shared by the admin
// HTTP endpoints and CLI. Explicit offsets make the same bounds portable.
func ParseExportWindow(since, before string) (ExportWindow, error) {
	var window ExportWindow
	var start time.Time
	if since != "" {
		parsed, err := time.Parse(time.RFC3339, since)
		if err != nil {
			return ExportWindow{}, fmt.Errorf("since must be RFC 3339 with an explicit UTC offset: %w", err)
		}
		start = parsed
		window.Since = exportBoundarySecond(start)
	}
	if before != "" {
		end, err := time.Parse(time.RFC3339, before)
		if err != nil {
			return ExportWindow{}, fmt.Errorf("before must be RFC 3339 with an explicit UTC offset: %w", err)
		}
		if since != "" && !end.After(start) {
			return ExportWindow{}, errors.New("before must be later than since")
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
