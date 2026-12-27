package obaapi

import (
	"context"
	"errors"
	"log/slog"
	"testing"
)

func TestArrivalAndDepartureUsesTheRequestedTrip(t *testing.T) {
	t.Parallel()

	const wantTrip = "1_current"
	for _, tt := range []struct {
		name   string
		tripID string
	}{
		{name: "vehicle is still on its previous trip", tripID: wantTrip},
		{name: "entry describes a different trip", tripID: "1_other"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			entry := map[string]any{
				"tripId":                 tt.tripID,
				"scheduledDepartureTime": int64(1700000000000),
				"predictedDepartureTime": int64(1700000060000),
				"predicted":              true,
				"tripStatus":             map[string]any{"activeTripId": "1_previous"},
			}
			srv := newArrivalServer(t, 0, entry, nil)
			client := New("", srv.Client(), slog.New(slog.DiscardHandler))
			got, err := client.ArrivalAndDeparture(context.Background(), testRegion(srv.URL, sentinelKey), DepartureQuery{
				StopID: "1_stop", TripID: wantTrip, ServiceDate: 1699999999000,
			})
			if tt.tripID == wantTrip {
				if err != nil || got.PredictedDepartureTime != 1700000060000 {
					t.Errorf("matching trip returned departure %+v, error %v", got, err)
				}
				return
			}
			if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrRejected) {
				t.Errorf("mismatched trip returned departure %+v, error %v, want a retryable upstream error", got, err)
			}
		})
	}
}
