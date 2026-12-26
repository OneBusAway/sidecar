package httpapi_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/httpapi"
	"github.com/OneBusAway/sidecar/internal/ratelimit"
	"github.com/OneBusAway/sidecar/internal/store/sqlitetest"
)

func TestCreateAlarm_PerDeviceCapConcurrent(t *testing.T) {
	t.Parallel()

	const concurrentRequests = 16

	store := sqlitetest.Open(t)
	putRegionWithBaseURL(t, store.Regions(), 1, "https://sidecar.example.org")

	newHandler := func() http.Handler {
		return httpapi.NewRouter(httpapi.Deps{
			Alarms:       store.Alarms(),
			PushRegs:     store.PushRegs(),
			Regions:      store.Regions(),
			OBA:          &fakeAlarmsOBA{},
			AlarmLimiter: ratelimit.New(1000, time.Minute),
			Now:          func() time.Time { return base },
			Logger:       slog.New(slog.DiscardHandler),
		})
	}

	seedHandler := newHandler()

	// Seed the device with 49 alarms, leaving exactly one available slot.
	for i := range httpapi.MaxAlarmsPerDevice - 1 {
		body := alarmForm(map[string]string{
			"trip_id": fmt.Sprintf("1_seed_%d", i),
		})

		rec := alarmRequest(
			t, seedHandler, http.MethodPost,
			"/api/v2/regions/1/alarms", formCT, body,
		)

		if rec.Code != http.StatusCreated {
			t.Fatalf(
				"seed alarm %d: status = %d, want 201; body = %s",
				i, rec.Code, rec.Body.String(),
			)
		}
	}

	concurrentHandler := newHandler()

	// Release all requests together to increase contention around the
	// per-device limit check and alarm insertion.
	start := make(chan struct{})
	statuses := make(chan int, concurrentRequests)

	var wg sync.WaitGroup
	for i := range concurrentRequests {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()
			<-start

			body := alarmForm(map[string]string{
				"trip_id": fmt.Sprintf("1_concurrent_%d", i),
			})

			rec := alarmRequest(
				t, concurrentHandler, http.MethodPost,
				"/api/v2/regions/1/alarms", formCT, body,
			)

			statuses <- rec.Code
		}(i)
	}

	close(start)
	wg.Wait()
	close(statuses)

	var created, rejected int

	for status := range statuses {
		switch status {
		case http.StatusCreated:
			created++
		case http.StatusTooManyRequests:
			rejected++
		default:
			t.Errorf("unexpected concurrent request status: %d", status)
		}
	}

	if created != 1 || rejected != concurrentRequests-1 {
		t.Fatalf(
			"created = %d, rejected = %d; want created = 1, rejected = %d",
			created, rejected, concurrentRequests-1,
		)
	}

	all, err := store.Alarms().List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if got, want := len(all), httpapi.MaxAlarmsPerDevice; got != want {
		t.Fatalf("alarms stored = %d, want %d", got, want)
	}
}
