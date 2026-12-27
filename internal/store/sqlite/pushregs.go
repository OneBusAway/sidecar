package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/OneBusAway/sidecar/internal/pushreg"
	"github.com/OneBusAway/sidecar/internal/store/sqlite/gen"
)

// Error strings from this repo deliberately never embed token values:
// tokens are device-addressable secrets (spec section 13), errors get
// logged verbatim by callers, and scrubbing at the source is what makes
// httpapi's sanitizeToken defense-in-depth rather than the only line.
type pushRegRepo struct {
	db *sql.DB
	q  *gen.Queries
}

// upsertPushRegistrationSQL is hand-written rather than sqlc-generated: see
// the comment at the top of queries/pushregs.sql for why. It is a single
// atomic statement -- the whole point being that two concurrent first
// registrations for the same (region, token) both hit this one INSERT, one
// wins the row and the other transparently follows the ON CONFLICT branch,
// with no application-level retry.
//
// The three CASE WHEN ? THEN excluded.col ELSE push_registrations.col END
// expressions on locale, test_device and description are the sticky-field semantics (spec section 4): each of
// locale, test_device, and description carries its own independent
// set-flag, so a caller can overwrite one without touching the others.
// operating_system and last_seen_at have no such flag -- every
// registration restates its own build's platform, and every registration is
// by definition a sighting. apns_sandbox is overwritten too unless the
// caller sets KeepStoredAPNSSandbox (the alarm side effect, which is not a
// registration and may not know the build's APNs environment).
const upsertPushRegistrationSQL = `
INSERT INTO push_registrations (
  region_id, token, operating_system, apns_sandbox,
  locale, test_device, description,
  last_seen_at, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (region_id, token) DO UPDATE SET
  operating_system = excluded.operating_system,
  apns_sandbox     = CASE WHEN CAST(? AS BOOLEAN) THEN push_registrations.apns_sandbox ELSE excluded.apns_sandbox END,
  locale           = CASE WHEN CAST(? AS BOOLEAN) THEN excluded.locale      ELSE push_registrations.locale      END,
  test_device      = CASE WHEN CAST(? AS BOOLEAN) THEN excluded.test_device ELSE push_registrations.test_device END,
  description      = CASE WHEN CAST(? AS BOOLEAN) THEN excluded.description ELSE push_registrations.description END,
  last_seen_at     = excluded.last_seen_at,
  updated_at       = excluded.updated_at
`

// deref returns *p, or fallback if p is nil.
func deref[T any](p *T, fallback T) T {
	if p == nil {
		return fallback
	}
	return *p
}

func (r *pushRegRepo) Upsert(ctx context.Context, in pushreg.Upsert, now time.Time) error {
	if err := in.Validate(); err != nil {
		return fmt.Errorf("sqlite: upsert push registration (region %d): %w", in.RegionID, err)
	}
	ts := now.Unix()
	_, err := r.db.ExecContext(ctx, upsertPushRegistrationSQL,
		in.RegionID, in.Token, in.OperatingSystem, in.APNSSandbox,
		deref(in.Locale, ""), deref(in.TestDevice, false), deref(in.Description, ""),
		ts, ts, ts,
		in.KeepStoredAPNSSandbox,
		in.Locale != nil, in.TestDevice != nil, in.Description != nil,
	)
	if err != nil {
		return fmt.Errorf("sqlite: upsert push registration (region %d): %w", in.RegionID, err)
	}
	return nil
}

