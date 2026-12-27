package alerts

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound is returned when a lookup finds no row. Callers distinguish it
// with errors.Is; the HTTP layer maps it to 404.
var ErrNotFound = errors.New("alert not found")

// ErrInvalid is returned (wrapped) when Create or Update rejects an alert's
// text fields or active window. Callers distinguish it with errors.Is; the
// HTTP layer maps it to 400.
var ErrInvalid = errors.New("invalid alert")

// ValidationError is a domain validation failure wrapping ErrInvalid while
// keeping the caller-facing reason separate from repository framing.
type ValidationError struct {
	Reason error
}

// Error returns the caller-facing validation reason.
func (e *ValidationError) Error() string { return e.Reason.Error() }

// Unwrap exposes ErrInvalid to errors.Is.
func (e *ValidationError) Unwrap() error { return ErrInvalid }

// Invalid wraps err as a *ValidationError so callers can match ErrInvalid with
// errors.Is and recover the bare message with errors.As without store prefixes.
// Passing nil returns nil, and an existing *ValidationError is returned as-is.
func Invalid(err error) error {
	if err == nil {
		return nil
	}
	var ve *ValidationError
	if errors.As(err, &ve) {
		return err
	}
	return &ValidationError{Reason: err}
}

// NewAlert is the input to Create. AgencyID is already resolved — the CLI
// applies the region default before calling, so the stored value never changes
// underneath a published alert. Create rejects an empty AgencyID and an
// invalid start/end window itself, rather than trusting every caller to have
// checked first — see alertRepo.Create in the sqlite adapter and
// ValidateWindow.
type NewAlert struct {
	RegionID        int64
	AgencyID        string
	HeaderText      string
	DescriptionText string
	URL             string
	Cause           string
	Effect          string
	Severity        string
	StartTime       time.Time
	EndTime         *time.Time
	IsTest          bool
}

// Patch carries an edit. A nil field means "leave unchanged"; this is why
// every field is a pointer rather than a value.
type Patch struct {
	AgencyID        *string
	HeaderText      *string
	DescriptionText *string
	URL             *string
	Cause           *string
	Effect          *string
	Severity        *string
	StartTime       *time.Time
	EndTime         *time.Time
	ClearEndTime    bool // distinct from EndTime == nil, which means "unchanged"
	IsTest          *bool
}

// ListFilter selects alerts for administrative listing.
// A nil RegionID means every region. It is a pointer rather than a
// zero-sentinel because region 0 is a real region (Tampa Bay), so 0 must
// mean "region 0", not "all".
type ListFilter struct {
	RegionID *int64
	// WithTranslations attaches every listed alert's translations, read in
	// the same transaction as the alerts.
	WithTranslations bool
}

// Repository stores alerts. Implementations must be safe for concurrent use.
type Repository interface {
	Create(ctx context.Context, in NewAlert, now time.Time) (Alert, error)
	// CopyAsDraft copies alert content and its current translations inside
	// one region. It resets the schedule and starts unpublished.
	CopyAsDraft(ctx context.Context, regionID, alertID int64, now time.Time) (Alert, error)
	Get(ctx context.Context, id int64) (Alert, error)
	Update(ctx context.Context, id int64, p Patch, now time.Time) (Alert, error)
	SetPublished(ctx context.Context, id int64, published bool, now time.Time) error
	Delete(ctx context.Context, id int64) error
	List(ctx context.Context, f ListFilter) ([]Alert, error)

	// Feed returns published alerts for one region, newest first, capped at
	// limit, with translations attached. A nonempty agencyID filters before
	// the limit. Implementations run both queries in a single read transaction.
	Feed(ctx context.Context, regionID int64, agencyID string, includeTest bool, limit int) ([]Alert, error)

	UpsertTranslation(ctx context.Context, alertID int64, t Translation, now time.Time) error
	// UpsertTranslations saves one edit atomically, including when it updates both fields.
	UpsertTranslations(ctx context.Context, alertID int64, fields []Translation, now time.Time) error

	// DeleteTranslation removes every field row for one language on one
	// alert (language is normalized first). It returns ErrNotFound when no
	// rows matched, so the HTTP layer can 404.
	DeleteTranslation(ctx context.Context, alertID int64, language string) error
}
