package ghostbus

import "math"

// earthRadiusM matches OBACloud's Haversine helper so exported distances
// agree between the two implementations.
const earthRadiusM = 6371000.0

// HaversineMeters is the great-circle distance in meters between two WGS84
// points. It returns (0, false) if any coordinate is non-finite or outside
// WGS84 bounds (lat in [-90, 90], lon in [-180, 180]), or if arithmetic fails
// to stay finite. Callers must not pass defaulted zero coordinates (0,0 is a
// real place).
func HaversineMeters(lat1, lon1, lat2, lon2 float64) (float64, bool) {
	if !validWGS84(lat1, lon1) || !validWGS84(lat2, lon2) {
		return 0, false
	}
	toRad := func(d float64) float64 { return d * math.Pi / 180 }
	dLat := toRad(lat2 - lat1)
	dLon := toRad(lon2 - lon1)
	a := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(toRad(lat1))*math.Cos(toRad(lat2))*math.Sin(dLon/2)*math.Sin(dLon/2)
	if math.IsNaN(a) || math.IsInf(a, 0) {
		return 0, false
	}
	// a is mathematically in [0,1], but IEEE-754 rounding can push it just
	// outside (e.g. a hair above 1 for antipodal points); math.Asin then
	// returns NaN, which would be emitted verbatim. Clamp before Asin(Sqrt).
	a = max(0.0, min(1.0, a))
	d := 2 * earthRadiusM * math.Asin(math.Sqrt(a))
	if math.IsNaN(d) || math.IsInf(d, 0) {
		return 0, false
	}
	return d, true
}

func validWGS84(lat, lon float64) bool {
	return !math.IsNaN(lat) && !math.IsInf(lat, 0) && lat >= -90 && lat <= 90 &&
		!math.IsNaN(lon) && !math.IsInf(lon, 0) && lon >= -180 && lon <= 180
}