// Register performs a serialized read-resolve-write inside one immediate write
// transaction (the store opens with _txlock=immediate) so concurrent
// registrations on the same (region, token) cannot interleave stale
// test_device/description snapshots into an invalid row. The rule itself is
// pushreg.ResolveRegister; this method only supplies the transaction.
func (r *pushRegRepo) Register(ctx context.Context, in pushreg.Upsert, now time.Time) error {
	if err := in.Validate(); err != nil {
		return fmt.Errorf("sqlite: register push registration (region %d): %w", in.RegionID, err)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: register push registration (region %d): begin tx: %w", in.RegionID, err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()

	row, err := r.q.WithTx(tx).GetPushRegistration(ctx, gen.GetPushRegistrationParams{
		RegionID: in.RegionID, Token: in.Token,
	})
	var stored pushreg.Registration
	switch {
	case err == nil:
		stored = pushRegistrationFromRow(row)
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("sqlite: register push registration (region %d): %w", in.RegionID, err)
	}

	write, err := pushreg.ResolveRegister(stored, in)
	if err != nil {
		return fmt.Errorf("sqlite: register push registration (region %d): %w", in.RegionID, err)
	}

	ts := now.Unix()
	if _, err := tx.ExecContext(ctx, upsertPushRegistrationSQL,
		write.RegionID, write.Token, write.OperatingSystem, write.APNSSandbox,
		deref(write.Locale, ""), deref(write.TestDevice, false), deref(write.Description, ""),
		ts, ts, ts,
		write.KeepStoredAPNSSandbox,
		write.Locale != nil, write.TestDevice != nil, write.Description != nil,
	); err != nil {
		return fmt.Errorf("sqlite: register push registration (region %d): %w", in.RegionID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: register push registration (region %d): commit: %w", in.RegionID, err)
	}
	return nil
}

func pushRegistrationFromRow(row gen.PushRegistration) pushreg.Registration {
	return pushreg.Registration{
		ID:              row.ID,
		RegionID:        row.RegionID,
		Token:           row.Token,
		OperatingSystem: row.OperatingSystem,
		Locale:          row.Locale,
		APNSSandbox:     row.ApnsSandbox,
		TestDevice:      row.TestDevice,
		Description:     row.Description,
		LastSeenAt:      unixToTime(row.LastSeenAt),
		CreatedAt:       unixToTime(row.CreatedAt),
	}
}

func (r *pushRegRepo) Get(ctx context.Context, regionID int64, token string) (pushreg.Registration, error) {
	row, err := r.q.GetPushRegistration(ctx, gen.GetPushRegistrationParams{RegionID: regionID, Token: token})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return pushreg.Registration{}, fmt.Errorf("sqlite: get push registration (region %d): %w", regionID, pushreg.ErrNotFound)
		}
		return pushreg.Registration{}, fmt.Errorf("sqlite: get push registration (region %d): %w", regionID, err)
	}
	return pushRegistrationFromRow(row), nil
}

func (r *pushRegRepo) Delete(ctx context.Context, regionID int64, token string) error {
	n, err := r.q.DeletePushRegistration(ctx, gen.DeletePushRegistrationParams{RegionID: regionID, Token: token})
	if err != nil {
		return fmt.Errorf("sqlite: delete push registration (region %d): %w", regionID, err)
	}
	if n == 0 {
		return fmt.Errorf("sqlite: delete push registration (region %d): %w", regionID, pushreg.ErrNotFound)
	}
	return nil
}

func (r *pushRegRepo) DeleteByToken(ctx context.Context, token string) (int64, error) {
	n, err := r.q.DeletePushRegistrationsByToken(ctx, token)
	if err != nil {
		return 0, fmt.Errorf("sqlite: delete push registrations by token: %w", err)
	}
	return n, nil
}

func (r *pushRegRepo) Prune(ctx context.Context, cutoff time.Time) (int64, error) {
	n, err := r.q.PrunePushRegistrations(ctx, cutoff.Unix())
	if err != nil {
		return 0, fmt.Errorf("sqlite: prune push registrations before %v: %w", cutoff, err)
	}
	return n, nil
}

