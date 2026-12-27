package alarms_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/deliveries"
	"github.com/OneBusAway/sidecar/internal/deliveries/deliveriestest"
	"github.com/OneBusAway/sidecar/internal/push"
)

func TestAlarmRetriesAfterGatewayRefusesNotification(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		response := `{"success":"ok","counts":1,"logs":[]}`
		if calls.Add(1) == 1 {
			response = `{"success":"ok","counts":0,"logs":[]}`
		}
		_, _ = io.WriteString(w, response)
	}))
	t.Cleanup(gateway.Close)

	repo := newFakeAlarmRepo(testAlarm(1, 600))
	sender := push.NewGorush(gateway.URL, "org.onebusaway", gateway.Client())
	scheduler := newScheduler(repo, fireNow(), sender)
	now := base
	scheduler.Now = func() time.Time { return now }
	mem := &deliveriestest.Memory{}
	scheduler.Deliveries = mem.Recorder(t)

	scheduler.CheckAll(context.Background())
	if _, ok := repo.get(1); !ok {
		t.Fatal("the alarm was deleted even though the gateway accepted no targets")
	}
	rows := mem.Rows()
	if len(rows) != 1 || rows[0].Status != deliveries.StatusFailed || rows[0].ErrorMessage == "" {
		t.Fatalf("expected one failed delivery with a refusal reason, got %+v", rows)
	}

	now = now.Add(time.Minute)
	scheduler.CheckAll(context.Background())
	if _, ok := repo.get(1); ok {
		t.Error("the alarm remains after the gateway accepted the retry")
	}
	rows = mem.Rows()
	if len(rows) != 2 || rows[1].Status != deliveries.StatusSubmitted {
		t.Fatalf("expected the failed attempt and an accepted retry, got %+v", rows)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("gateway requests = %d, want 2", got)
	}
}
