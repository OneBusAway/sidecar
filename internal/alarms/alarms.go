// Package alarms implements the OneBusAway sidecar spec §5 (departure alarms).
//
// An alarm is one-shot server-owned timing that fires a single push
// notification when a departure is imminent. The region_id in PushData is
// the PUBLIC region identifier, deliberately not an internal row id (§5.4
// reference quirk).
package alarms

import (
	"context"
	"errors"
	"fmt"
	"time"
)

var (
	// ErrNotFound reports that no alarm matches the given token, region, or
	// V1 dedupe key.
	ErrNotFound = errors.New("alarm not found")
	// ErrDuplicate reports a V1 create that lost the dedupe race to a
	// concurrent identical registration; callers re-fetch the winner.
	ErrDuplicate = errors.New("duplicate v1 alarm")
	// ErrDeviceLimit reports that the device has reached its maximum allowed alarms.
	ErrDeviceLimit = errors.New("device alarm limit reached")
)

// DefaultSecondsBefore is the lead time NormalizeSecondsBefore falls back
// to when a client omits seconds_before or sends a non-positive value
// (spec §5.2).
const DefaultSecondsBefore = 600

// MaxSecondsBefore is the largest lead time an alarm keeps; larger values
// are clamped to it (SC-01). Neither app comes near it -- Android offers at
// most 30 minutes, the iOS quick path 15, and the iOS picker at most the
// minutes until the departure being viewed -- but an unbounded value let a
// caller turn any real trip into an immediate push to an arbitrary token.
const MaxSecondsBefore = 24 * 60 * 60

// MaxAge bounds how long an alarm row may live, whatever its lookups say:
// the scheduler deletes an alarm created longer ago than this (SC-01). A
// departure alarm is set from a departure list showing the next few hours,
// so nothing legitimate is still waiting two days later; without the bound
// an alarm whose lookups kept failing transiently was immortal.
const MaxAge = 48 * time.Hour

// ServiceDateWindow is how far a non-zero service date may sit from now,
// in either direction, at creation and on every sweep (SC-01). Service
// dates are the service day's midnight, so today's after-midnight trips
// run up to ~30h past theirs; two days covers that and tomorrow.
const ServiceDateWindow = 48 * time.Hour

// SweepBatch caps how many due alarms one scheduler cycle loads (SC-01).
// It sits far above any real backlog -- the per-device cap and the create
// throttle bound the table -- and keeps one cycle's work finite when they
// do not.
const SweepBatch = 5000

// ServiceDateInWindow reports whether serviceDateMs (epoch ms; 0 means the
// client omitted it) is acceptable at now: omitted, or within
// ServiceDateWindow of now in either direction.
func ServiceDateInWindow(serviceDateMs int64, now time.Time) bool {
	if serviceDateMs == 0 {
		return true
	}
	sd := time.UnixMilli(serviceDateMs)
	return !sd.Before(now.Add(-ServiceDateWindow)) && !sd.After(now.Add(ServiceDateWindow))
}

// Expired reports whether the alarm has outlived MaxAge or its service date
// has left the window, either of which means it can be deleted unchecked.
func (a Alarm) Expired(now time.Time) bool {
	return a.CreatedAt.Before(now.Add(-MaxAge)) || !ServiceDateInWindow(a.ServiceDate, now)
}

// Alarm is one server-owned scheduled push, as stored: the fields a client
// submitted at creation plus the scheduler bookkeeping (FailureCount,
// CheckAfter, CreatedAt) that decides when and whether it still fires.
type Alarm struct {
	ID              int64
	RegionID        int64
	Token           string
	APIVersion      int // 1 | 2
	UserPushID      string
	OperatingSystem string // "ios" | "android"
	APNSSandbox     bool
	// Trip-identity fields are client obligations, not server-enforced
	// (spec §5.2): zero values mean the client omitted them and the push
	// payload carries null there.
	StopID        string
	TripID        string
	ServiceDate   int64  // epoch ms; 0 = omitted
	VehicleID     string // "" = omitted
	StopSequence  *int64 // nil = omitted; 0 is a real value (first stop)
	SecondsBefore int64
	Message       string // composed at creation; what eventually gets pushed
	FailureCount  int64  // consecutive failed OBA lookups (spec §5.3)
	// CheckAfter is the instant before which the scheduler's sweep skips
	// this alarm; the zero instant means due now. Set by Defer after a
	// Wait whose departure is far enough off that re-checking every minute
	// would be waste (see Scheduler).
	CheckAfter time.Time
	CreatedAt  time.Time
}

