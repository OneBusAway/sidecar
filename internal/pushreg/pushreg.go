// Package pushreg holds the push registration domain model: the registrations
// that route APNs alerts to mobile devices, the repository interface that
// persists them, and the pure NormalizeLocale function.
//
// Registrations store the raw reported locale as supplied by the client;
// NormalizeLocale is applied at fan-out time against whatever translation
// catalog then exists. The spec describes registration-time normalization, but
// the catalog in this implementation (languages present in alert_translations)
// is mutable. Normalizing at registration time against a snapshot would strand
// rows when translations are added — a device would never receive alerts in a
// language supported after it registered. Storing raw + normalizing at fan-out
// time is strictly more faithful to rider intent; the function itself matches
// the spec's algorithm exactly.
package pushreg

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrNotFound is returned when a registration cannot be found.
var ErrNotFound = errors.New("push registration not found")

// Sentinel validation errors returned by ResolveRegister (and so by
// Repository.Register) when the merged registration would violate the
// test-device invariants.
var (
	ErrDescriptionRequired = errors.New("pushreg: description is required for a test device")
	ErrDescriptionTooLong  = errors.New("pushreg: description exceeds maximum length")
)

// Length caps in bytes, shared by the registration API and import: a token
// past MaxTokenLen is no real APNs/FCM token, and a test device's
// description (the human it traces to) is at most MaxDescriptionLen.
const (
	MaxTokenLen       = 4096
	MaxDescriptionLen = 255
)

// OS values are the only two the API admits.
const (
	OSIOS     = "ios"
	OSAndroid = "android"
)

// ValidOS reports whether os is one of the two platforms admitted by the
// registration and alarm APIs (OSIOS or OSAndroid).
func ValidOS(os string) bool {
	return os == OSIOS || os == OSAndroid
}

// TestDevicePageRequest selects one region's test devices before pagination.
// APNSSandbox, when set, only matches iOS registrations.
type TestDevicePageRequest struct {
	Limit       int
	Offset      int
	Platform    string
	APNSSandbox *bool
}

// Registration is one registered mobile device, as stored.
type Registration struct {
	ID              int64 // row id; the alert push cursor pages on it (design spec §2.3)
	RegionID        int64
	Token           string
	OperatingSystem string // OSIOS | OSAndroid
	Locale          string // raw BCP-47 tag as reported; "" = none
	APNSSandbox     bool
	TestDevice      bool
	Description     string
	LastSeenAt      time.Time
	CreatedAt       time.Time
}

// AudienceCount is the size of one push audience split by platform
// (design spec §2.3); Total = IOS + Android.
type AudienceCount struct {
	Total   int64
	IOS     int64
	Android int64
}

// Upsert carries one registration write. Pointer fields implement the §4
// sticky semantics: nil = keep the stored value; non-nil = overwrite.
// OperatingSystem and APNSSandbox are deliberately non-sticky (always
// written): each registration states its own build's platform and APNs
// environment, and absent apns_sandbox means production (§2.7).
//
// KeepStoredAPNSSandbox is the one exception, for writers that are not a
// registration (the V2 alarm side effect, spec §5.2): when set, an existing
// row keeps its stored apns_sandbox and APNSSandbox only seeds a new row.
// Without it an alarm that omits apns_sandbox would demote a sandbox
// device's registration to production.
type Upsert struct {
	RegionID              int64
	Token                 string
	OperatingSystem       string
	APNSSandbox           bool
	KeepStoredAPNSSandbox bool
	Locale                *string
	TestDevice            *bool
	Description           *string
}

// Validate checks that a registration write carries a non-blank token within
// MaxTokenLen and a supported OperatingSystem (OSIOS or OSAndroid). Error
// strings never embed Token, because tokens are device-addressable secrets.
func (u Upsert) Validate() error {
	if strings.TrimSpace(u.Token) == "" {
		return errors.New("pushreg: token must not be empty or whitespace-only")
	}
	if len(u.Token) > MaxTokenLen {
		return fmt.Errorf("pushreg: token exceeds %d bytes", MaxTokenLen)
	}
	if !ValidOS(u.OperatingSystem) {
		return fmt.Errorf("pushreg: operating system %q must be %q or %q", u.OperatingSystem, OSIOS, OSAndroid)
	}
	return nil
}

