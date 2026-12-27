package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/regions"
)

func TestRegionCheckUpstreamUsesStoredKeyAndChecksDefaultAgency(t *testing.T) {
	t.Parallel()
	const key = "stored-test-key"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/where/agencies-with-coverage.json" {
			t.Errorf("upstream path = %q", r.URL.Path)
		}
		if r.URL.Query().Get("key") != key {
			t.Error("upstream did not receive the region's own API key")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":200,"data":{"list":[{"agencyId":"Metro"}]}}`)
	}))
	t.Cleanup(upstream.Close)

	path, store := newDB(t)
	ctx := context.Background()
	now := time.Unix(1800000000, 0)
	region := regions.Region{ID: 0, Name: "Test", OBABaseURL: upstream.URL, Active: true}
	if err := store.Regions().UpsertFromDirectory(ctx, []regions.Region{region}, now); err != nil {
		t.Fatal(err)
	}
	if err := store.Regions().SetLocalFields(ctx, region.ID, regions.LocalFields{
		DefaultAgencyID: "Metro",
		OBAAPIKey:       key,
	}, now); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err := cli(t, path, "region", "check-upstream", "--id", "0")
	if err != nil {
		t.Fatalf("check upstream: %v", err)
	}
	if want := "region_id=0 agency_count=1"; !strings.Contains(stdout, want) {
		t.Errorf("stdout = %q, want %q", stdout, want)
	}
	if strings.Contains(stdout+stderr, key) {
		t.Error("output exposed the API key")
	}

	_, _, err = cli(t, path, "region", "check-upstream", "--id", "0", "--expect-agency", "Missing")
	if err == nil || !strings.Contains(err.Error(), `upstream did not report agency "Missing"`) {
		t.Errorf("wrong agency: %v", err)
	}
}

func TestRegionCheckUpstreamReportsFailureWithoutExposingDefaultKey(t *testing.T) {
	const key = "process-test-key"
	t.Setenv("SIDECAR_OBA_API_KEY", key)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("key") != key {
			t.Error("upstream did not receive the default API key")
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(upstream.Close)

	path, store := newDB(t)
	region := regions.Region{ID: 4, Name: "Test", OBABaseURL: upstream.URL, Active: true}
	if err := store.Regions().UpsertFromDirectory(context.Background(),
		[]regions.Region{region}, time.Unix(1800000000, 0)); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := cli(t, path, "region", "check-upstream", "--id", "4")
	if err == nil || !strings.Contains(err.Error(), "upstream returned status 401") {
		t.Fatalf("check upstream: %v, want the upstream 401", err)
	}
	if strings.Contains(stdout+stderr+err.Error(), key) {
		t.Error("failure output exposed the API key")
	}
}
