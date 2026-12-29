package regions

import (
	"fmt"
	"time"
)

// ParseInstant parses s as RFC 3339 with an explicit UTC offset and returns
// the instant normalized to UTC.
//
// A naive datetime is rejected rather than guessed at: interpreting it in the
// server's local zone would place an alert or survey hours from where its
// author meant, and the regions directory carries no timezone to fall back on.
// Rejection messages name the region's configured timezone (or note that none is
// configured) so the caller knows which offset to write.
func ParseInstant(s string, region Region) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		// An empty Timezone is a region nobody has configured yet (the
		// directory sync stores ""), and "region 16 is configured as :"
		// would read like a truncated sentence rather than the fact it is.
		zone := fmt.Sprintf("region %d is configured as %s", region.ID, region.Timezone)
		if region.Timezone == "" {
			zone = fmt.Sprintf("region %d has no configured timezone", region.ID)
		}
		return time.Time{}, fmt.Errorf(
			"%q must be RFC 3339 with an explicit offset (e.g. 2026-08-15T14:00:00-07:00); "+
				"%s: %w", s, zone, err)
	}
	return t.UTC(), nil
}
