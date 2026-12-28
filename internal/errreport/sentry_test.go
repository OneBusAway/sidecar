package errreport

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/getsentry/sentry-go"
)

// An error attribute must reach Sentry's "log" context as its message. Left
// as an error value it JSON-encodes to {}, which is what production events
// carried.
func TestContextAttrsEncodesErrorsAsTheirMessage(t *testing.T) {
	wrapped := fmt.Errorf("vehicles: fleet for region 11: %w", errors.New("connection refused"))
	attrs := map[string]any{"err": wrapped, "region_id": int64(11)}

	got, err := json.Marshal(contextAttrs(attrs))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const want = `{"err":"vehicles: fleet for region 11: connection refused","region_id":11}`
	if string(got) != want {
		t.Errorf("context JSON = %s, want %s", got, want)
	}
	if _, ok := attrs["err"].(error); !ok {
		t.Errorf("contextAttrs modified its argument: err is now %T", attrs["err"])
	}
}

func TestNewSentryDisablesAutomaticDataCollection(t *testing.T) {
	t.Parallel()

	s, err := NewSentry("https://public@example.invalid/1", "test", "v0.0.0-test", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewSentry: %v", err)
	}
	dc := s.hub.Client().GetDataCollection()
	if !dc.UserInfo.IsSet || dc.UserInfo.Value {
		t.Errorf("UserInfo = %+v, want explicitly false", dc.UserInfo)
	}
	if dc.CollectCookies() {
		t.Error("CollectCookies() = true, want false")
	}
	if dc.CollectQueryParams() {
		t.Error("CollectQueryParams() = true, want false")
	}
	for _, bt := range []sentry.BodyType{
		sentry.BodyIncomingRequest,
		sentry.BodyOutgoingRequest,
		sentry.BodyIncomingResponse,
	} {
		if dc.CollectHTTPBody(bt) {
			t.Errorf("CollectHTTPBody(%q) = true, want false", bt)
		}
	}
	if dc.HTTPHeaders == nil || dc.HTTPHeaders.Request == nil || dc.HTTPHeaders.Request.Mode != sentry.CollectionOff {
		t.Errorf("HTTPHeaders.Request = %+v, want CollectionOff", dc.HTTPHeaders)
	}
	if dc.HTTPHeaders == nil || dc.HTTPHeaders.Response == nil || dc.HTTPHeaders.Response.Mode != sentry.CollectionOff {
		t.Errorf("HTTPHeaders.Response = %+v, want CollectionOff", dc.HTTPHeaders)
	}
}
