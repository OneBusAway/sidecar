package liveactivities_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OneBusAway/sidecar/internal/deliveries"
	"github.com/OneBusAway/sidecar/internal/deliveries/deliveriestest"
	"github.com/OneBusAway/sidecar/internal/push"
)

func TestInlineTerminalLiveActivityRejectionRetiresOnlyTheSentRevision(t *testing.T) {
	t.Parallel()
	// A masked token is sufficient here because each Live Activity push
	// targets exactly one device.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"success":"ok","counts":2,"logs":[{"type":"failed-push","token":"**********","error":"APNs BadDeviceToken for push-1_570"}]}`)
	}))
	t.Cleanup(server.Close)
	for _, rotated := range []bool{false, true} {
		t.Run(fmt.Sprintf("rotated=%t", rotated), func(t *testing.T) {
			h := newHarness(t, nil, activity(1, "1_570"))
			h.repo.reregisterAfterList = rotated
			h.u.Sender = push.NewGorush(server.URL, "org.onebusaway.iphone", server.Client())
			mem := &deliveriestest.Memory{}
			h.u.Deliveries = mem.Recorder(t)
			h.cycle()
			if row, ok := h.repo.get(1); ok != rotated || row.LastPushedAt != nil {
				t.Errorf("terminally rejected activity = %+v, exists=%t, want exists=%t", row, ok, rotated)
			}
			if rows := mem.Rows(); len(rows) != 1 || rows[0].Status != deliveries.StatusFailed ||
				rows[0].Kind != deliveries.KindLiveActivityUpdate ||
				rows[0].ErrorMessage != "push: Live Activity token rejected by APNs" {
				t.Errorf("deliveries = %+v, want one failed update with no end push", rows)
			}
		})
	}
}

func TestInlineNonterminalLiveActivityLogDoesNotRejectTheToken(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Gorush can keep this retryable APNs log after a retry succeeds.
		_, _ = io.WriteString(w, `{"success":"ok","counts":2,"logs":[{"type":"failed-push","token":"push-1_570","error":"ServiceUnavailable"}]}`)
	}))
	t.Cleanup(server.Close)
	h := newHarness(t, nil, activity(1, "1_570"))
	h.u.Sender = push.NewGorush(server.URL, "org.onebusaway.iphone", server.Client())
	h.cycle()
	if row, ok := h.repo.get(1); !ok || row.LastPushedAt == nil {
		t.Errorf("retryable APNs log prevented the accepted update: %+v, exists=%t", row, ok)
	}
}
