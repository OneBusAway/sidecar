package ghostbus

import (
	"math"
	"testing"
)

func TestHaversineMeters(t *testing.T) {
	// Pike Place Market to Space Needle: ~1,300 m. The tolerance is loose
	// because the test pins "sane great-circle math", not a specific
	// earth-radius constant.
	got := HaversineMeters(47.6097, -122.3422, 47.6205, -122.3493)
	if got < 1200 || got > 1450 {
		t.Errorf("Seattle distance = %f, want ~1300", got)
	}
	if d := HaversineMeters(47.6, -122.3, 47.6, -122.3); d != 0 {
		t.Errorf("zero distance = %f, want 0", d)
	}
	// Antipodal-ish sanity: half the earth's circumference, ~20,000 km.
	far := HaversineMeters(0, 0, 0, 180)
	if math.Abs(far-20015000) > 100000 {
		t.Errorf("antipodal distance = %f, want ~20015000", far)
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
	got := HaversineMeters(45.291145695562648, -49.360320746409997, -45.291145695562648, 130.639679253590002)
	if math.IsNaN(got) || math.IsInf(got, 0) {
		t.Fatalf("antipodal distance = %v, want a finite value", got)
	}
	// Half the great circle: pi * earthRadiusM ~= 20,015,086.796 m.
	if math.Abs(got-math.Pi*earthRadiusM) > 1.0 {
		t.Errorf("antipodal distance = %f, want ~%f", got, math.Pi*earthRadiusM)
	}
}
