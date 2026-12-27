package sqlite

import (
	"context"
	"fmt"
	"math"

	"github.com/OneBusAway/sidecar/internal/ghostbus"
	"github.com/OneBusAway/sidecar/internal/store/sqlite/gen"
)

func (r *ghostBusRepo) ListRecentPage(ctx context.Context, regionID int64, window ghostbus.ExportWindow, cursor ghostbus.ReportCursor, limit int) ([]ghostbus.Report, error) {
	if cursor.ID == 0 {
		cursor = ghostbus.ReportCursor{CreatedAtUnix: math.MaxInt64, ID: math.MaxInt64}
	}
	rows, err := r.q.ListRecentGhostBusReports(ctx, gen.ListRecentGhostBusReportsParams{
		RegionID: regionID, Since: window.Since, BeforeAt: int64ToNullInt64(window.Before),
		CursorCreatedAt: cursor.CreatedAtUnix, CursorID: cursor.ID, MaxRows: int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: list recent ghost bus reports (region %d): %w", regionID, err)
	}
	out := make([]ghostbus.Report, len(rows))
	for i, row := range rows {
		out[i] = ghostBusFromRow(row)
	}
	return out, nil
}
