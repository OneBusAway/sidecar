package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/OneBusAway/sidecar/internal/gateway"
	"github.com/OneBusAway/sidecar/internal/store/sqlite/gen"
)

// gatewayRepo implements gateway.Repository.
type gatewayRepo struct {
	db *sql.DB
	q  *gen.Queries
}

// Gateway returns the gateway.Repository backed by this store (admin
// parity contract item 15).
func (s *Store) Gateway() gateway.Repository {
	return &gatewayRepo{db: s.db, q: s.q}
}

func nullInt(v int64, valid bool) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: valid} }

func (r *gatewayRepo) RecordProbe(ctx context.Context, p gateway.Probe) error {
	var s gateway.Stats
	ok := p.Stats != nil
	if ok {
		s = *p.Stats
	}
	if err := r.q.InsertGatewayProbe(ctx, gen.InsertGatewayProbeParams{
		CheckedAt: p.CheckedAt.Unix(), Up: p.Up,
		BusyWorkers: nullInt(s.BusyWorkers, ok), QueueUsage: int64ToNullInt64(s.QueueUsage),
		IosSuccess: nullInt(s.IOSSuccess, ok), IosError: nullInt(s.IOSError, ok),
		AndroidSuccess: nullInt(s.AndroidSuccess, ok), AndroidError: nullInt(s.AndroidError, ok),
	}); err != nil {
		return fmt.Errorf("sqlite: record gateway probe: %w", err)
	}
	return nil
}

func (r *gatewayRepo) LatestProbe(ctx context.Context, through time.Time) (gateway.Probe, bool, error) {
	row, err := r.q.LatestGatewayProbe(ctx, through.Unix())
	if errors.Is(err, sql.ErrNoRows) {
		return gateway.Probe{}, false, nil
	}
	if err != nil {
		return gateway.Probe{}, false, fmt.Errorf("sqlite: latest gateway probe: %w", err)
	}
	p := gateway.Probe{CheckedAt: unixToTime(row.CheckedAt), Up: row.Up}
	// Queue usage may be absent even when the gateway reports other stats.
	if row.BusyWorkers.Valid {
		p.Stats = &gateway.Stats{
			BusyWorkers: row.BusyWorkers.Int64, QueueUsage: nullInt64ToPtr(row.QueueUsage),
			IOSSuccess: row.IosSuccess.Int64, IOSError: row.IosError.Int64,
			AndroidSuccess: row.AndroidSuccess.Int64, AndroidError: row.AndroidError.Int64,
		}
	}
	return p, true, nil
}

func (r *gatewayRepo) Uptime(ctx context.Context, since, through time.Time) (up, total int64, err error) {
	row, err := r.q.GatewayUptime(ctx, gen.GatewayUptimeParams{Since: since.Unix(), Through: through.Unix()})
	if err != nil {
		return 0, 0, fmt.Errorf("sqlite: gateway uptime: %w", err)
	}
	return row.UpCount, row.Total, nil
}

func (r *gatewayRepo) PruneProbes(ctx context.Context, cutoff time.Time) (int64, error) {
	n, err := r.q.PruneGatewayProbes(ctx, cutoff.Unix())
	if err != nil {
		return 0, fmt.Errorf("sqlite: prune gateway probes: %w", err)
	}
	return n, nil
}

func (r *gatewayRepo) HealthSnapshot(ctx context.Context, since, through time.Time) (gateway.HealthSnapshot, error) {
	return readTx(ctx, r.db, r.q, "read gateway health", func(q *gen.Queries) (gateway.HealthSnapshot, error) {
		snapshot := gatewayRepo{q: q}
		probe, ok, err := snapshot.LatestProbe(ctx, through)
		if err != nil {
			return gateway.HealthSnapshot{}, err
		}
		up, total, err := snapshot.Uptime(ctx, since, through)
		if err != nil {
			return gateway.HealthSnapshot{}, err
		}
		out := gateway.HealthSnapshot{Up: up, Total: total}
		if ok {
			out.Latest = &probe
		}
		return out, nil
	})
}