// NewAlarm is the input to Repository.Create: an Alarm before the store
// assigns an ID and CreatedAt.
type NewAlarm struct {
	RegionID        int64
	Token           string
	APIVersion      int
	UserPushID      string
	OperatingSystem string
	APNSSandbox     bool
	StopID, TripID  string
	ServiceDate     int64
	VehicleID       string
	StopSequence    *int64
	SecondsBefore   int64
	Message         string
}

// V1Key is the §5.1 idempotency key for legacy clients.
type V1Key struct {
	RegionID    int64
	UserPushID  string
	TripID      string
	StopID      string
	ServiceDate int64
}

// QueueState selects which alarms to include in an admin listing.
type QueueState string

const (
	// QueueAll includes every alarm in the region.
	QueueAll QueueState = ""
	// QueueDue selects alarms eligible for the next sweep.
	QueueDue QueueState = "due"
	// QueueDeferred selects alarms with a later check time.
	QueueDeferred QueueState = "deferred"
	// QueueFailing selects alarms with recorded lookup failures.
	QueueFailing QueueState = "failing"
)

// QueueFilter applies a scheduler state at one instant to a list and count.
// The zero value includes every alarm.
type QueueFilter struct {
	State      QueueState
	ObservedAt time.Time
}

// QueueSummary describes the scheduler's current work in one region.
type QueueSummary struct {
	Total             int64
	Due               int64
	Failing           int64
	NextDeferredCheck *time.Time
}

// Repository persists alarms. Implementations must be safe for concurrent
// use: Create races other Creates on the V1 dedupe key, and the scheduler's
// sweep runs List/RecordFailure/DeleteByID concurrently with the HTTP
// handlers' Create/Delete.
type Repository interface {
	// Create atomically checks V1 idempotency and, when limit > 0, enforces
	// the per-device alarm cap before inserting. Returns ErrDuplicate when an
	// identical V1 alarm already exists and ErrDeviceLimit when the device has
	// reached limit; a non-positive limit disables the per-device cap while
	// preserving V1 deduplication.
	Create(ctx context.Context, in NewAlarm, limit int64, now time.Time) (Alarm, error)
	FindV1(ctx context.Context, key V1Key) (Alarm, error)           // ErrNotFound
	Delete(ctx context.Context, regionID int64, token string) error // ErrNotFound; 204 contract
	DeleteByID(ctx context.Context, id int64) error
	// List returns every alarm across all regions, due or not.
	List(ctx context.Context) ([]Alarm, error)
	// ListDue is the scheduler sweep: up to limit alarms whose CheckAfter
	// is at or before now, across all regions, ordered by CheckAfter then
	// ID so the longest-due go first.
	ListDue(ctx context.Context, now time.Time, limit int) ([]Alarm, error)
	// CountByUserPushID counts the live alarms registered to one device
	// token, across every region and API version (the per-device cap).
	CountByUserPushID(ctx context.Context, userPushID string) (int64, error)
	// Defer hides an alarm from ListDue until the given instant. A missing
	// row is not an error: the sweep can race the rider's own cancel.
	Defer(ctx context.Context, id int64, until time.Time) error
	RecordFailure(ctx context.Context, id int64) (int64, error) // ++failure_count, returns streak
	ResetFailures(ctx context.Context, id int64) error
	// ListByRegion returns one region's alarms, oldest first, for the admin
	// API. The scheduler sweeps ListDue instead.
	ListByRegion(ctx context.Context, regionID int64) ([]Alarm, error)
	// QueueSummary counts due and failing alarms at now in a single read.
	QueueSummary(ctx context.Context, regionID int64, now time.Time) (QueueSummary, error)
	// ListByRegionPageWithCount returns one bounded page of ListByRegion
	// (SC-21) -- at most limit alarms with ID > afterID, in ID order -- paired
	// with the number matching filter from a single consistent read
	// snapshot.
	ListByRegionPageWithCount(ctx context.Context, regionID, afterID int64, limit int, filter QueueFilter) ([]Alarm, int64, error)
	// GetInRegion takes the region as a query condition rather than
	// comparing it afterwards, so an alarm addressed through the wrong
	// region is ErrNotFound in SQL and cannot become a Go check somebody
	// later deletes (design spec section 3.2).
	GetInRegion(ctx context.Context, regionID, id int64) (Alarm, error)
	// ListByRegionOffsetWithCount returns one offset page of a region's
	// alarms (oldest first by ID, or newest created first when newestFirst is
	// set) paired with the number matching filter from a single consistent
	// read snapshot.
	ListByRegionOffsetWithCount(ctx context.Context, regionID int64, limit, offset int, newestFirst bool, filter QueueFilter) ([]Alarm, int64, error)
}

