package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"time"

	"github.com/OneBusAway/sidecar/internal/deliveries"
	"github.com/OneBusAway/sidecar/internal/store/sqlite/gen"
)

// deliveryRepo implements deliveries.Repository. Its error strings never
// carry a token: rows hold only a suffix and a hash.
type deliveryRepo struct {
	db *sql.DB
	q  *gen.Queries
}

// Deliveries returns the deliveries.Repository backed by this store (admin
// parity contract section C).
func (s *Store) Deliveries() deliveries.Repository {
	return &deliveryRepo{db: s.db, q: s.q}
}

func deliveryFromRow(r gen.PushDelivery) deliveries.Row {
	var pushID *int64
	if r.AlertPushID.Valid {
		id := r.AlertPushID.Int64
		pushID = &id
	}
	return deliveries.Row{
		ID: r.ID,
		Delivery: deliveries.Delivery{
			RegionID: r.RegionID, Kind: deliveries.Kind(r.Kind), Platform: deliveries.Platform(r.Platform),
			Status: deliveries.Status(r.Status), ErrorMessage: r.ErrorMessage, NotifID: r.NotifID.String,
			AlertPushID: pushID, TokenSuffix: r.TokenSuffix, TokenHash: r.TokenSha256,
			APNSEnvironment: deliveries.APNSEnvironment(r.ApnsEnvironment),
		},
		CreatedAt: unixToTime(r.CreatedAt), UpdatedAt: unixToTime(r.UpdatedAt),
	}
}

