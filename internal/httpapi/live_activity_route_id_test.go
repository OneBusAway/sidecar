package httpapi_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/liveactivities"
	"github.com/OneBusAway/sidecar/internal/obaapi"
	"github.com/OneBusAway/sidecar/internal/push"
	"github.com/OneBusAway/sidecar/internal/regions"
)

type routeIdentityArrivals []obaapi.StopArrival

func (a routeIdentityArrivals) ArrivalsAndDeparturesForStop(context.Context, regions.Region, obaapi.StopArrivalsQuery) ([]obaapi.StopArrival, error) {
	return a, nil
}

type acceptRouteIdentityPush struct{}

func (acceptRouteIdentityPush) SendLiveActivity(context.Context, push.LiveActivityPush) error {
	return nil
}

func TestLiveActivityMatchesTheRegisteredRouteID(t *testing.T) {
	t.Parallel()
	h, repo, regionRepo := newLiveActivitiesServer(t, nil)
	putRegionWithBaseURL(t, regionRepo, 1, "https://sidecar.example")
	const path = "/api/v2/regions/1/live_activities"
	register := func(route string) string {
		return createURL(t, alarmRequest(t, h, http.MethodPost, path, "application/x-www-form-urlencoded", laForm+route))
	}
	routeA, routeB := base.Add(time.Minute), base.Add(2*time.Minute)
	arrivals := routeIdentityArrivals{
		{RouteID: "1_100044", RouteShortName: "44", TripHeadsign: "Ballard", ScheduledDepartureTime: routeA.UnixMilli()},
		{RouteID: "2_200044", RouteShortName: "44", TripHeadsign: "Ballard", ScheduledDepartureTime: routeB.UnixMilli()},
	}
	updater := liveactivities.NewUpdater(repo, regionRepo, arrivals, acceptRouteIdentityPush{},
		func() time.Time { return base }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	check := func(want ...time.Time) {
		t.Helper()
		updater.CheckAll(t.Context())
		rows, err := repo.List(t.Context())
		if err != nil || len(rows) != 1 {
			t.Fatalf("read activity: rows=%d err=%v", len(rows), err)
		}
		got := rows[0].LastContentState.Arrivals
		if len(got) != len(want) {
			t.Fatalf("departures = %+v, want %d from %v", got, len(want), want)
		}
		for i, departure := range got {
			if departure.DepartureTime != want[i].Unix() {
				t.Errorf("departure %d time = %d, want %d", i, departure.DepartureTime, want[i].Unix())
			}
		}
	}

	url := register("&route_id=2_200044")
	check(routeB)
	if got := register(""); got != url {
		t.Errorf("legacy re-registration URL = %q, want %q", got, url)
	}
	check(routeA, routeB)

	arrivals[0].RouteShortName = "Harbor Service"
	if got := register("&route_id=1_100044"); got != url {
		t.Errorf("scoped re-registration URL = %q, want %q", got, url)
	}
	check(routeA)
}