// NormalizeSecondsBefore applies the §5.2 rule -- absent, non-numeric, or
// <= 0 becomes the 600-second default -- and clamps to MaxSecondsBefore.
func NormalizeSecondsBefore(v int64, ok bool) int64 {
	if !ok || v <= 0 {
		return DefaultSecondsBefore
	}
	return min(v, MaxSecondsBefore)
}

// minutesPhrase renders the lead time the way the apps' copy expects,
// clamping to at least one minute so a short lead never reads "0 minutes".
func minutesPhrase(secondsBefore int64) string {
	m := secondsBefore / 60
	if m < 1 {
		m = 1
	}
	if m == 1 {
		return "1 minute"
	}
	return fmt.Sprintf("%d minutes", m)
}

// ComposeMessage is the creation-time human message: "The 44 to Ballard
// leaves in 10 minutes". Minutes derive from secondsBefore because that is
// the lead time the push actually fires at.
func ComposeMessage(routeShortName, headsign string, secondsBefore int64) string {
	return fmt.Sprintf("The %s to %s leaves in %s", routeShortName, headsign, minutesPhrase(secondsBefore))
}

// GenericMessage is the §5.2 fallback: "The bus leaves in 10 minutes".
func GenericMessage(secondsBefore int64) string {
	return fmt.Sprintf("The bus leaves in %s", minutesPhrase(secondsBefore))
}

// PushData is the §5.4 wire contract the apps deep-link from. Exact key
// set and nesting; omitted trip fields are JSON null, never "".
func (a Alarm) PushData() map[string]any {
	nullableStr := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	ad := map[string]any{
		"region_id":  a.RegionID,
		"stop_id":    nullableStr(a.StopID),
		"trip_id":    nullableStr(a.TripID),
		"vehicle_id": nullableStr(a.VehicleID),
	}
	if a.ServiceDate != 0 {
		ad["service_date"] = a.ServiceDate
	} else {
		ad["service_date"] = nil
	}
	if a.StopSequence != nil {
		ad["stop_sequence"] = *a.StopSequence
	} else {
		ad["stop_sequence"] = nil
	}
	return map[string]any{"arrival_and_departure": ad}
}

// Decision is what the scheduler's sweep does with one alarm on a given
// tick, per Decide.
type Decision int

// The three outcomes Decide can return (spec §5.3): Wait leaves the alarm
// alone, Fire sends the push and then deletes the row, and Expire deletes
// the row without pushing because the departure already passed.
const (
	Wait Decision = iota
	Fire
	Expire
)

// Decide implements the §5.3 firing rules given seconds until departure.
func Decide(secondsUntilDeparture, secondsBefore int64) Decision {
	switch {
	case secondsUntilDeparture > secondsBefore:
		return Wait
	case secondsUntilDeparture < 0:
		return Expire
	default:
		return Fire
	}
}
