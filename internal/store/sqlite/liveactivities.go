package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/OneBusAway/sidecar/internal/liveactivities"
	"github.com/OneBusAway/sidecar/internal/store/sqlite/gen"
)

// liveActivityRepo implements liveactivities.Repository. Error strings never
// embed tokens (device-addressable secrets, spec §13); callers still wrap
// with sanitizeToken as defense in depth.
type liveActivityRepo struct {
	db     *sql.DB
	q      *gen.Queries
	logger *slog.Logger
}

func (r *liveActivityRepo) fromRow(row gen.LiveActivity) liveactivities.LiveActivity {
	// One corrupt cell must not fail List for every subscription; the next
	// successful push overwrites it (design spec §3). The two ways a cell can
	// be unusable get distinct messages: a parse failure (err != nil) versus
	// valid JSON that decoded to a null "arrivals" (err == nil, Arrivals ==
	// nil) -- the latter should never be written by this adapter (RecordPush
	// and Upsert both normalize to an empty slice), so seeing it means
	// something else wrote the row.
	state := liveactivities.EmptyContentState()
	switch err := json.Unmarshal([]byte(row.LastContentState), &state); {
	case err != nil:
		r.logger.Warn("sqlite: live activity content state failed to parse; treating as empty",
			"id", row.ID, "region_id", row.RegionID, "err", err)
		state = liveactivities.EmptyContentState()
	case state.Arrivals == nil:
		r.logger.Warn("sqlite: live activity content state had a null arrivals list; treating as empty",
			"id", row.ID, "region_id", row.RegionID)
		state = liveactivities.EmptyContentState()
	}
	return liveactivities.LiveActivity{
		ID: row.ID, RegionID: row.RegionID, Token: row.Token, ActivityID: row.ActivityID,
		PushToken: row.PushToken, APNSSandbox: row.ApnsSandbox,
		StopID: row.StopID, RouteShortName: row.RouteShortName, TripHeadsign: row.TripHeadsign,
		TripID: row.TripID, ServiceDate: row.ServiceDate, VehicleID: row.VehicleID,
		StopSequence:        nullInt64ToPtr(row.StopSequence),
		LastContentState:    state,
		LastPushedAt:        nullUnixToTime(row.LastPushedAt),
		ConsecutiveFailures: row.ConsecutiveFailures,
		Revision:            row.Revision,
		ExpiresAt:           unixToTime(row.ExpiresAt),
		CreatedAt:           unixToTime(row.CreatedAt),
	}
}

