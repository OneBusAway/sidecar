package alarms

import (
	"context"
	"sync"

	"github.com/OneBusAway/sidecar/internal/obaapi"
	"github.com/OneBusAway/sidecar/internal/regions"
)

type departureKey struct {
	regionID        int64
	stopID          string
	tripID          string
	serviceDate     int64
	vehicleID       string
	stopSequence    int64
	hasStopSequence bool
}

// sweepDepartures shares one lookup for the same visit among all riders
// in this sweep. Keep results only until the next scheduler check.
type sweepDepartures struct {
	source DepartureSource
	mu     sync.Mutex
	lookup map[departureKey]func() (obaapi.Departure, error)
}

func (s *sweepDepartures) ArrivalAndDeparture(ctx context.Context, region regions.Region, q obaapi.DepartureQuery) (obaapi.Departure, error) {
	key := departureKey{
		regionID: region.ID, stopID: q.StopID, tripID: q.TripID,
		serviceDate: q.ServiceDate, vehicleID: q.VehicleID,
	}
	if q.StopSequence != nil {
		key.stopSequence = *q.StopSequence
		key.hasStopSequence = true
	}
	s.mu.Lock()
	fetch, ok := s.lookup[key]
	if !ok {
		fetch = sync.OnceValues(func() (obaapi.Departure, error) {
			return s.source.ArrivalAndDeparture(ctx, region, q)
		})
		s.lookup[key] = fetch
	}
	s.mu.Unlock()
	return fetch()
}
