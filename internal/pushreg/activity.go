package pushreg

// ActivityCount is the number of registrations in an inactivity band, with
// the test-device subset counted separately.
type ActivityCount struct {
	Total int64 `json:"total"`
	Test  int64 `json:"test"`
}

// ActivityBand indexes the last-seen groups returned by Activity.
type ActivityBand int

const (
	// ActivityLastWeek includes registrations last seen within seven days.
	ActivityLastWeek ActivityBand = iota
	// ActivityLastMonth includes ages over seven through thirty days.
	ActivityLastMonth
	// ActivityLastQuarter includes ages over thirty through ninety days.
	ActivityLastQuarter
	// ActivityOlder includes ages over ninety days.
	ActivityOlder
	activityBandCount
)

// Activity contains age-band and regular audience counts from one snapshot.
type Activity struct {
	Audience AudienceCounts
	Bands    [activityBandCount]ActivityCount
}
