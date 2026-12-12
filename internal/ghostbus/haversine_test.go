package ghostbus

import (
	"math"
	"testing"
)

func TestHaversineMeters(t *testing.T) {
	// Pike Place Market to Space Needle: ~1,300 m. The tolerance is loose
	// because the test pins "sane great-circle math", not a specific
	// earth-radius constant.
	got, ok := HaversineMeters(47.6097, -122.3422, 47.6205, -122.3493)
	if !ok || got < 1200 || got > 1450 {
		t.Errorf("Seattle distance = (%f, %v), want ~1300, true", got, ok)
	}
	if d, zeroOK := HaversineMeters(47.6, -122.3, 47.6, -122.3); !zeroOK || d != 0 {
		t.Errorf("zero distance = (%f, %v), want 0, true", d, zeroOK)
	}
	// Antipodal-ish sanity: half the earth's circumference, ~20,000 km.
	far, farOK := HaversineMeters(0, 0, 0, 180)
	if !farOK || math.Abs(far-20015000) > 100000 {
		t.Errorf("antipodal distance = (%f, %v), want ~20015000, true", far, farOK)
	}
}

// TestHaversineMetersAntipodalNoNaN pins the clamp of the haversine
// central-angle-squared `a` to [0,1] before math.Asin(math.Sqrt(a)).
// `a` is mathematically <= 1, but IEEE-754 rounding can push it a hair
// above 1 for antipodal points, and math.Asin(>1) is NaN, which would be
// emitted verbatim. (0,0,0,180) happens to land exactly on 1; this
// antipodal pair rounds `a` to 1.0000000000000004 without the clamp.)
func TestHaversineMetersAntipodalNoNaN(t *testing.T) {
	// Antipode of (lat, lon) is (-lat, lon+180).
	got, ok := HaversineMeters(45.291145695562648, -49.360320746409997, -45.291145695562648, 130.639679253590002)
	if !ok || math.IsNaN(got) || math.IsInf(got, 0) {
		t.Fatalf("antipodal distance = (%v, %v), want finite value with ok=true", got, ok)
	}
	// Half the great circle: pi * earthRadiusM ~= 20,015,086.796 m.
	if math.Abs(got-math.Pi*earthRadiusM) > 1.0 {
		t.Errorf("antipodal distance = %f, want ~%f", got, math.Pi*earthRadiusM)
	}
}

func TestHaversineMetersRejectsInvalidAndAcceptsBoundaries(t *testing.T) {
	t.Parallel()
	invalid := []struct {
		name                   string
		lat1, lon1, lat2, lon2 float64
	}{
		{"NaN lat1", math.NaN(), 0, 0, 0},
		{"NaN lon2", 0, 0, 0, math.NaN()},
		{"+Inf lat1", math.Inf(1), 0, 0, 0},
		{"-Inf lon1", 0, math.Inf(-1), 0, 0},
		{"large overflow lat", 1e308, 0, 0, 0},
		{"lat above 90", 90.0001, 0, 0, 0},
		{"lat below -90", 0, 0, -90.0001, 0},
		{"lon above 180", 0, 180.0001, 0, 0},
		{"lon below -180", 0, 0, 0, -180.0001},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if d, ok := HaversineMeters(tc.lat1, tc.lon1, tc.lat2, tc.lon2); ok || d != 0 {
				t.Errorf("HaversineMeters = (%v, %v), want (0, false)", d, ok)
			}
		})
	}

	boundaries := []struct {
		name                   string
		lat1, lon1, lat2, lon2 float64
	}{
		{"poles", -90, 0, 90, 0},
		{"antimeridian same point", 0, -180, 0, 180},
		{"corner extremes", -90, -180, 90, 180},
	}
	for _, tc := range boundaries {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, ok := HaversineMeters(tc.lat1, tc.lon1, tc.lat2, tc.lon2)
			if !ok || math.IsNaN(d) || math.IsInf(d, 0) {
				t.Errorf("HaversineMeters boundary = (%v, %v), want finite ok=true", d, ok)
			}
		})
	}
}
