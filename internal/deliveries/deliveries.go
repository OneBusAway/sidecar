// Package deliveries records one row per device push attempt -- alarms,
// Live Activity updates and ends, alert pushes -- and summarizes them for
// the admin push console (admin parity contract section C). It is the
// sidecar's counterpart of OBACloud's push_deliveries table and
// Dashboards::PushConsole.
//
// Recording is strictly best effort: a send has already happened by the
// time its row is written, so a store failure is logged and dropped, never
// returned to the sender (see Recorder). No device token is stored; a row
// carries the token's last characters for display and, on alert rows, a
// SHA-256 of it so asynchronous feedback can find the row.
package deliveries

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OneBusAway/sidecar/internal/securetoken"
)

// Kind is what kind of push a delivery was.
type Kind string

// The delivery kinds, in the order the console lists them.
const (
	KindAlarm              Kind = "alarm"
	KindLiveActivityUpdate Kind = "live_activity_update"
	KindLiveActivityEnd    Kind = "live_activity_end"
	KindAlert              Kind = "alert"
)

// Kinds is every Kind in console order.
var Kinds = []Kind{KindAlarm, KindLiveActivityUpdate, KindLiveActivityEnd, KindAlert}

// Platform is the device platform a delivery targeted.
type Platform string

// The delivery platforms, in the order the console lists them.
const (
	PlatformIOS     Platform = "ios"
	PlatformAndroid Platform = "android"
	PlatformUnknown Platform = "unknown"
)

// Platforms is every Platform in console order.
var Platforms = []Platform{PlatformIOS, PlatformAndroid, PlatformUnknown}

// PlatformFor maps a registration's operating system onto a Platform.
func PlatformFor(os string) Platform {
	switch os {
	case "ios":
		return PlatformIOS
	case "android":
		return PlatformAndroid
	default:
		return PlatformUnknown
	}
}

// APNSEnvironment names the destination APNs environment for an iOS attempt.
type APNSEnvironment string

// APNs delivery environments.
const (
	APNSProduction APNSEnvironment = "production"
	APNSSandbox    APNSEnvironment = "sandbox"
)

// Status is a delivery's outcome. Submitted means gorush accepted it (APNs
// and FCM never confirm end delivery); failed means a per-device rejection,
// inline or later through the feedback webhook; errored means the request
// to gorush itself failed.
type Status string

// The delivery statuses.
const (
	StatusSubmitted Status = "submitted"
	StatusFailed    Status = "failed"
	StatusErrored   Status = "errored"
)

// Retention is how long rows are kept (admin parity contract item 12).
const Retention = 30 * 24 * time.Hour

// MaxErrorLen caps a stored error message, as OBACloud's truncate(255) did.
const MaxErrorLen = 255

// tokenSuffixLen is how much of a token a row shows.
const tokenSuffixLen = 8

// Delivery is one push attempt to one device, as recorded.
type Delivery struct {
	RegionID        int64
	Kind            Kind
	Platform        Platform
	APNSEnvironment APNSEnvironment // Empty for non-iOS and historical attempts.
	Status          Status
	ErrorMessage    string
	// NotifID is the unique correlation id stamped on the request; "" for
	// alert rows, whose batch shares one notif_id (alertpush.NotifID).
	NotifID     string
	AlertPushID *int64
	TokenSuffix string
	// TokenHash (alert rows only) lets the feedback webhook find the row a
	// bounce describes. Never on the wire.
	TokenHash string
	// At is when the attempt was recorded (the row's created_at); zero means
	// the instant the store writes it.
	At time.Time
}

// TokenOutcome is the result for one token of an alert batch, found by the
// token's hash: the newest submitted row of the push for that hash takes
// Status and Reason.
type TokenOutcome struct {
	Hash   string
	Status Status
	Reason string
}