// ResolveRegister applies the spec §4 test-device invariants to one
// registration write and returns the write to persist. stored is the row
// that write will merge into: the current (in.RegionID, in.Token) row, or
// the zero Registration when there is none.
//
// The rules hold for the merged row, where an absent in.TestDevice keeps
// stored.TestDevice:
//
//   - A test device must be traceable to a human. Its description is the
//     incoming one if non-blank, else the stored one, and must be non-blank
//     (ErrDescriptionRequired) and at most MaxDescriptionLen bytes
//     (ErrDescriptionTooLong). A blank incoming description is dropped from
//     the write, so the stored one stays.
//   - An explicit test_device=false demotes the device and clears its
//     description.
//   - Otherwise the row is not a test device, and an incoming description
//     is dropped from the write.
//
// ResolveRegister is pure. A Repository.Register implementation calls it
// between reading stored and writing the result, inside one write
// transaction, so the read cannot go stale before the write; the
// transaction is the only part an adapter supplies.
func ResolveRegister(stored Registration, in Upsert) (Upsert, error) {
	isTest := stored.TestDevice
	if in.TestDevice != nil {
		isTest = *in.TestDevice
	}
	write := in
	switch {
	case isTest:
		inBlank := in.Description != nil && strings.TrimSpace(*in.Description) == ""
		merged := stored.Description
		if in.Description != nil && !inBlank {
			merged = *in.Description
		}
		switch {
		case strings.TrimSpace(merged) == "":
			return Upsert{}, ErrDescriptionRequired
		case len(merged) > MaxDescriptionLen:
			return Upsert{}, ErrDescriptionTooLong
		case inBlank:
			write.Description = nil
		}
	case in.TestDevice != nil:
		cleared := ""
		write.Description = &cleared
	default:
		write.Description = nil
	}
	return write, nil
}

// Repository stores push registrations. Implementations must be safe for
// concurrent use.
type Repository interface {
	// Upsert inserts or refreshes the (region, token) row, always updating
	// last_seen_at. Must be atomic under concurrent first registration.
	Upsert(ctx context.Context, in Upsert, now time.Time) error
	// Register reads the current (region, token) row, resolves the write
	// against it with ResolveRegister, and upserts the result, all inside
	// one write transaction. ResolveRegister's errors are returned wrapped.
	Register(ctx context.Context, in Upsert, now time.Time) error
	Get(ctx context.Context, regionID int64, token string) (Registration, error)
	// Delete removes one region's registration; ErrNotFound if absent.
	Delete(ctx context.Context, regionID int64, token string) error
	// DeleteByToken removes the token everywhere (terminal APNs feedback is
	// not region-scoped); returns rows removed.
	DeleteByToken(ctx context.Context, token string) (int64, error)
	// Prune deletes rows whose last_seen_at is before cutoff; returns count.
	Prune(ctx context.Context, cutoff time.Time) (int64, error)
	// ListAudience returns up to limit registrations in regionID with
	// id > afterID, ascending by id; testOnly restricts to test devices.
	// Paging on the monotonic id (not last_seen_at) is what makes the alert
	// push cursor stable across a long send (design spec §2.3).
	ListAudience(ctx context.Context, regionID int64, testOnly bool, afterID int64, limit int) ([]Registration, error)
	// Activity reports age bands and audience totals as of the supplied time.
	Activity(ctx context.Context, regionID int64, now time.Time) (Activity, error)
	// CountAudience is the size of the same set, split by platform.
	CountAudience(ctx context.Context, regionID int64, testOnly bool) (AudienceCount, error)
	// CountAudiences returns both full and test-device counts from a single
	// consistent read snapshot.
	CountAudiences(ctx context.Context, regionID int64) (AudienceCounts, error)
	// CountAudienceLocaleGroups returns counts by stored locale, platform,
	// and test-device membership in one read, without fetching device rows.
	CountAudienceLocaleGroups(ctx context.Context, regionID int64) ([]AudienceLocaleGroup, error)
	// ListTestDevicesWithCount filters a region's test devices before
	// paging most recently seen first. The page and matching count share
	// one read snapshot.
	ListTestDevicesWithCount(ctx context.Context, regionID int64, request TestDevicePageRequest) ([]Registration, int64, error)
}

// AudienceCounts pairs a region's full and test-device counts from a single
// read snapshot.
type AudienceCounts struct {
	All  AudienceCount
	Test AudienceCount
}

// AudienceLocaleGroup counts registrations that share a reported locale,
// platform and test-device flag. Locale has not been matched to a translation.
type AudienceLocaleGroup struct {
	Locale     string
	Platform   string
	TestDevice bool
	Count      int64
}
