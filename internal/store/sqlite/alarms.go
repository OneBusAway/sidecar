package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/OneBusAway/sidecar/internal/alarms"
	"github.com/OneBusAway/sidecar/internal/store/sqlite/gen"
)

// Error strings from this repo deliberately never embed token and user_push_id values:
// tokens are device-addressable secrets (spec section 13), errors get
// logged verbatim by callers, and scrubbing at the source is what makes
// httpapi's sanitizeToken defense-in-depth rather than the only line.
type alarmRepo struct {
	db *sql.DB
	q  *gen.Queries
}

// int64ToNullInt64 converts alarms.NewAlarm.StopSequence (*int64, nil =
// omitted) to the NULLable column form.
func int64ToNullInt64(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}

// nullInt64ToPtr is int64ToNullInt64's inverse: it must preserve 0 as a real
// value (the trip's first stop), not collapse it to nil.
func nullInt64ToPtr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

func alarmFromRow(a gen.Alarm) alarms.Alarm {
	return alarms.Alarm{
		ID:              a.ID,
		RegionID:        a.RegionID,
		Token:           a.Token,
		APIVersion:      int(a.ApiVersion),
		UserPushID:      a.UserPushID,
		OperatingSystem: a.OperatingSystem,
		APNSSandbox:     a.ApnsSandbox,
		StopID:          a.StopID,
		TripID:          a.TripID,
		ServiceDate:     a.ServiceDate,
		VehicleID:       a.VehicleID,
		StopSequence:    nullInt64ToPtr(a.StopSequence),
		SecondsBefore:   a.SecondsBefore,
		Message:         a.Message,
		FailureCount:    a.FailureCount,
		CheckAfter:      checkAfterToTime(a.CheckAfter),
		CreatedAt:       unixToTime(a.CreatedAt),
	}
}

func alarmsFromRows(rows []gen.Alarm) []alarms.Alarm {
	out := make([]alarms.Alarm, len(rows))
	for i, row := range rows {
		out[i] = alarmFromRow(row)
	}
	return out
}

// checkAfterToTime maps the column's 0 ("due now") to the zero time.Time
// the domain uses for the same meaning; unixToTime would render it as the
// Unix epoch, which is a real instant. The column is NOT NULL DEFAULT 0
// rather than nullable so the sweep's predicate is one comparison and a
// fresh row needs no explicit value.
func checkAfterToTime(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return unixToTime(n)
}

func createAlarm(ctx context.Context, q *gen.Queries, in alarms.NewAlarm, now time.Time) (alarms.Alarm, error) {
	ts := now.Unix()
	row, err := q.CreateAlarm(ctx, gen.CreateAlarmParams{
		RegionID:        in.RegionID,
		Token:           in.Token,
		ApiVersion:      int64(in.APIVersion),
		UserPushID:      in.UserPushID,
		OperatingSystem: in.OperatingSystem,
		ApnsSandbox:     in.APNSSandbox,
		StopID:          in.StopID,
		TripID:          in.TripID,
		ServiceDate:     in.ServiceDate,
		VehicleID:       in.VehicleID,
		StopSequence:    int64ToNullInt64(in.StopSequence),
		SecondsBefore:   in.SecondsBefore,
		Message:         in.Message,
		Now:             ts,
	})
	if err != nil {
		if in.APIVersion == 1 && isUniqueViolation(err, "alarms.region_id") {
			return alarms.Alarm{}, fmt.Errorf("sqlite: create alarm (region %d): %w", in.RegionID, alarms.ErrDuplicate)
		}
		return alarms.Alarm{}, fmt.Errorf("sqlite: create alarm (region %d): %w", in.RegionID, err)
	}
	return alarmFromRow(row), nil
}