// Row is a stored delivery.
type Row struct {
	Delivery
	ID        int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// StatusUndelivered is the list filter for failed and errored together.
const StatusUndelivered = "undelivered"

// Filter selects rows for the failure log. Zero values match everything;
// Status is "", StatusUndelivered or one Status; Query matches
// error_message or token_suffix as a case-insensitive substring.
type Filter struct {
	RegionID        int64
	Status          string
	APNSEnvironment APNSEnvironment
	Platform        Platform
	Kind            Kind
	Query           string
	Since           *time.Time
	Until           *time.Time
}

// BucketCount is one (bucket, platform, kind, status) group of a window.
// Bucket is floor(created_at / step) in epoch seconds.
type BucketCount struct {
	Bucket   int64
	Platform Platform
	Kind     Kind
	Status   Status
	N        int64
}

// ReasonCount is one failure reason and how many undelivered rows carry it.
type ReasonCount struct {
	Reason string `json:"reason"`
	Count  int64  `json:"count"`
}

// MaxReasons is how many failure reasons a summary lists.
const MaxReasons = 8

// Repository persists deliveries. Implementations are safe for concurrent
// use.
type Repository interface {
	// Record inserts rows in one transaction; a row's At (or now, when
	// zero) is its created_at.
	Record(ctx context.Context, ds []Delivery, now time.Time) error
	// MarkByNotifID moves the submitted row carrying notifID to status with
	// reason; false when no submitted row matched. A row that already left
	// submitted is never overwritten.
	MarkByNotifID(ctx context.Context, notifID string, status Status, reason string, now time.Time) (bool, error)
	// MarkAlertTokens applies each outcome to the newest submitted row of
	// the push with that token hash, in one transaction, returning how many
	// rows moved.
	MarkAlertTokens(ctx context.Context, alertPushID int64, outcomes []TokenOutcome, now time.Time) (int64, error)
	// PruneBatch deletes at most limit rows created before cutoff,
	// returning the count; the caller repeats until a short batch.
	PruneBatch(ctx context.Context, cutoff time.Time, limit int) (int64, error)
	// SummaryInputs reads bucketed counts in [since, until] (step-second
	// buckets by platform, kind, and status) and both top failure-reason
	// series (error_message, or status when blank, among undelivered rows, at
	// most reasonLimit for all deliveries and for Live Activity kinds) from a
	// single consistent read snapshot. A nonempty environment filters
	// every input to the requested APNs environment.
	SummaryInputs(ctx context.Context, regionID int64, since, until time.Time, step time.Duration, reasonLimit int, environment APNSEnvironment) (SummaryInputs, error)
	// ListWithCount returns one offset page of rows matching f, newest first,
	// paired with the total matching count from a single consistent read
	// snapshot.
	ListWithCount(ctx context.Context, f Filter, limit, offset int) ([]Row, int64, error)
	// ExportSnapshot visits matching rows newest first in bounded pages from
	// one read snapshot. It visits an empty page when no rows match.
	ExportSnapshot(ctx context.Context, f Filter, pageSize int, visit func([]Row) error) error
}

// SummaryInputs holds the bucket and top-reason queries read together for
// BuildSummary from a single snapshot.
type SummaryInputs struct {
	Counts      []BucketCount
	Reasons     []ReasonCount
	LiveReasons []ReasonCount
}

// TokenSuffix is the last tokenSuffixLen characters (Unicode scalar values)
// of a push token, guaranteed valid UTF-8 (a run of invalid bytes collapses
// to a single U+FFFD replacement character). A token no longer than that (no
// real APNs or FCM token is) yields half of itself rounded down, so the
// suffix can never be the whole token.
func TokenSuffix(token string) string {
	var starts [tokenSuffixLen + 1]int
	count := 0
	pos := len(token)
	for pos > 0 && count <= tokenSuffixLen {
		_, size := utf8.DecodeLastRuneInString(token[:pos])
		pos -= size
		starts[count] = pos
		count++
	}
	var start int
	if count > tokenSuffixLen {
		start = starts[tokenSuffixLen-1]
	} else {
		take := count / 2
		if take == 0 {
			return ""
		}
		start = starts[take-1]
	}
	return strings.ToValidUTF8(token[start:], "\uFFFD")
}

// TokenHash is the hex SHA-256 of a token: the alert rows' feedback key.
func TokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// notifIDPrefix marks a notif_id minted here, distinct from alertpush's.
const notifIDPrefix = "delivery:"

// NewNotifID mints a unique notif_id for one alarm or Live Activity push.
func NewNotifID(kind Kind) (string, error) {
	tok, err := securetoken.New()
	if err != nil {
		return "", fmt.Errorf("deliveries: notif id: %w", err)
	}
	return notifIDPrefix + string(kind) + ":" + tok, nil
}

// CleanReason trims a failure reason and caps it at MaxErrorLen bytes on a
// rune boundary.
func CleanReason(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= MaxErrorLen {
		return s
	}
	s = s[:MaxErrorLen]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
