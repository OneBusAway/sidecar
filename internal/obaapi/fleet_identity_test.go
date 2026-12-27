package obaapi

import (
	"context"
	"log/slog"
	"slices"
	"testing"
)

func TestFleetDeduplicatesWithinAnAgency(t *testing.T) {
	t.Parallel()

	srv := newOBAServer(t,
		[]struct{ ID, Name string }{{"1", "Metro"}, {"2", "County"}, {"1", "Metro"}},
		map[string][]string{"1": {"4361", "4361", "4362"}, "2": {"4361"}},
	)
	client := New("", srv.Client(), slog.New(slog.DiscardHandler))
	got, err := client.Fleet(context.Background(), testRegion(srv.URL, sentinelKey))
	if err != nil {
		t.Fatalf("Fleet: %v", err)
	}
	want := []Vehicle{
		{AgencyID: "1", AgencyName: "Metro", VehicleID: "4361"},
		{AgencyID: "1", AgencyName: "Metro", VehicleID: "4362"},
		{AgencyID: "2", AgencyName: "County", VehicleID: "4361"},
	}
	if calls := srv.vehicleCalls.Load(); calls != 2 {
		t.Errorf("vehicle requests = %d, want one per agency", calls)
	}
	if !slices.Equal(got, want) {
		t.Errorf("fleet = %+v, want %+v", got, want)
	}
}
