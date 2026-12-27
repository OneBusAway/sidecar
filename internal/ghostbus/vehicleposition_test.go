package ghostbus

import (
	"encoding/json"
	"testing"
)

// TestVehiclePositionEmptyLastKnownLocationFallsBackToPosition pins that a
// non-nil lastKnownLocation with no usable coordinate -- "{}", a null or
// missing lat/lon -- does NOT shadow status.position. The fallback
// previously triggered only when lastKnownLocation itself was absent
// (nil), so "lastKnownLocation":{} blocked it. A usable coordinate needs
// both lat and lon; an explicit lat:0,lon:0 is kept (absent != zero).
func TestVehiclePositionEmptyLastKnownLocationFallsBackToPosition(t *testing.T) {
	const pos = `"position":{"lat":47.61,"lon":-122.34}`
	cases := []struct {
		name string
		json string
		lat  *float64
		lon  *float64
	}{
		{"lastKnownLocation empty object", `{"status":{"lastKnownLocation":{},` + pos + `}}`, f(47.61), f(-122.34)},
		{"lastKnownLocation missing lat", `{"status":{"lastKnownLocation":{"lon":-1},` + pos + `}}`, f(47.61), f(-122.34)},
		{"lastKnownLocation missing lon", `{"status":{"lastKnownLocation":{"lat":1},` + pos + `}}`, f(47.61), f(-122.34)},
		{"lastKnownLocation null coords", `{"status":{"lastKnownLocation":{"lat":null,"lon":null},` + pos + `}}`, f(47.61), f(-122.34)},
		{"lastKnownLocation absent", `{"status":{` + pos + `}}`, f(47.61), f(-122.34)},
		{"lastKnownLocation wins when complete", `{"status":{"lastKnownLocation":{"lat":1,"lon":2},` + pos + `}}`, f(1), f(2)},
		{"partial lastKnownLocation, no valid position", `{"status":{"lastKnownLocation":{}}}`, nil, nil},
		{"partial lastKnownLocation, partial position", `{"status":{"lastKnownLocation":{},"position":{"lat":1}}}`, nil, nil},
		{"explicit zero is kept", `{"status":{"lastKnownLocation":{"lat":0,"lon":0}}}`, f(0), f(0)},
		{"neither", `{"status":{}}`, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var snap exportSnapshot
			if err := json.Unmarshal([]byte(tc.json), &snap); err != nil {
				t.Fatal(err)
			}
			lat, lon := vehiclePosition(snap)
			if !sameF(lat, tc.lat) || !sameF(lon, tc.lon) {
				t.Errorf("vehiclePosition = (%v, %v), want (%v, %v)", deref(lat), deref(lon), deref(tc.lat), deref(tc.lon))
			}
		})
	}
}

func f(v float64) *float64 { return &v }

func sameF(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}