// Create atomically checks V1 idempotency and, when limit > 0, the per-device
// alarm limit before inserting. ErrDuplicate means an identical V1 alarm
// already exists; ErrDeviceLimit means the device has reached its limit.
// A non-positive limit disables the per-device cap while keeping V1 dedupe
// intact.
func (r *alarmRepo) Create(ctx context.Context, in alarms.NewAlarm, limit int64, now time.Time) (alarms.Alarm, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return alarms.Alarm{}, fmt.Errorf("sqlite: create alarm: begin tx: %w", err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()

	q := r.q.WithTx(tx)

	// Check V1 idempotency before enforcing the device limit.
	if v1Err := checkV1AlarmDuplicate(ctx, q, in); v1Err != nil {
		return alarms.Alarm{}, v1Err
	}
	if capErr := checkDeviceAlarmLimit(ctx, q, in.UserPushID, limit); capErr != nil {
		return alarms.Alarm{}, capErr
	}

	alarm, err := createAlarm(ctx, q, in, now)
	if err != nil {
		return alarms.Alarm{}, err
	}

	if commitErr := tx.Commit(); commitErr != nil {
		return alarms.Alarm{}, fmt.Errorf("sqlite: commit alarm transaction: %w", commitErr)
	}

	return alarm, nil
}

func checkV1AlarmDuplicate(ctx context.Context, q *gen.Queries, in alarms.NewAlarm) error {
	if in.APIVersion != 1 {
		return nil
	}
	_, err := q.FindV1Alarm(ctx, gen.FindV1AlarmParams{
		RegionID:    in.RegionID,
		UserPushID:  in.UserPushID,
		TripID:      in.TripID,
		StopID:      in.StopID,
		ServiceDate: in.ServiceDate,
	})
	if err == nil {
		return alarms.ErrDuplicate
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("sqlite: find v1 alarm (region %d): %w", in.RegionID, err)
	}
	return nil
}

func checkDeviceAlarmLimit(ctx context.Context, q *gen.Queries, userPushID string, limit int64) error {
	if limit <= 0 {
		return nil
	}
	count, err := q.CountAlarmsByUserPushID(ctx, userPushID)
	if err != nil {
		return fmt.Errorf("sqlite: count alarms by device: %w", err)
	}
	if count >= limit {
		return alarms.ErrDeviceLimit
	}
	return nil
}

func (r *alarmRepo) FindV1(ctx context.Context, key alarms.V1Key) (alarms.Alarm, error) {
	row, err := r.q.FindV1Alarm(ctx, gen.FindV1AlarmParams{
		RegionID:    key.RegionID,
		UserPushID:  key.UserPushID,
		TripID:      key.TripID,
		StopID:      key.StopID,
		ServiceDate: key.ServiceDate,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return alarms.Alarm{}, fmt.Errorf("sqlite: find v1 alarm (region %d): %w", key.RegionID, alarms.ErrNotFound)
		}
		return alarms.Alarm{}, fmt.Errorf("sqlite: find v1 alarm (region %d): %w", key.RegionID, err)
	}
	return alarmFromRow(row), nil
}

// Delete reports alarms.ErrNotFound for an unknown (region, token) pair --
// including a token that exists but in a different region, which is the
// region-scoping guarantee: a rider's DELETE against region 2 must not
// remove a row registered in region 1.
func (r *alarmRepo) Delete(ctx context.Context, regionID int64, token string) error {
	n, err := r.q.DeleteAlarmByToken(ctx, gen.DeleteAlarmByTokenParams{RegionID: regionID, Token: token})
	if err != nil {
		return fmt.Errorf("sqlite: delete alarm (region %d): %w", regionID, err)
	}
	if n == 0 {
		return fmt.Errorf("sqlite: delete alarm (region %d): %w", regionID, alarms.ErrNotFound)
	}
	return nil
}

// DeleteByID treats zero affected rows as success, not alarms.ErrNotFound:
// the scheduler sweep may race a rider's own cancel, and either way the row
// being gone is the goal.
func (r *alarmRepo) DeleteByID(ctx context.Context, id int64) error {
	if _, err := r.q.DeleteAlarmByID(ctx, id); err != nil {
		return fmt.Errorf("sqlite: delete alarm %d: %w", id, err)
	}
	return nil
}

func (r *alarmRepo) List(ctx context.Context) ([]alarms.Alarm, error) {
	rows, err := r.q.ListAlarms(ctx)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list alarms: %w", err)
	}
	return alarmsFromRows(rows), nil
}