// Upsert tries the update first; sql.ErrNoRows means no such active
// registration, so it inserts. Two concurrent first registrations both miss the
// update; the loser's insert violates live_activities_activity_idx and surfaces
// as ErrDuplicate for the caller's single retry (design spec §2.1).
//
// An expired, unreaped row with the same (region, activity_id) is left in place:
// the 8-hour expiry is hard (spec §2.1/6.1), so re-registration must not mint a
// new token or extend expires_at. The existing row is returned unchanged so the
// handler can answer with the same URL; the sweeper reaps the row shortly.
func (r *liveActivityRepo) Upsert(ctx context.Context, in liveactivities.NewLiveActivity, now time.Time) (liveactivities.LiveActivity, error) {
	ts := now.Unix()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return liveactivities.LiveActivity{}, fmt.Errorf("sqlite: upsert live activity (region %d): begin tx: %w", in.RegionID, err)
	}
	//nolint:errcheck // rollback after a successful commit is a documented no-op; the error is expected and safe to ignore
	defer func() { _ = tx.Rollback() }()
	q := r.q.WithTx(tx)

	row, err := q.UpdateLiveActivityRegistration(ctx, gen.UpdateLiveActivityRegistrationParams{
		PushToken: in.PushToken, ApnsSandbox: in.APNSSandbox,
		StopID: in.StopID, RouteShortName: in.RouteShortName, TripHeadsign: in.TripHeadsign,
		TripID: in.TripID, ServiceDate: in.ServiceDate, VehicleID: in.VehicleID,
		StopSequence: int64ToNullInt64(in.StopSequence),
		Now:          ts, RegionID: in.RegionID, ActivityID: in.ActivityID,
	})
	switch {
	case err == nil:
		if commitErr := tx.Commit(); commitErr != nil {
			return liveactivities.LiveActivity{}, fmt.Errorf("sqlite: upsert live activity (region %d): commit: %w", in.RegionID, commitErr)
		}
		return r.fromRow(row), nil
	case !errors.Is(err, sql.ErrNoRows):
		return liveactivities.LiveActivity{}, fmt.Errorf("sqlite: update live activity (region %d): %w", in.RegionID, err)
	}
	row, err = q.InsertLiveActivity(ctx, gen.InsertLiveActivityParams{
		RegionID: in.RegionID, Token: in.Token, ActivityID: in.ActivityID,
		PushToken: in.PushToken, ApnsSandbox: in.APNSSandbox,
		StopID: in.StopID, RouteShortName: in.RouteShortName, TripHeadsign: in.TripHeadsign,
		TripID: in.TripID, ServiceDate: in.ServiceDate, VehicleID: in.VehicleID,
		StopSequence: int64ToNullInt64(in.StopSequence),
		ExpiresAt:    in.ExpiresAt.Unix(), Now: ts,
	})
	if err == nil {
		if commitErr := tx.Commit(); commitErr != nil {
			return liveactivities.LiveActivity{}, fmt.Errorf("sqlite: upsert live activity (region %d): commit: %w", in.RegionID, commitErr)
		}
		return r.fromRow(row), nil
	}
	if !isUniqueViolation(err, "live_activities.region_id") {
		return liveactivities.LiveActivity{}, mapInsertErr(err, in.RegionID)
	}
	// Unique conflict: either a concurrent active insert race, or an expired
	// unreaped row exists (active rows would have been updated above). For an
	// expired row, preserve token/expires_at and return it unchanged.
	existing, getErr := q.GetLiveActivityByActivity(ctx, gen.GetLiveActivityByActivityParams{
		RegionID: in.RegionID, ActivityID: in.ActivityID,
	})
	if getErr != nil {
		if errors.Is(getErr, sql.ErrNoRows) {
			return liveactivities.LiveActivity{}, fmt.Errorf("sqlite: insert live activity (region %d): %w", in.RegionID, liveactivities.ErrDuplicate)
		}
		return liveactivities.LiveActivity{}, fmt.Errorf("sqlite: get live activity (region %d): %w", in.RegionID, getErr)
	}
	if existing.ExpiresAt <= ts {
		if commitErr := tx.Commit(); commitErr != nil {
			return liveactivities.LiveActivity{}, fmt.Errorf("sqlite: upsert live activity (region %d): commit: %w", in.RegionID, commitErr)
		}
		return r.fromRow(existing), nil
	}
	return liveactivities.LiveActivity{}, fmt.Errorf("sqlite: insert live activity (region %d): %w", in.RegionID, liveactivities.ErrDuplicate)
}

// mapInsertErr wraps an InsertLiveActivity error, translating the
// live_activities_activity_idx UNIQUE violation (two concurrent first
// registrations racing Upsert -- see Upsert's comment) into ErrDuplicate so
// the caller can retry once; every other error passes through wrapped only
// with context.
func mapInsertErr(err error, regionID int64) error {
	if isUniqueViolation(err, "live_activities.region_id") {
		return fmt.Errorf("sqlite: insert live activity (region %d): %w", regionID, liveactivities.ErrDuplicate)
	}
	return fmt.Errorf("sqlite: insert live activity (region %d): %w", regionID, err)
}

