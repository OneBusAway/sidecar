// Package ghostbus implements the OneBusAway sidecar spec §8 (ghost bus
// reports): rider-filed "the app promised a bus that never came" records,
// deduped per trip instance and enriched asynchronously with a trip-details
// snapshot from the region's OBA server.
//
// WaitDurationChoices and CommentMaxLen are mirrored by hand in the iOS app
// (OBAKit/Trip/TripPage/GhostBusReportView.swift: waitChoices /
// commentMaxLength); a change here needs a matching client change.
package ghostbus

import (
	"context"
	"errors"
	"slices"
	"time"
)

const (
	// CommentMaxLen is the comment cap in runes; mirrored in GhostBusReportView.swift.
	CommentMaxLen = 1000
	// MaxIdentifierLen caps user/trip/route/stop/vehicle identifiers in
	// bytes; the rider API and import share it.
	MaxIdentifierLen = 255
	// MaxSnapshotBytes caps an imported enrichment snapshot. A real one is a
	// fixed handful of status and display fields, about 1 KB.
	MaxSnapshotBytes = 64 << 10
	// MaxSnapshotAttempts is the total tries per report, matching OBACloud's
	// retry_on attempts: 3.
	MaxSnapshotAttempts = 3

	// SnapshotPending marks a report still awaiting enrichment.
	SnapshotPending = "pending"
	// SnapshotCaptured marks a report whose snapshot was fetched successfully.
	SnapshotCaptured = "captured"
	// SnapshotUnavailable marks a report that exhausted its retries or whose
	// region has no resolvable OBA key.
	SnapshotUnavailable = "unavailable"
)

// WaitDurationChoices are the valid values of wait_duration_minutes (spec
// §8); mirrored by hand in GhostBusReportView.swift's waitChoices.
var WaitDurationChoices = []int64{5, 10, 15, 20, 30}

var (
	// ErrDuplicate is returned when the dedupe index rejects an insert; the
	// handler maps it to a 422 already_reported response.
	ErrDuplicate = errors.New("duplicate ghost bus report")
	// ErrTokenCollision is returned on a public_identifier collision; the
	// handler re-mints and retries once, and this must never surface as
	// ErrDuplicate.
	ErrTokenCollision = errors.New("public identifier collision")
	// ErrNotFound is returned when a report id does not resolve.
	ErrNotFound = errors.New("ghost bus report not found")
)

// Report is a stored ghost bus report, including its snapshot enrichment
// bookkeeping.
type Report struct {
	ID                       int64
	RegionID                 int64
	PublicID                 string
	UserIdentifier           string
	TripIdentifier           string
	ServiceDate              int64 // epoch ms, as received (dedupe key component)
	RouteIdentifier          string
	StopIdentifier           string
	VehicleIdentifier        string
	StopSequence             *int64
	Predicted                *bool // three-state: nil = client didn't say
	ScheduleDeviationMinutes *int64
	WaitDurationMinutes      int64
	Comment                  string
	UserLatitude             *float64
	UserLongitude            *float64
	ScheduledArrivalAt       *int64 // epoch ms
	PredictedArrivalAt       *int64 // epoch ms
	PredictionLastUpdatedAt  *int64 // epoch ms
	SnapshotStatus           string
	SnapshotJSON             string // "" until captured
	SnapshotCapturedAt       *time.Time
	SnapshotAttempts         int64
	CreatedAt                time.Time
}

// NewReport is the input to Repository.Create: a Report before the store
// assigns ID, snapshot bookkeeping, and CreatedAt.
type NewReport struct {
	RegionID                 int64
	PublicID                 string
	UserIdentifier           string
	TripIdentifier           string
	ServiceDate              int64
	RouteIdentifier          string
	StopIdentifier           string
	VehicleIdentifier        string
	StopSequence             *int64
	Predicted                *bool
	ScheduleDeviationMinutes *int64
	WaitDurationMinutes      int64
	Comment                  string
	UserLatitude             *float64
	UserLongitude            *float64
	ScheduledArrivalAt       *int64
	PredictedArrivalAt       *int64
	PredictionLastUpdatedAt  *int64
}

// ReportCursor identifies a report in newest-first creation order.
type ReportCursor struct {
	CreatedAtUnix int64
	ID            int64
}

// Repository is the storage interface the domain package needs from a
// backing store: creating reports, driving the snapshot poll-loop, and
// listing for the CSV export.
type Repository interface {
	Create(ctx context.Context, in NewReport, now time.Time) (Report, error) // ErrDuplicate | ErrTokenCollision
	ListPendingSnapshots(ctx context.Context, limit int64) ([]Report, error) // pending AND attempts < MaxSnapshotAttempts, oldest first
	MarkSnapshotCaptured(ctx context.Context, id int64, snapshotJSON string, now time.Time) error
	MarkSnapshotUnavailable(ctx context.Context, id int64, now time.Time) error
	// RecordSnapshotFailure increments snapshot_attempts and, when the
	// increment reaches MaxSnapshotAttempts, flips snapshot_status to
	// 'unavailable' in the same UPDATE. Returns the post-increment count.
	RecordSnapshotFailure(ctx context.Context, id int64, now time.Time) (int64, error)
	ListForExport(ctx context.Context, regionID int64, window ExportWindow) ([]Report, error)
	// ListForExportPage is one bounded page of ListForExport (SC-21): at
	// most limit reports with id > afterID, in id order. The admin JSON list
	// endpoint uses this directly; the CSV export pages through
	// ExportWindowSnapshot so counts and pages share a single read snapshot.
	ListForExportPage(ctx context.Context, regionID int64, window ExportWindow, afterID int64, limit int) ([]Report, error)
	// ListRecentPage returns reports by descending creation time and ID.
	ListRecentPage(ctx context.Context, regionID int64, window ExportWindow, cursor ReportCursor, limit int) ([]Report, error)
	// ExportWindowSnapshot runs fn inside a single read snapshot so per-trip
	// report counts and every bounded page fetched through nextPage (inside
	// window, id > afterID in id order) observe the same committed state and
	// the same window.
	ExportWindowSnapshot(ctx context.Context, regionID int64, window ExportWindow, fn func(counts map[TripKey]int, nextPage func(afterID int64, limit int) ([]Report, error)) error) error
	// TripReportCounts counts reports per trip instance in the region from
	// window.Since inclusive to window.Before exclusive.
	TripReportCounts(ctx context.Context, regionID int64, window ExportWindow) (map[TripKey]int, error)
	// GetByPublicID resolves one report within a region. The region is a
	// query condition: a report in another region is ErrNotFound, never a
	// row the caller has to remember to check.
	GetByPublicID(ctx context.Context, regionID int64, publicID string) (Report, error)
}

// ValidWaitDuration reports whether v is one of the §8 choices. slices is
// fine here; the list is five entries.
func ValidWaitDuration(v int64) bool {
	return slices.Contains(WaitDurationChoices, v)
}
