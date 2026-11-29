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

func (r *deliveryRepo) Buckets(ctx context.Context, regionID int64, since, until time.Time, step time.Duration) ([]deliveries.BucketCount, error) {
	stepSec := int64(step / time.Second)
	if stepSec <= 0 {
		return nil, fmt.Errorf("sqlite: delivery buckets: step %s is under a second", step)
	}
	rows, err := r.q.PushDeliveryBuckets(ctx, gen.PushDeliveryBucketsParams{
		Step: stepSec, RegionID: regionID, Since: since.Unix(), Until: until.Unix(),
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

func (r *deliveryRepo) TopReasons(ctx context.Context, regionID int64, since, until time.Time, liveOnly bool, limit int) ([]deliveries.ReasonCount, error) {
	rows, err := r.q.PushDeliveryTopReasons(ctx, gen.PushDeliveryTopReasonsParams{
		RegionID: regionID, Since: since.Unix(), Until: until.Unix(), LiveOnly: liveOnly, MaxRows: int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: delivery failure reasons (region %d): %w", regionID, err)
	}
	out := make([]deliveries.ReasonCount, 0, len(rows))
	for _, row := range rows {
		out = append(out, deliveries.ReasonCount{Reason: row.Reason, Count: row.N})
	}
	return out, nil
}

// filterWindow resolves a Filter's optional window to epoch bounds.
func filterWindow(f deliveries.Filter) (since, until int64) {
	since, until = math.MinInt64, math.MaxInt64
	if f.Since != nil {
		since = f.Since.Unix()
	}
	if f.Until != nil {
		until = f.Until.Unix()
	}
	return since, until
}

func (r *deliveryRepo) List(ctx context.Context, f deliveries.Filter, limit, offset int) ([]deliveries.Row, error) {
	since, until := filterWindow(f)
	rows, err := r.q.ListPushDeliveries(ctx, gen.ListPushDeliveriesParams{
		RegionID: f.RegionID, StatusFilter: f.Status, Platform: string(f.Platform), Kind: string(f.Kind),
		Q: f.Query, Since: since, Until: until, MaxRows: int64(limit), SkipRows: int64(offset),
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

func (r *deliveryRepo) Count(ctx context.Context, f deliveries.Filter) (int64, error) {
	since, until := filterWindow(f)
	n, err := r.q.CountPushDeliveries(ctx, gen.CountPushDeliveriesParams{
		RegionID: f.RegionID, StatusFilter: f.Status, Platform: string(f.Platform), Kind: string(f.Kind),
		Q: f.Query, Since: since, Until: until,
	})
	if err != nil {
		return 0, fmt.Errorf("sqlite: count deliveries (region %d): %w", f.RegionID, err)
	}
	return n, nil
}
