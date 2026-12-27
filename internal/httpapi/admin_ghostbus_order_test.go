package httpapi

import (
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestAdminGhostBusPagesNewestByCreationTime(t *testing.T) {
	t.Parallel()

	f := newFullAdminFixture(t)
	const path = "/api/admin/v1/regions/1/ghost_bus_reports"
	firstAtTie := f.seedReport(t, regionPuget, "first-at-time", testNow)
	lastAtTie := f.seedReport(t, regionPuget, "last-at-time", testNow)
	backfill := f.seedReport(t, regionPuget, "backfill", testNow.Add(-time.Hour))
	f.seedReport(t, regionPuget, "outside-window", testNow.Add(-24*time.Hour))
	f.seedReport(t, regionTampa, "different-region", testNow.Add(time.Minute))
	f.seedReport(t, regionPuget, "later-than-window", testNow.Add(time.Minute))
	query := url.Values{
		"order":  {"desc"},
		"limit":  {"1"},
		"since":  {testNow.Add(-2 * time.Hour).UTC().Format(time.RFC3339)},
		"before": {testNow.Add(time.Minute).UTC().Format(time.RFC3339)},
	}
	want := []string{lastAtTie.PublicID, firstAtTie.PublicID, backfill.PublicID}
	for i, id := range want {
		rec := f.do(http.MethodGet, path+"?"+query.Encode(), "")
		rows := array(t, rec, http.StatusOK)
		if len(rows) != 1 || rows[0]["public_identifier"] != id {
			t.Fatalf("page %d = %v, want %q", i, rows, id)
		}
		cursor := rec.Header().Get(nextCursorHeader)
		if (cursor == "") != (i == len(want)-1) {
			t.Fatalf("page %d supplied cursor %q", i, cursor)
		}
		query.Set("cursor", cursor)
	}

	for _, suffix := range []string{"?order=unknown", "?order=desc&cursor=23"} {
		if rec := f.do(http.MethodGet, path+suffix, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("GET %s: status %d, want %d", suffix, rec.Code, http.StatusBadRequest)
		}
	}
}
