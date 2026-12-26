package sqlite

import (
	"context"
	"fmt"
	"time"

	"github.com/OneBusAway/sidecar/internal/pushreg"
	"github.com/OneBusAway/sidecar/internal/store/sqlite/gen"
)

// Activity counts freshness bands and audiences in the same database read.
func (r *pushRegRepo) Activity(ctx context.Context, regionID int64, now time.Time) (pushreg.Activity, error) {
	const day = 24 * time.Hour
	rows, err := r.q.PushRegistrationActivity(ctx, gen.PushRegistrationActivityParams{
		RegionID: regionID, WeekAgo: now.Add(-7 * day).Unix(),
		MonthAgo: now.Add(-30 * day).Unix(), QuarterAgo: now.Add(-90 * day).Unix(),
	})
	if err != nil {
		return pushreg.Activity{}, fmt.Errorf("sqlite: count push registration activity (region %d): %w", regionID, err)
	}
	var report pushreg.Activity
	for _, row := range rows {
		band := &report.Bands[row.AgeBand]
		band.Total += row.N
		addActivityAudience(&report.Audience.All, row.OperatingSystem, row.N)
		if row.TestDevice {
			band.Test += row.N
			addActivityAudience(&report.Audience.Test, row.OperatingSystem, row.N)
		}
	}
	return report, nil
}

func addActivityAudience(count *pushreg.AudienceCount, platform string, n int64) {
	count.Total += n
	switch platform {
	case pushreg.OSIOS:
		count.IOS += n
	case pushreg.OSAndroid:
		count.Android += n
	}
}
