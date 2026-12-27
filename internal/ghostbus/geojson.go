package ghostbus

import (
	"encoding/json"
	"io"
	"time"
)

type reportFeature struct {
	Type       string           `json:"type"`
	ID         string           `json:"id"`
	Geometry   *reportPoint     `json:"geometry"`
	Properties reportProperties `json:"properties"`
}

type reportPoint struct {
	Type        string     `json:"type"`
	Coordinates [2]float64 `json:"coordinates"`
}

type reportProperties struct {
	ReportedAt      time.Time `json:"reported_at"`
	ServiceDate     int64     `json:"service_date"`
	TripID          string    `json:"trip_id"`
	TripReportCount int       `json:"trip_report_count"`
	RouteID         string    `json:"route_id"`
	RouteShortName  string    `json:"route_short_name,omitempty"`
	StopID          string    `json:"stop_id"`
	StopName        string    `json:"stop_name,omitempty"`
	SnapshotStatus  string    `json:"snapshot_status"`
}

// StreamReportsGeoJSON writes a feature collection over consecutive export
// pages. Each feature uses the captured stop location if it is valid.
func StreamReportsGeoJSON(w io.Writer, tripCounts map[TripKey]int, pages func(yield func([]Report) error) error) error {
	if _, err := io.WriteString(w, `{"type":"FeatureCollection","features":[`); err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	first := true
	if err := pages(func(page []Report) error {
		for _, report := range page {
			if !first {
				if _, err := io.WriteString(w, ","); err != nil {
					return err
				}
			}
			first = false
			if err := enc.Encode(geoJSONFeature(report, tripCounts)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	_, err := io.WriteString(w, "]}\n")
	return err
}

func geoJSONFeature(report Report, tripCounts map[TripKey]int) reportFeature {
	snapshot := readExportSnapshot(report.SnapshotJSON)
	key := TripKey{TripIdentifier: report.TripIdentifier, ServiceDate: report.ServiceDate}
	feature := reportFeature{
		Type: "Feature",
		ID:   report.PublicID,
		Properties: reportProperties{
			ReportedAt: report.CreatedAt.UTC(), ServiceDate: report.ServiceDate,
			TripID: report.TripIdentifier, TripReportCount: tripCounts[key],
			RouteID: report.RouteIdentifier, RouteShortName: snapshot.Display.RouteShortName,
			StopID: report.StopIdentifier, StopName: snapshot.Display.StopName,
			SnapshotStatus: report.SnapshotStatus,
		},
	}
	lat, lon := snapshot.Display.StopLat, snapshot.Display.StopLon
	if lat != nil && lon != nil && validWGS84(*lat, *lon) {
		feature.Geometry = &reportPoint{Type: "Point", Coordinates: [2]float64{*lon, *lat}}
	}
	return feature
}