func (r *alarmRepo) ListDue(ctx context.Context, now time.Time, limit int) ([]alarms.Alarm, error) {
	rows, err := r.q.ListDueAlarms(ctx, gen.ListDueAlarmsParams{Now: now.Unix(), MaxRows: int64(limit)})
	if err != nil {
		return nil, fmt.Errorf("sqlite: list due alarms: %w", err)
	}
	return alarmsFromRows(rows), nil
}

func (r *alarmRepo) CountByUserPushID(ctx context.Context, userPushID string) (int64, error) {
	n, err := r.q.CountAlarmsByUserPushID(ctx, userPushID)
	if err != nil {
		return 0, fmt.Errorf("sqlite: count alarms by device: %w", err)
	}
	return n, nil
}

// Defer treats a missing row as success, like DeleteByID: the sweep may
// race the rider's own cancel, and a deferral for a row that is gone has
// nothing left to do.
func (r *alarmRepo) Defer(ctx context.Context, id int64, until time.Time) error {
	if err := r.q.DeferAlarm(ctx, gen.DeferAlarmParams{CheckAfter: until.Unix(), ID: id}); err != nil {
		return fmt.Errorf("sqlite: defer alarm %d: %w", id, err)
	}
	return nil
}

// RecordFailure returns the new consecutive-failure streak via RETURNING,
// rather than a separate increment-then-read pair that would race a
// concurrent RecordFailure/ResetFailures call. The query stamps updated_at
// with SQLite's own unixepoch() rather than a bound now: RecordFailure takes
// no now time.Time (see queries/alarms.sql for why).
func (r *alarmRepo) RecordFailure(ctx context.Context, id int64) (int64, error) {
	n, err := r.q.RecordAlarmFailure(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("sqlite: record failure for alarm %d: %w", id, alarms.ErrNotFound)
		}
		return 0, fmt.Errorf("sqlite: record failure for alarm %d: %w", id, err)
	}
	return n, nil
}

func (r *alarmRepo) ResetFailures(ctx context.Context, id int64) error {
	if err := r.q.ResetAlarmFailures(ctx, id); err != nil {
		return fmt.Errorf("sqlite: reset failures for alarm %d: %w", id, err)
	}
	return nil
}

func (r *alarmRepo) QueueSummary(ctx context.Context, regionID int64, now time.Time) (alarms.QueueSummary, error) {
	row, err := r.q.AlarmQueueSummary(ctx, gen.AlarmQueueSummaryParams{
		RegionID: regionID, ObservedAt: now.Unix(),
	})
	if err != nil {
		return alarms.QueueSummary{}, fmt.Errorf("sqlite: summarize alarm queue (region %d): %w", regionID, err)
	}
	summary := alarms.QueueSummary{Total: row.Total, Due: row.Due, Failing: row.Failing}
	if row.NextDeferredCheck != 0 {
		next := unixToTime(row.NextDeferredCheck)
		summary.NextDeferredCheck = &next
	}
	return summary, nil
}

func listAlarmsPageWith(ctx context.Context, q *gen.Queries, regionID, afterID int64, limit int, filter alarms.QueueFilter) ([]alarms.Alarm, error) {
	rows, err := q.ListAlarmsByRegionPage(ctx, gen.ListAlarmsByRegionPageParams{
		RegionID: regionID, AfterID: afterID, MaxRows: int64(limit),
		QueueState: string(filter.State), ObservedAt: filter.ObservedAt.Unix(),
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: list alarms page (region %d): %w", regionID, err)
	}
	return alarmsFromRows(rows), nil
}

// ListByRegionPageWithCount returns one bounded page of a region's alarms
// after afterID together with the number matching filter from one read
// transaction.
func (r *alarmRepo) ListByRegionPageWithCount(ctx context.Context, regionID, afterID int64, limit int, filter alarms.QueueFilter) ([]alarms.Alarm, int64, error) {
	return r.listRegionWithCount(ctx, regionID, filter, func(q *gen.Queries) ([]alarms.Alarm, error) {
		return listAlarmsPageWith(ctx, q, regionID, afterID, limit, filter)
	})
}

// ListByRegion returns one region's alarms, oldest first, for the admin API.
func (r *alarmRepo) ListByRegion(ctx context.Context, regionID int64) ([]alarms.Alarm, error) {
	rows, err := r.q.ListAlarmsByRegion(ctx, regionID)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list alarms (region %d): %w", regionID, err)
	}
	return alarmsFromRows(rows), nil
}

