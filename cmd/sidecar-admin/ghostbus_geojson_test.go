package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/ghostbus"
)

func TestGhostBusGeoJSONExportUsesStopCoordinates(t *testing.T) {
	t.Parallel()
	path, store := newDB(t)
	seedGhostBusRegion(t, store.Regions(), 1, "America/Los_Angeles")
	now := time.Date(2026, 8, 10, 9, 0, 0, 0, time.UTC)
	repo := store.GhostBus()
	riderLat, riderLon := 47.6, -122.98
	for _, name := range []string{"located", "unlocated"} {
		report, err := repo.Create(t.Context(), ghostbus.NewReport{
			RegionID: 1, PublicID: name, UserIdentifier: "rider-" + name,
			TripIdentifier: "trip", ServiceDate: now.UnixMilli(), RouteIdentifier: "route", StopIdentifier: "stop",
			WaitDurationMinutes: 7, UserLatitude: &riderLat, UserLongitude: &riderLon,
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		if name == "located" {
			const snapshot = `{"display":{"stop_lat":0,"stop_lon":-122.32,"stop_name":"Pine Street"}}`
			if err := repo.MarkSnapshotCaptured(t.Context(), report.ID, snapshot, now); err != nil {
				t.Fatal(err)
			}
		}
	}

	stdout, _, err := cli(t, path, "ghostbus", "export", "--region", "1", "--format", "geojson")
	if err != nil {
		t.Fatalf("GeoJSON export: %v", err)
	}
	var doc struct {
		Type     string
		Features []struct {
			ID       string
			Type     string
			Geometry *struct {
				Type        string
				Coordinates [2]float64
			}
			Properties map[string]any
		}
	}
	if err = json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("decode GeoJSON: %v", err)
	}
	if doc.Type != "FeatureCollection" || len(doc.Features) != 2 {
		t.Fatalf("GeoJSON collection = %+v", doc)
	}
	located, unlocated := doc.Features[0], doc.Features[1]
	if located.ID != "located" || located.Type != "Feature" || located.Geometry == nil ||
		located.Geometry.Type != "Point" || located.Geometry.Coordinates != [2]float64{-122.32, 0} {
		t.Errorf("located report = %+v, want stop longitude then latitude", located)
	}
	if located.Properties["stop_name"] != "Pine Street" || located.Properties["trip_report_count"] != float64(2) {
		t.Errorf("located properties = %+v", located.Properties)
	}
	if unlocated.ID != "unlocated" || unlocated.Geometry != nil {
		t.Errorf("unlocated report = %+v, want no geometry", unlocated)
	}
	if _, ok := located.Properties["user_identifier"]; ok {
		t.Error("report properties include the rider identifier")
	}
}