func (r *liveActivityRepo) Delete(ctx context.Context, regionID int64, token string) error {
	n, err := r.q.DeleteLiveActivityByToken(ctx, gen.DeleteLiveActivityByTokenParams{RegionID: regionID, Token: token})
	if err != nil {
		return fmt.Errorf("sqlite: delete live activity (region %d): %w", regionID, err)
	}
	if n == 0 {
		return fmt.Errorf("sqlite: delete live activity (region %d): %w", regionID, liveactivities.ErrNotFound)
	}
	return nil
}

// DeleteByID treats zero rows as success: the updater may race a rider's
// own DELETE, and either way the row being gone is the goal.
func (r *liveActivityRepo) DeleteByID(ctx context.Context, id, revision int64) (bool, error) {
	n, err := r.q.DeleteLiveActivityByID(ctx, gen.DeleteLiveActivityByIDParams{ID: id, Revision: revision})
	if err != nil {
		return false, fmt.Errorf("sqlite: delete live activity %d: %w", id, err)
	}
	return n > 0, nil
}

func (r *liveActivityRepo) DeleteByPushToken(ctx context.Context, pushToken string) (int64, error) {
	n, err := r.q.DeleteLiveActivitiesByPushToken(ctx, pushToken)
	if err != nil {
		return 0, fmt.Errorf("sqlite: delete live activities by push token: %w", err)
	}
	return n, nil
}

func (r *liveActivityRepo) Usage(ctx context.Context, regionID int64, activityID, pushToken, stopID string, now time.Time) (liveactivities.Usage, error) {
	row, err := r.q.LiveActivityUsage(ctx, gen.LiveActivityUsageParams{
		RegionID: regionID, PushToken: pushToken, StopID: stopID, ActivityID: activityID, Now: now.Unix(),
	})
	if err != nil {
		return liveactivities.Usage{}, fmt.Errorf("sqlite: live activity usage (region %d): %w", regionID, err)
	}
	var existingStop string
	switch v := row.ExistingStopID.(type) {
	case string:
		existingStop = v
	case []byte:
		existingStop = string(v)
	}
	return liveactivities.Usage{
		Total: row.Total, InRegion: row.InRegion, StopsInRegion: row.StopsInRegion,
		ForPushToken: row.ForPushToken, OnStop: row.OnStop,
		Exists: row.Existing > 0, ExistingStopID: existingStop,
	}, nil
}

func (r *liveActivityRepo) List(ctx context.Context) ([]liveactivities.LiveActivity, error) {
	rows, err := r.q.ListLiveActivities(ctx)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list live activities: %w", err)
	}
	out := make([]liveactivities.LiveActivity, len(rows))
	for i, row := range rows {
		out[i] = r.fromRow(row)
	}
	return out, nil
}

func (r *liveActivityRepo) RevisionMatches(ctx context.Context, id, revision int64) (bool, error) {
	current, err := r.q.GetLiveActivityRevision(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("sqlite: get live activity %d revision: %w", id, err)
	}
	return current == revision, nil
}

func (r *liveActivityRepo) RecordFailure(ctx context.Context, id, revision int64) (int64, bool, error) {
	n, err := r.q.RecordLiveActivityFailure(ctx, gen.RecordLiveActivityFailureParams{
		ID: id, Revision: revision,
	})
	if err == nil {
		return n, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("sqlite: record failure for live activity %d: %w", id, err)
	}
	if _, revErr := r.q.GetLiveActivityRevision(ctx, id); revErr != nil {
		if errors.Is(revErr, sql.ErrNoRows) {
			return 0, false, fmt.Errorf("sqlite: record failure for live activity %d: %w", id, liveactivities.ErrNotFound)
		}
		return 0, false, fmt.Errorf("sqlite: record failure for live activity %d: %w", id, revErr)
	}
	return 0, false, nil
}

func (r *liveActivityRepo) ResetFailures(ctx context.Context, id, revision int64) error {
	if err := r.q.ResetLiveActivityFailures(ctx, gen.ResetLiveActivityFailuresParams{
		ID: id, Revision: revision,
	}); err != nil {
		return fmt.Errorf("sqlite: reset failures for live activity %d: %w", id, err)
	}
	return nil
}