// GetInRegion reports alarms.ErrNotFound for an unknown id -- including an
// id that exists but in a different region, which is the region-scoping
// guarantee: the query, not a Go comparison, is what makes an alarm
// addressed through the wrong region indistinguishable from one that does
// not exist.
func (r *alarmRepo) GetInRegion(ctx context.Context, regionID, id int64) (alarms.Alarm, error) {
	row, err := r.q.GetAlarmInRegion(ctx, gen.GetAlarmInRegionParams{ID: id, RegionID: regionID})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return alarms.Alarm{}, fmt.Errorf("sqlite: get alarm %d (region %d): %w", id, regionID, alarms.ErrNotFound)
		}
		return alarms.Alarm{}, fmt.Errorf("sqlite: get alarm %d (region %d): %w", id, regionID, err)
	}
	return alarmFromRow(row), nil
}

func countAlarmsByRegionWith(ctx context.Context, q *gen.Queries, regionID int64, filter alarms.QueueFilter) (int64, error) {
	n, err := q.CountAlarmsByRegion(ctx, gen.CountAlarmsByRegionParams{
		RegionID: regionID, QueueState: string(filter.State), ObservedAt: filter.ObservedAt.Unix(),
	})
	if err != nil {
		return 0, fmt.Errorf("sqlite: count alarms (region %d): %w", regionID, err)
	}
	return n, nil
}

func listAlarmsOffsetWith(ctx context.Context, q *gen.Queries, regionID int64, limit, offset int, newestFirst bool, filter alarms.QueueFilter) ([]alarms.Alarm, error) {
	var rows []gen.Alarm
	var err error
	if newestFirst {
		rows, err = q.ListAlarmsByRegionOffsetNewest(ctx, gen.ListAlarmsByRegionOffsetNewestParams{
			RegionID: regionID, MaxRows: int64(limit), SkipRows: int64(offset),
			QueueState: string(filter.State), ObservedAt: filter.ObservedAt.Unix(),
		})
	} else {
		rows, err = q.ListAlarmsByRegionOffset(ctx, gen.ListAlarmsByRegionOffsetParams{
			RegionID: regionID, MaxRows: int64(limit), SkipRows: int64(offset),
			QueueState: string(filter.State), ObservedAt: filter.ObservedAt.Unix(),
		})
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite: list alarms offset page (region %d): %w", regionID, err)
	}
	return alarmsFromRows(rows), nil
}

// ListByRegionOffsetWithCount returns one offset page of a region's alarms,
// oldest first by id or, with newestFirst, newest created first, paired with
// the number matching filter from one read transaction.
func (r *alarmRepo) ListByRegionOffsetWithCount(ctx context.Context, regionID int64, limit, offset int, newestFirst bool, filter alarms.QueueFilter) ([]alarms.Alarm, int64, error) {
	return r.listRegionWithCount(ctx, regionID, filter, func(q *gen.Queries) ([]alarms.Alarm, error) {
		return listAlarmsOffsetWith(ctx, q, regionID, limit, offset, newestFirst, filter)
	})
}

func (r *alarmRepo) listRegionWithCount(ctx context.Context, regionID int64, filter alarms.QueueFilter, fetch func(*gen.Queries) ([]alarms.Alarm, error)) ([]alarms.Alarm, int64, error) {
	type res struct {
		list  []alarms.Alarm
		total int64
	}
	got, err := readTx(ctx, r.db, r.q, fmt.Sprintf("list alarms with count (region %d)", regionID), func(q *gen.Queries) (res, error) {
		total, err := countAlarmsByRegionWith(ctx, q, regionID, filter)
		if err != nil {
			return res{}, err
		}
		list, err := fetch(q)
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