// Record inserts every row in one transaction: a batch of alert rows lands
// whole or not at all.
func (r *deliveryRepo) Record(ctx context.Context, ds []deliveries.Delivery, now time.Time) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: record deliveries: begin tx: %w", err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()
	q := r.q.WithTx(tx)
	for _, d := range ds {
		var pushID sql.NullInt64
		if d.AlertPushID != nil {
			pushID = sql.NullInt64{Int64: *d.AlertPushID, Valid: true}
		}
		at := now
		if !d.At.IsZero() {
			at = d.At
		}
		if err := q.InsertPushDelivery(ctx, gen.InsertPushDeliveryParams{
			RegionID: d.RegionID, Kind: string(d.Kind), Platform: string(d.Platform), Status: string(d.Status),
			ErrorMessage: d.ErrorMessage, NotifID: sql.NullString{String: d.NotifID, Valid: d.NotifID != ""},
			AlertPushID: pushID, TokenSuffix: d.TokenSuffix, TokenSha256: d.TokenHash, CreatedAt: at.Unix(),
			ApnsEnvironment: string(d.APNSEnvironment),
		}); err != nil {
			return fmt.Errorf("sqlite: record %s delivery (region %d): %w", d.Kind, d.RegionID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: record deliveries: commit: %w", err)
	}
	return nil
}

func (r *deliveryRepo) MarkByNotifID(ctx context.Context, notifID string, status deliveries.Status, reason string, now time.Time) (bool, error) {
	n, err := r.q.MarkPushDeliveryByNotifID(ctx, gen.MarkPushDeliveryByNotifIDParams{
		Status: string(status), Reason: reason, Now: now.Unix(), NotifID: sql.NullString{String: notifID, Valid: true},
	})
	if err != nil {
		return false, fmt.Errorf("sqlite: mark delivery %s: %w", status, err)
	}
	return n > 0, nil
}

// MarkAlertTokens applies a batch's outcomes in one transaction.
func (r *deliveryRepo) MarkAlertTokens(ctx context.Context, alertPushID int64, outcomes []deliveries.TokenOutcome, now time.Time) (int64, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("sqlite: mark alert push %d deliveries: begin tx: %w", alertPushID, err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()
	q := r.q.WithTx(tx)
	var moved int64
	for _, o := range outcomes {
		n, err := q.MarkPushDeliveryByAlertToken(ctx, gen.MarkPushDeliveryByAlertTokenParams{
			Status: string(o.Status), Reason: o.Reason, Now: now.Unix(),
			AlertPushID: sql.NullInt64{Int64: alertPushID, Valid: true}, TokenSha256: o.Hash,
		})
		if err != nil {
			return 0, fmt.Errorf("sqlite: mark alert push %d delivery: %w", alertPushID, err)
		}
		moved += n
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("sqlite: mark alert push %d deliveries: commit: %w", alertPushID, err)
	}
	return moved, nil
}

func (r *deliveryRepo) PruneBatch(ctx context.Context, cutoff time.Time, limit int) (int64, error) {
	n, err := r.q.PrunePushDeliveriesBatch(ctx, gen.PrunePushDeliveriesBatchParams{Cutoff: cutoff.Unix(), MaxRows: int64(limit)})
	if err != nil {
		return 0, fmt.Errorf("sqlite: prune deliveries: %w", err)
	}
	return n, nil
}

func bucketsWith(ctx context.Context, q *gen.Queries, regionID int64, since, until time.Time, step time.Duration, environment deliveries.APNSEnvironment) ([]deliveries.BucketCount, error) {
	stepSec := int64(step / time.Second)
	if stepSec <= 0 {
		return nil, fmt.Errorf("sqlite: delivery buckets: step %s is under a second", step)
	}
	rows, err := q.PushDeliveryBuckets(ctx, gen.PushDeliveryBucketsParams{
		Step: stepSec, RegionID: regionID, Since: deliveryStartSecond(since), Until: until.Unix(),
		ApnsEnvironment: string(environment),
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: delivery buckets (region %d): %w", regionID, err)
	}
	out := make([]deliveries.BucketCount, 0, len(rows))
	for _, row := range rows {
		out = append(out, deliveries.BucketCount{
			Bucket: row.Bucket, Platform: deliveries.Platform(row.Platform), Kind: deliveries.Kind(row.Kind),
			Status: deliveries.Status(row.Status), N: row.N,
		})
	}
	return out, nil
}

func topReasonsWith(ctx context.Context, q *gen.Queries, params gen.PushDeliveryTopReasonsParams) ([]deliveries.ReasonCount, error) {
	rows, err := q.PushDeliveryTopReasons(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("sqlite: delivery failure reasons (region %d): %w", params.RegionID, err)
	}
	out := make([]deliveries.ReasonCount, 0, len(rows))
	for _, row := range rows {
		out = append(out, deliveries.ReasonCount{Reason: row.Reason, Count: row.N})
	}
	return out, nil
}

// SummaryInputs reads bucketed counts and both top failure-reason series from
// one read transaction.
func (r *deliveryRepo) SummaryInputs(ctx context.Context, regionID int64, since, until time.Time, step time.Duration, reasonLimit int, environment deliveries.APNSEnvironment) (deliveries.SummaryInputs, error) {
	return readTx(ctx, r.db, r.q, fmt.Sprintf("delivery summary (region %d)", regionID), func(q *gen.Queries) (deliveries.SummaryInputs, error) {
		counts, err := bucketsWith(ctx, q, regionID, since, until, step, environment)
		if err != nil {
			return deliveries.SummaryInputs{}, err
		}
		params := gen.PushDeliveryTopReasonsParams{
			RegionID: regionID, Since: deliveryStartSecond(since), Until: until.Unix(),
			MaxRows: int64(reasonLimit), ApnsEnvironment: string(environment),
		}
		reasons, err := topReasonsWith(ctx, q, params)
		if err != nil {
			return deliveries.SummaryInputs{}, err
		}
		params.LiveOnly = true
		liveReasons, err := topReasonsWith(ctx, q, params)
		if err != nil {
			return deliveries.SummaryInputs{}, err
		}
		return deliveries.SummaryInputs{Counts: counts, Reasons: reasons, LiveReasons: liveReasons}, nil
	})
}

// deliveryStartSecond is the first whole second inside an inclusive window.
func deliveryStartSecond(t time.Time) int64 {
	second := t.Unix()
	if t.Nanosecond() != 0 {
		second++
	}
	return second
}

// filterWindow resolves a Filter's optional window to epoch bounds.
func filterWindow(f deliveries.Filter) (since, until int64) {
	since, until = math.MinInt64, math.MaxInt64
	if f.Since != nil {
		since = deliveryStartSecond(*f.Since)
	}
	if f.Until != nil {
		until = f.Until.Unix()
	}
	return since, until
}

func listDeliveriesWith(ctx context.Context, q *gen.Queries, f deliveries.Filter, limit, offset int, before *deliveries.Row) ([]deliveries.Row, error) {
	since, until := filterWindow(f)
	untilID := int64(math.MaxInt64)
	if before != nil {
		// This boundary came from an earlier page of the same snapshot.
		// Delivery IDs are positive and break ties in second-resolution dates.
		until, untilID = before.CreatedAt.Unix(), before.ID-1
	}
	rows, err := q.ListPushDeliveries(ctx, gen.ListPushDeliveriesParams{
		RegionID: f.RegionID, StatusFilter: f.Status, Platform: string(f.Platform), Kind: string(f.Kind),
		ApnsEnvironment: string(f.APNSEnvironment),
		Q:               f.Query, Since: since, Until: until, UntilID: untilID, MaxRows: int64(limit), SkipRows: int64(offset),
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: list deliveries (region %d): %w", f.RegionID, err)
	}
	out := make([]deliveries.Row, 0, len(rows))
	for _, row := range rows {
		out = append(out, deliveryFromRow(row))
	}
	return out, nil
}

func countDeliveriesWith(ctx context.Context, q *gen.Queries, f deliveries.Filter) (int64, error) {
	since, until := filterWindow(f)
	n, err := q.CountPushDeliveries(ctx, gen.CountPushDeliveriesParams{
		RegionID: f.RegionID, StatusFilter: f.Status, Platform: string(f.Platform), Kind: string(f.Kind),
		ApnsEnvironment: string(f.APNSEnvironment),
		Q:               f.Query, Since: since, Until: until,
	})
	if err != nil {
		return 0, fmt.Errorf("sqlite: count deliveries (region %d): %w", f.RegionID, err)
	}
	return n, nil
}

// ListWithCount returns one offset page of rows matching f, newest first,
// paired with the total matching count from one read transaction.
func (r *deliveryRepo) ListWithCount(ctx context.Context, f deliveries.Filter, limit, offset int) ([]deliveries.Row, int64, error) {
	type res struct {
		rows  []deliveries.Row
		total int64
	}
	got, err := readTx(ctx, r.db, r.q, fmt.Sprintf("list deliveries with count (region %d)", f.RegionID), func(q *gen.Queries) (res, error) {
		total, err := countDeliveriesWith(ctx, q, f)
		if err != nil {
			return res{}, err
		}
		rows, err := listDeliveriesWith(ctx, q, f, limit, offset, nil)
		if err != nil {
			return res{}, err
		}
		return res{rows: rows, total: total}, nil
	})
	if err != nil {
		return nil, 0, err
	}
	return got.rows, got.total, nil
}

func (r *deliveryRepo) ExportSnapshot(ctx context.Context, f deliveries.Filter, pageSize int, visit func([]deliveries.Row) error) error {
	if pageSize < 1 {
		return fmt.Errorf("sqlite: delivery export: invalid page size %d", pageSize)
	}
	return readTxErr(ctx, r.db, r.q, fmt.Sprintf("export deliveries (region %d)", f.RegionID), func(q *gen.Queries) error {
		var before *deliveries.Row
		for {
			rows, err := listDeliveriesWith(ctx, q, f, pageSize, 0, before)
			if err != nil {
				return err
			}
			if err := visit(rows); err != nil {
				return err
			}
			if len(rows) < pageSize {
				return nil
			}
			before = &rows[len(rows)-1]
		}
	})
}
