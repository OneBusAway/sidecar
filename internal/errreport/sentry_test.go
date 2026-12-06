package errreport

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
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
