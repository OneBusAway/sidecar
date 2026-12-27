package regions_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/OneBusAway/sidecar/internal/regions"
)

func TestFetchRevalidatesTheLastValidDirectory(t *testing.T) {
	t.Parallel()

	const first = `{"data":{"list":[{"id":1,"regionName":"First","obaBaseUrl":"https://example.org/"}]}}`
	const second = `{"data":{"list":[{"id":1,"regionName":"Second","obaBaseUrl":"https://example.org/"}]}}`
	steps := []struct {
		wantHeader string
		status     int
		etag       string
		body       string
		wantName   string
	}{
		{status: http.StatusOK, etag: `"first"`, body: first, wantName: "First"},
		{wantHeader: `"first"`, status: http.StatusNotModified, wantName: "First"},
		{wantHeader: `"first"`, status: http.StatusOK, etag: `"invalid"`, body: `invalid JSON`},
		{wantHeader: `"first"`, status: http.StatusNotModified, wantName: "First"},
		{wantHeader: `"first"`, status: http.StatusOK, etag: `"second"`, body: second, wantName: "Second"},
		{wantHeader: `"second"`, status: http.StatusNotModified, wantName: "Second"},
		{wantHeader: `"second"`, status: http.StatusOK, body: first, wantName: "First"},
		{status: http.StatusNotModified},
	}
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(requests.Add(1)) - 1
		if i >= len(steps) {
			t.Errorf("unexpected request %d", i)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		step := steps[i]
		if got := r.Header.Get("If-None-Match"); got != step.wantHeader {
			t.Errorf("request %d If-None-Match = %q, want %q", i, got, step.wantHeader)
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		if step.etag != "" {
			w.Header().Set("ETag", step.etag)
		}
		w.WriteHeader(step.status)
		if step.body != "" {
			_, _ = w.Write([]byte(step.body))
		}
	}))
	t.Cleanup(srv.Close)

	client := regions.NewClient(srv.URL, testOptions())
	for i, step := range steps {
		got, err := client.Fetch(context.Background())
		if step.wantName == "" {
			if err == nil {
				t.Errorf("fetch %d succeeded, want an error", i)
			}
			continue
		}
		if err != nil || len(got) != 1 || got[0].Name != step.wantName {
			t.Errorf("fetch %d = %v, %v, want one region called %q", i, got, err, step.wantName)
			continue
		}
		got[0].Name = "caller mutation"
	}
}