func (r *liveActivityRepo) RecordPush(ctx context.Context, id, revision int64, state liveactivities.ContentState, pushedAt time.Time) (bool, error) {
	if state.Arrivals == nil {
		state = liveactivities.EmptyContentState()
	}
	b, err := json.Marshal(state)
	if err != nil {
		return false, fmt.Errorf("sqlite: marshal content state for live activity %d: %w", id, err)
	}
	n, err := r.q.RecordLiveActivityPush(ctx, gen.RecordLiveActivityPushParams{
		LastContentState: string(b), PushedAt: timeToNullUnix(&pushedAt), ID: id, Revision: revision,
	})
	if err != nil {
		return false, fmt.Errorf("sqlite: record push for live activity %d: %w", id, err)
	}
	return n > 0, nil
}

// snapshotWith counts one region's unexpired activities in one statement, so
// the splits agree with each other.
func snapshotWith(ctx context.Context, q *gen.Queries, regionID int64, now, staleBefore time.Time) (liveactivities.Snapshot, error) {
	row, err := q.LiveActivitySnapshot(ctx, gen.LiveActivitySnapshotParams{
		RegionID: regionID, Now: now.Unix(), StaleBefore: sql.NullInt64{Int64: staleBefore.Unix(), Valid: true},
	})
	if err != nil {
		return liveactivities.Snapshot{}, fmt.Errorf("sqlite: live activity snapshot (region %d): %w", regionID, err)
	}
	return liveactivities.Snapshot{Active: row.Active, Stale: row.Stale, Failing: row.Failing, Sandbox: row.Sandbox}, nil
}

// SnapshotWithActive reads the overall summary, matching total and page
// from the same transaction so the counts cannot describe different rows.
func (r *liveActivityRepo) SnapshotWithActive(ctx context.Context, regionID int64, now, staleBefore time.Time, request liveactivities.ActivePageRequest) (liveactivities.ActivePage, error) {
	return readTx(ctx, r.db, r.q, fmt.Sprintf("snapshot live activities (region %d)", regionID), func(q *gen.Queries) (liveactivities.ActivePage, error) {
		snapshot, err := snapshotWith(ctx, q, regionID, now, staleBefore)
		if err != nil {
			return liveactivities.ActivePage{}, err
		}
		var sandbox sql.NullBool
		if request.APNSSandbox != nil {
			sandbox = sql.NullBool{Bool: *request.APNSSandbox, Valid: true}
		}
		cutoff := timeToNullUnix(&staleBefore)
		total := snapshot.Active
		if request.State != "" || sandbox.Valid {
			total, err = q.CountMatchingLiveActivities(ctx, gen.CountMatchingLiveActivitiesParams{
				RegionID: regionID, Now: now.Unix(), StaleBefore: cutoff,
				ActivityState: request.State, ApnsSandbox: sandbox,
			})
			if err != nil {
				return liveactivities.ActivePage{}, fmt.Errorf("sqlite: count matching live activities (region %d): %w", regionID, err)
			}
		}
		rows, err := q.ListActiveLiveActivities(ctx, gen.ListActiveLiveActivitiesParams{
			RegionID: regionID, Now: now.Unix(), StaleBefore: cutoff,
			ActivityState: request.State, ApnsSandbox: sandbox,
			MaxRows: int64(request.Limit), SkipRows: int64(request.Offset),
		})
		if err != nil {
			return liveactivities.ActivePage{}, fmt.Errorf("sqlite: list active live activities (region %d): %w", regionID, err)
		}
		out := liveactivities.ActivePage{
			Snapshot: snapshot, Matching: total, Activities: make([]liveactivities.LiveActivity, 0, len(rows)),
		}
		for _, row := range rows {
			out.Activities = append(out.Activities, r.fromRow(row))
		}
		return out, nil
	})
}
