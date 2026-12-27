package storetest

import (
	"cmp"
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/pushreg"
)

// testPushRegActivityBandEdges pins Activity's age bands at their edges: a
// row last seen exactly 7, 30 or 90 days before now stays in the newer band,
// and one second earlier falls into the next. Each band's Test count is
// the test-device subset of that band alone, and Audience splits the same
// rows by platform the way CountAudiences does.
func testPushRegActivityBandEdges(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionsRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionsRepo, 1)
	putStoretestRegion(t, regionsRepo, 2)
	const day = 24 * time.Hour
	now := base.Add(200 * day)
	seed := []struct {
		token string
		os    string
		test  bool
		age   time.Duration
	}{
		{"week-now", pushreg.OSIOS, false, 0},
		{"week-edge", pushreg.OSAndroid, true, 7 * day},
		{"month-first", pushreg.OSIOS, true, 7*day + time.Second},
		{"month-edge", pushreg.OSAndroid, true, 30 * day},
		{"quarter-first", pushreg.OSIOS, false, 30*day + time.Second},
		{"quarter-edge", pushreg.OSIOS, false, 90 * day},
		{"older-first", pushreg.OSAndroid, true, 90*day + time.Second},
		{"older-old", pushreg.OSIOS, false, 180 * day},
	}
	for _, s := range seed {
		up := pushreg.Upsert{RegionID: 1, Token: s.token, OperatingSystem: s.os, TestDevice: ptr(s.test)}
		if s.test {
			up.Description = ptr("QA " + s.token)
		}
		if err := repo.Upsert(ctx, up, now.Add(-s.age)); err != nil {
			t.Fatalf("Upsert(%s): %v", s.token, err)
		}
	}
	// Another region's fresh test device must not leak into region 1.
	if err := repo.Upsert(ctx, pushreg.Upsert{RegionID: 2, Token: "foreign", OperatingSystem: pushreg.OSIOS,
		TestDevice: ptr(true), Description: ptr("QA foreign")}, now); err != nil {
		t.Fatalf("Upsert(foreign): %v", err)
	}

	got, err := repo.Activity(ctx, 1, now)
	if err != nil {
		t.Fatalf("Activity(1): %v", err)
	}
	wantBands := map[pushreg.ActivityBand]pushreg.ActivityCount{
		pushreg.ActivityLastWeek:    {Total: 2, Test: 1},
		pushreg.ActivityLastMonth:   {Total: 2, Test: 2},
		pushreg.ActivityLastQuarter: {Total: 2, Test: 0},
		pushreg.ActivityOlder:       {Total: 2, Test: 1},
	}
	for band, want := range wantBands {
		if got.Bands[band] != want {
			t.Errorf("Activity(1).Bands[%d] = %+v, want %+v", band, got.Bands[band], want)
		}
	}
	wantAudience := pushreg.AudienceCounts{
		All:  pushreg.AudienceCount{Total: 8, IOS: 5, Android: 3},
		Test: pushreg.AudienceCount{Total: 4, IOS: 1, Android: 3},
	}
	if got.Audience != wantAudience {
		t.Errorf("Activity(1).Audience = %+v, want %+v", got.Audience, wantAudience)
	}
	if counts, countErr := repo.CountAudiences(ctx, 1); countErr != nil || counts != got.Audience {
		t.Errorf("CountAudiences(1) = (%+v, %v), want Activity's audience %+v", counts, countErr, got.Audience)
	}

	empty, err := repo.Activity(ctx, 3, now)
	if err != nil || empty != (pushreg.Activity{}) {
		t.Errorf("Activity(3) = (%+v, %v), want zero", empty, err)
	}
}

// testPushRegCountAudienceLocaleGroups pins CountAudienceLocaleGroups: one
// region's registrations grouped by the locale as stored (not normalized,
// so "es-MX" and "es" stay apart, and no locale is ""), platform and
// test-device flag. Group order is unspecified.
func testPushRegCountAudienceLocaleGroups(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionsRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionsRepo, 1)
	putStoretestRegion(t, regionsRepo, 2)
	seed := []pushreg.Upsert{
		{RegionID: 1, Token: "mx-ios-test-1", OperatingSystem: pushreg.OSIOS, Locale: ptr("es-MX"), TestDevice: ptr(true), Description: ptr("QA 1")},
		{RegionID: 1, Token: "mx-ios-test-2", OperatingSystem: pushreg.OSIOS, Locale: ptr("es-MX"), TestDevice: ptr(true), Description: ptr("QA 2")},
		{RegionID: 1, Token: "mx-ios", OperatingSystem: pushreg.OSIOS, Locale: ptr("es-MX")},
		{RegionID: 1, Token: "mx-android", OperatingSystem: pushreg.OSAndroid, Locale: ptr("es-MX")},
		{RegionID: 1, Token: "es-ios", OperatingSystem: pushreg.OSIOS, Locale: ptr("es")},
		{RegionID: 1, Token: "none-android", OperatingSystem: pushreg.OSAndroid},
		{RegionID: 2, Token: "foreign", OperatingSystem: pushreg.OSIOS, Locale: ptr("es-MX")},
	}
	for _, up := range seed {
		if err := repo.Upsert(ctx, up, base); err != nil {
			t.Fatalf("Upsert(%s): %v", up.Token, err)
		}
	}

	got, err := repo.CountAudienceLocaleGroups(ctx, 1)
	if err != nil {
		t.Fatalf("CountAudienceLocaleGroups(1): %v", err)
	}
	want := []pushreg.AudienceLocaleGroup{
		{Locale: "", Platform: pushreg.OSAndroid, TestDevice: false, Count: 1},
		{Locale: "es", Platform: pushreg.OSIOS, TestDevice: false, Count: 1},
		{Locale: "es-MX", Platform: pushreg.OSAndroid, TestDevice: false, Count: 1},
		{Locale: "es-MX", Platform: pushreg.OSIOS, TestDevice: false, Count: 1},
		{Locale: "es-MX", Platform: pushreg.OSIOS, TestDevice: true, Count: 2},
	}
	sortLocaleGroups(got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("CountAudienceLocaleGroups(1) = %+v, want %+v", got, want)
	}

	empty, err := repo.CountAudienceLocaleGroups(ctx, 3)
	if err != nil || len(empty) != 0 {
		t.Errorf("CountAudienceLocaleGroups(3) = (%+v, %v), want none", empty, err)
	}
}

// sortLocaleGroups orders groups by locale, platform, then test-device flag
// (false first), so a comparison does not depend on the engine's order.
func sortLocaleGroups(groups []pushreg.AudienceLocaleGroup) {
	slices.SortFunc(groups, func(a, b pushreg.AudienceLocaleGroup) int {
		if c := cmp.Compare(a.Locale, b.Locale); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Platform, b.Platform); c != 0 {
			return c
		}
		switch {
		case a.TestDevice == b.TestDevice:
			return 0
		case b.TestDevice:
			return -1
		default:
			return 1
		}
	})
}