// ListAudience pages a region's registrations by ascending id (design spec
// section 2.3). The caller resumes at the last id it saw, so a registration
// created mid-send lands after the cursor and a deleted one is simply absent
// from the next page -- no token is ever visited twice or skipped.
func (r *pushRegRepo) ListAudience(ctx context.Context, regionID int64, testOnly bool, afterID int64, limit int) ([]pushreg.Registration, error) {
	rows, err := r.q.ListPushAudience(ctx, gen.ListPushAudienceParams{
		RegionID: regionID, AfterID: afterID, TestOnly: testOnly, Limit: int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: list push audience (region %d): %w", regionID, err)
	}
	out := make([]pushreg.Registration, 0, len(rows))
	for _, row := range rows {
		out = append(out, pushRegistrationFromRow(row))
	}
	return out, nil
}

func countAudienceWith(ctx context.Context, q *gen.Queries, regionID int64, testOnly bool) (pushreg.AudienceCount, error) {
	rows, err := q.CountPushAudience(ctx, gen.CountPushAudienceParams{RegionID: regionID, TestOnly: testOnly})
	if err != nil {
		return pushreg.AudienceCount{}, fmt.Errorf("sqlite: count push audience (region %d): %w", regionID, err)
	}
	var c pushreg.AudienceCount
	for _, row := range rows {
		switch row.OperatingSystem {
		case pushreg.OSIOS:
			c.IOS = row.N
		case pushreg.OSAndroid:
			c.Android = row.N
		}
		c.Total += row.N
	}
	return c, nil
}

// CountAudience is the size of the ListAudience set, split by platform.
// Platforms absent from the region contribute no row, so their count stays
// zero; Total is summed from the rows rather than queried separately, which
// keeps it consistent with the split by construction.
func (r *pushRegRepo) CountAudience(ctx context.Context, regionID int64, testOnly bool) (pushreg.AudienceCount, error) {
	return countAudienceWith(ctx, r.q, regionID, testOnly)
}

// CountAudiences returns both the full and test-only audience counts from a
// single read transaction so the two splits observe the same snapshot.
func (r *pushRegRepo) CountAudiences(ctx context.Context, regionID int64) (pushreg.AudienceCounts, error) {
	return readTx(ctx, r.db, r.q, fmt.Sprintf("count push audiences (region %d)", regionID), func(q *gen.Queries) (pushreg.AudienceCounts, error) {
		all, err := countAudienceWith(ctx, q, regionID, false)
		if err != nil {
			return pushreg.AudienceCounts{}, err
		}
		test, err := countAudienceWith(ctx, q, regionID, true)
		if err != nil {
			return pushreg.AudienceCounts{}, err
		}
		return pushreg.AudienceCounts{All: all, Test: test}, nil
	})
}

func (r *pushRegRepo) CountAudienceLocaleGroups(ctx context.Context, regionID int64) ([]pushreg.AudienceLocaleGroup, error) {
	rows, err := r.q.CountPushAudienceLocaleGroups(ctx, regionID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: count push audience languages (region %d): %w", regionID, err)
	}
	groups := make([]pushreg.AudienceLocaleGroup, 0, len(rows))
	for _, row := range rows {
		groups = append(groups, pushreg.AudienceLocaleGroup{
			Locale: row.Locale, Platform: row.OperatingSystem, TestDevice: row.TestDevice, Count: row.N,
		})
	}
	return groups, nil
}

func listTestDevicesWith(ctx context.Context, q *gen.Queries, regionID int64, request pushreg.TestDevicePageRequest, sandbox sql.NullBool) ([]pushreg.Registration, error) {
	rows, err := q.ListTestDevices(ctx, gen.ListTestDevicesParams{
		RegionID: regionID, Platform: request.Platform, Sandbox: sandbox,
		MaxRows: int64(request.Limit), SkipRows: int64(request.Offset),
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: list test devices (region %d): %w", regionID, err)
	}
	out := make([]pushreg.Registration, 0, len(rows))
	for _, row := range rows {
		out = append(out, pushRegistrationFromRow(row))
	}
	return out, nil
}

// ListTestDevicesWithCount returns one offset page of a region's test devices,
// most recently seen first, paired with the matching count from one
// read transaction.
func (r *pushRegRepo) ListTestDevicesWithCount(ctx context.Context, regionID int64, request pushreg.TestDevicePageRequest) ([]pushreg.Registration, int64, error) {
	var sandbox sql.NullBool
	if request.APNSSandbox != nil {
		sandbox = sql.NullBool{Bool: *request.APNSSandbox, Valid: true}
	}
	type res struct {
		list  []pushreg.Registration
		total int64
	}
	got, err := readTx(ctx, r.db, r.q, fmt.Sprintf("list test devices (region %d)", regionID), func(q *gen.Queries) (res, error) {
		total, err := q.CountMatchingTestDevices(ctx, gen.CountMatchingTestDevicesParams{
			RegionID: regionID, Platform: request.Platform, Sandbox: sandbox,
		})
		if err != nil {
			return res{}, fmt.Errorf("sqlite: count matching test devices (region %d): %w", regionID, err)
		}
		list, err := listTestDevicesWith(ctx, q, regionID, request, sandbox)
		if err != nil {
			return res{}, err
		}
		return res{list: list, total: total}, nil
	})
	if err != nil {
		return nil, 0, err
	}
	return got.list, got.total, nil
}
