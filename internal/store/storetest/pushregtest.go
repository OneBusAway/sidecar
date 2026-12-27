package storetest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/pushreg"
	"github.com/OneBusAway/sidecar/internal/regions"
)

// ptr returns a pointer to v, for building pushreg.Upsert literals inline.
func ptr[T any](v T) *T { return &v }

// newPushRegStoreFunc is shorthand for the callback every push registration
// subtest receives: a fresh, migrated pair of repositories backed by the
// same underlying store.
type newPushRegStoreFunc func(*testing.T) (pushreg.Repository, regions.Repository)

// RunPushRegistrationRepository exercises a pushreg.Repository/
// regions.Repository pair against the behavioral contract both engines must
// satisfy. Each subtest gets a fresh store from newStore.
func RunPushRegistrationRepository(t *testing.T, newStore newPushRegStoreFunc) {
	t.Helper()

	t.Run("UpsertInsertsAndGetRoundTrips", func(t *testing.T) { testUpsertInsertsAndGetRoundTrips(t, newStore) })
	t.Run("UpsertRejectsInvalidInput", func(t *testing.T) { testUpsertRejectsInvalidInput(t, newStore) })
	t.Run("ReRegistrationRefreshesLastSeen", func(t *testing.T) { testReRegistrationRefreshesLastSeen(t, newStore) })
	t.Run("NilPointersKeepStoredValues", func(t *testing.T) { testNilPointersKeepStoredValues(t, newStore) })
	t.Run("ExplicitFalseDemotesAndClearsDescription", func(t *testing.T) { testExplicitFalseDemotesAndClearsDescription(t, newStore) })
	t.Run("OperatingSystemAndSandboxAlwaysOverwritten", func(t *testing.T) { testOperatingSystemAndSandboxAlwaysOverwritten(t, newStore) })
	t.Run("KeepStoredAPNSSandbox", func(t *testing.T) { testKeepStoredAPNSSandbox(t, newStore) })
	t.Run("LocaleOverwrittenOnlyWhenSet", func(t *testing.T) { testLocaleOverwrittenOnlyWhenSet(t, newStore) })
	t.Run("DescriptionOverwrittenOnlyWhenSet", func(t *testing.T) { testDescriptionOverwrittenOnlyWhenSet(t, newStore) })
	t.Run("DeleteReportsNotFound", func(t *testing.T) { testPushRegDeleteReportsNotFound(t, newStore) })
	t.Run("DeleteByTokenSpansRegions", func(t *testing.T) { testDeleteByTokenSpansRegions(t, newStore) })
	t.Run("PruneRemovesOnlyStale", func(t *testing.T) { testPruneRemovesOnlyStale(t, newStore) })
	t.Run("RegionScoping", func(t *testing.T) { testPushRegRegionScoping(t, newStore) })
	t.Run("ConcurrentFirstRegistrationRaces", func(t *testing.T) { testConcurrentFirstRegistrationRaces(t, newStore) })
	t.Run("ListAudiencePagesByID", func(t *testing.T) { testListAudiencePagesByID(t, newStore) })
	t.Run("CountAudienceSplitsByPlatform", func(t *testing.T) { testCountAudienceSplitsByPlatform(t, newStore) })
	t.Run("ActivityBandEdges", func(t *testing.T) { testPushRegActivityBandEdges(t, newStore) })
	t.Run("CountAudienceLocaleGroups", func(t *testing.T) { testPushRegCountAudienceLocaleGroups(t, newStore) })
	t.Run("ListTestDevicesMostRecentlySeenFirst", func(t *testing.T) { testListTestDevices(t, newStore) })
	t.Run("RegisterEnforcesTestDeviceInvariants", func(t *testing.T) { testRegisterEnforcesTestDeviceInvariants(t, newStore) })
}

// putStoretestRegion inserts a minimal directory-sourced region with the
// given id. Both conformance suites need it: push_registrations.region_id
// and alarms.region_id are foreign keys, so every subtest needs at least one
// region to satisfy before it can write a row.
func putStoretestRegion(t *testing.T, repo regions.Repository, id int64) {
	t.Helper()
	if err := repo.UpsertFromDirectory(context.Background(), []regions.Region{{
		ID:         id,
		Name:       "Region",
		OBABaseURL: "https://example.org/",
		Active:     true,
	}}, base); err != nil {
		t.Fatalf("UpsertFromDirectory(%d): %v", id, err)
	}
}

// testListTestDevices: one region's test devices only, most recently seen
// first, offset-paged.
func testListTestDevices(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	putStoretestRegion(t, regionRepo, 2)
	for i, tok := range []string{"dev-old", "dev-new", "dev-mid"} {
		seen := map[int]time.Duration{0: 0, 1: 2 * time.Hour, 2: time.Hour}[i]
		if err := repo.Upsert(ctx, fullUpsert(1, tok), base.Add(seen)); err != nil {
			t.Fatal(err)
		}
	}
	rider := fullUpsert(1, "rider")
	rider.TestDevice = ptr(false)
	if err := repo.Upsert(ctx, rider, base.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := repo.Upsert(ctx, fullUpsert(2, "elsewhere"), base.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	tokens := func(list []pushreg.Registration) []string {
		var out []string
		for _, r := range list {
			out = append(out, r.Token)
		}
		return out
	}
	page, total, err := repo.ListTestDevicesWithCount(ctx, 1, pushreg.TestDevicePageRequest{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 {
		t.Fatalf("ListTestDevicesWithCount(1) total = %d, want 3", total)
	}
	if got := tokens(page); fmt.Sprint(got) != "[dev-new dev-mid]" {
		t.Fatalf("first page = %v, want [dev-new dev-mid]", got)
	}
	if page[0].Description != "Aaron's iPhone" || page[0].Locale != "es-MX" || !page[0].TestDevice {
		t.Errorf("row = %+v, want the stored description, locale and test flag", page[0])
	}
	page, total, err = repo.ListTestDevicesWithCount(ctx, 1, pushreg.TestDevicePageRequest{Limit: 2, Offset: 2})
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 {
		t.Fatalf("ListTestDevicesWithCount(1, page 2) total = %d, want 3", total)
	}
	if got := tokens(page); fmt.Sprint(got) != "[dev-old]" {
		t.Fatalf("second page = %v, want [dev-old]", got)
	}
	empty, emptyTotal, err := repo.ListTestDevicesWithCount(ctx, 3, pushreg.TestDevicePageRequest{Limit: 10})
	if err != nil || emptyTotal != 0 || len(empty) != 0 {
		t.Fatalf("ListTestDevicesWithCount(3) = (%v, %d, %v); want empty, 0", empty, emptyTotal, err)
	}

	request := pushreg.TestDevicePageRequest{Limit: 2, Platform: pushreg.OSAndroid}
	filtered, filteredTotal, err := repo.ListTestDevicesWithCount(ctx, 1, request)
	if err != nil || filteredTotal != 0 || len(filtered) != 0 {
		t.Errorf("Android-only ListTestDevicesWithCount = (%v, %d, %v); want empty, 0", filtered, filteredTotal, err)
	}
}

// fullUpsert builds an Upsert with every sticky pointer set, for the
// subtests that need a fully-populated starting row.
func fullUpsert(regionID int64, token string) pushreg.Upsert {
	return pushreg.Upsert{
		RegionID:        regionID,
		Token:           token,
		OperatingSystem: pushreg.OSIOS,
		APNSSandbox:     false,
		Locale:          ptr("es-MX"),
		TestDevice:      ptr(true),
		Description:     ptr("Aaron's iPhone"),
	}
}

func assertPushRegistration(t *testing.T, label string, got, want pushreg.Registration) {
	t.Helper()
	if got.RegionID != want.RegionID {
		t.Errorf("%s RegionID = %d, want %d", label, got.RegionID, want.RegionID)
	}
	if got.Token != want.Token {
		t.Errorf("%s Token = %q, want %q", label, got.Token, want.Token)
	}
	if got.OperatingSystem != want.OperatingSystem {
		t.Errorf("%s OperatingSystem = %q, want %q", label, got.OperatingSystem, want.OperatingSystem)
	}
	if got.APNSSandbox != want.APNSSandbox {
		t.Errorf("%s APNSSandbox = %v, want %v", label, got.APNSSandbox, want.APNSSandbox)
	}
	if got.Locale != want.Locale {
		t.Errorf("%s Locale = %q, want %q", label, got.Locale, want.Locale)
	}
	if got.TestDevice != want.TestDevice {
		t.Errorf("%s TestDevice = %v, want %v", label, got.TestDevice, want.TestDevice)
	}
	if got.Description != want.Description {
		t.Errorf("%s Description = %q, want %q", label, got.Description, want.Description)
	}
	if !got.LastSeenAt.Equal(want.LastSeenAt) {
		t.Errorf("%s LastSeenAt = %v, want %v", label, got.LastSeenAt, want.LastSeenAt)
	}
	if !got.CreatedAt.Equal(want.CreatedAt) {
		t.Errorf("%s CreatedAt = %v, want %v", label, got.CreatedAt, want.CreatedAt)
	}
}

// testUpsertInsertsAndGetRoundTrips asserts that a first-time Upsert with
// every sticky pointer set stores and returns every field, including
// LastSeenAt read back exactly as the injected clock.
func testUpsertInsertsAndGetRoundTrips(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	in := fullUpsert(1, "tok-1")
	if err := repo.Upsert(ctx, in, base); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	got, err := repo.Get(ctx, 1, "tok-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	assertPushRegistration(t, "Get", got, pushreg.Registration{
		RegionID: 1, Token: "tok-1", OperatingSystem: pushreg.OSIOS, APNSSandbox: false,
		Locale: "es-MX", TestDevice: true, Description: "Aaron's iPhone",
		LastSeenAt: base, CreatedAt: base,
	})
	if !got.LastSeenAt.Equal(base) {
		t.Errorf("LastSeenAt = %v, want %v", got.LastSeenAt, base)
	}
}

// testReRegistrationRefreshesLastSeen asserts that a second Upsert with
// every pointer nil advances LastSeenAt while leaving the sticky fields
// (locale, test_device, description) untouched -- the defining behavior of
// "sticky": absence of a value on a write means "keep what's there", not
// "clear it".
func testReRegistrationRefreshesLastSeen(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	if err := repo.Upsert(ctx, fullUpsert(1, "tok-1"), base); err != nil {
		t.Fatalf("Upsert(1): %v", err)
	}

	later := base.Add(time.Hour)
	if err := repo.Upsert(ctx, pushreg.Upsert{
		RegionID: 1, Token: "tok-1", OperatingSystem: pushreg.OSIOS, APNSSandbox: false,
		// Locale, TestDevice, Description all nil.
	}, later); err != nil {
		t.Fatalf("Upsert(2, all nil): %v", err)
	}

	got, err := repo.Get(ctx, 1, "tok-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.LastSeenAt.Equal(later) {
		t.Fatalf("LastSeenAt = %v, want %v (must advance on every registration)", got.LastSeenAt, later)
	}
	// CreatedAt must survive the re-upsert unchanged: this is the assertion
	// that catches a swapped-column mapping (e.g. CreatedAt read from
	// last_seen_at) -- LastSeenAt alone advances to `later` on every write,
	// so a swap would still pass a LastSeenAt-only check.
	if !got.CreatedAt.Equal(base) {
		t.Errorf("CreatedAt = %v, want unchanged %v (must survive re-registration; only LastSeenAt advances)", got.CreatedAt, base)
	}
	if got.Locale != "es-MX" {
		t.Errorf("Locale = %q, want unchanged %q (nil pointer must not clear it)", got.Locale, "es-MX")
	}
	if !got.TestDevice {
		t.Errorf("TestDevice = %v, want unchanged true (nil pointer must not clear it)", got.TestDevice)
	}
	if got.Description != "Aaron's iPhone" {
		t.Errorf("Description = %q, want unchanged %q (nil pointer must not clear it)", got.Description, "Aaron's iPhone")
	}
}

// testNilPointersKeepStoredValues is the same assertion as
// testReRegistrationRefreshesLastSeen but isolates the claim per the brief's
// naming: every sticky field independently survives an Upsert that leaves
// its pointer nil, proving each field is gated by its own flag rather than
// one shared "any field present" flag that would wrongly clear the others.
func testNilPointersKeepStoredValues(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	if err := repo.Upsert(ctx, fullUpsert(1, "tok-1"), base); err != nil {
		t.Fatalf("Upsert(1): %v", err)
	}
	// Only Locale is set on the second write; TestDevice and Description
	// stay nil. If they shared one flag with Locale, this write would wrongly
	// clear them too.
	if err := repo.Upsert(ctx, pushreg.Upsert{
		RegionID: 1, Token: "tok-1", OperatingSystem: pushreg.OSIOS, APNSSandbox: false,
		Locale: ptr("fr"),
	}, base.Add(time.Hour)); err != nil {
		t.Fatalf("Upsert(2, locale only): %v", err)
	}

	got, err := repo.Get(ctx, 1, "tok-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Locale != "fr" {
		t.Errorf("Locale = %q, want %q (explicitly set)", got.Locale, "fr")
	}
	if !got.TestDevice {
		t.Errorf("TestDevice = %v, want unchanged true (its pointer was nil)", got.TestDevice)
	}
	if got.Description != "Aaron's iPhone" {
		t.Errorf("Description = %q, want unchanged %q (its pointer was nil)", got.Description, "Aaron's iPhone")
	}
}

// testExplicitFalseDemotesAndClearsDescription asserts that an explicit
// non-nil pointer to a zero value (false, "") overwrites, distinct from a
// nil pointer: TestDevice: ptr(false) must actually clear a previously-true
// flag, and Description: ptr("") must actually clear previous text. A set
// flag computed as `in.TestDevice != nil && *in.TestDevice` (rather than
// just `in.TestDevice != nil`) would fail this by leaving the old value in
// place instead of writing false/"".
func testExplicitFalseDemotesAndClearsDescription(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	if err := repo.Upsert(ctx, fullUpsert(1, "tok-1"), base); err != nil {
		t.Fatalf("Upsert(1): %v", err)
	}
	if err := repo.Upsert(ctx, pushreg.Upsert{
		RegionID: 1, Token: "tok-1", OperatingSystem: pushreg.OSIOS, APNSSandbox: false,
		TestDevice: ptr(false), Description: ptr(""),
	}, base.Add(time.Hour)); err != nil {
		t.Fatalf("Upsert(2, demote): %v", err)
	}

	got, err := repo.Get(ctx, 1, "tok-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.TestDevice {
		t.Errorf("TestDevice = true, want false (explicit demotion)")
	}
	if got.Description != "" {
		t.Errorf("Description = %q, want cleared %q", got.Description, "")
	}
	// Locale's pointer was nil throughout this write; it must still be
	// unaffected by the other two fields' explicit overwrite.
	if got.Locale != "es-MX" {
		t.Errorf("Locale = %q, want unchanged %q", got.Locale, "es-MX")
	}
}

// testOperatingSystemAndSandboxAlwaysOverwritten asserts operating_system
// and apns_sandbox have no sticky flag at all: every registration restates
// its own build's platform and APNs environment, so a later registration
// from a different build (e.g. a device switching from a sandboxed TestFlight
// build to a production one) must always win, with no pointer to suppress it.
func testOperatingSystemAndSandboxAlwaysOverwritten(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	if err := repo.Upsert(ctx, pushreg.Upsert{
		RegionID: 1, Token: "tok-1", OperatingSystem: pushreg.OSIOS, APNSSandbox: true,
	}, base); err != nil {
		t.Fatalf("Upsert(1, ios/sandbox): %v", err)
	}
	if err := repo.Upsert(ctx, pushreg.Upsert{
		RegionID: 1, Token: "tok-1", OperatingSystem: pushreg.OSAndroid, APNSSandbox: false,
	}, base.Add(time.Hour)); err != nil {
		t.Fatalf("Upsert(2, android/production): %v", err)
	}

	got, err := repo.Get(ctx, 1, "tok-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.OperatingSystem != pushreg.OSAndroid {
		t.Errorf("OperatingSystem = %q, want %q (must always follow the latest registration)", got.OperatingSystem, pushreg.OSAndroid)
	}
	if got.APNSSandbox {
		t.Errorf("APNSSandbox = true, want false (must always follow the latest registration)")
	}
}

// testKeepStoredAPNSSandbox asserts KeepStoredAPNSSandbox: on an existing
// row the stored apns_sandbox survives whatever APNSSandbox carries (the V2
// alarm side effect, whose request may omit the flag), while a first insert
// still writes APNSSandbox. Every other column follows its usual rules.
func testKeepStoredAPNSSandbox(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	if err := repo.Upsert(ctx, pushreg.Upsert{
		RegionID: 1, Token: "tok-new", OperatingSystem: pushreg.OSIOS, APNSSandbox: true, KeepStoredAPNSSandbox: true,
	}, base); err != nil {
		t.Fatalf("Upsert(tok-new): %v", err)
	}
	if got, err := repo.Get(ctx, 1, "tok-new"); err != nil {
		t.Fatalf("Get(tok-new): %v", err)
	} else if !got.APNSSandbox {
		t.Errorf("first insert APNSSandbox = false, want true (insert writes APNSSandbox)")
	}

	if err := repo.Upsert(ctx, pushreg.Upsert{
		RegionID: 1, Token: "tok-1", OperatingSystem: pushreg.OSIOS, APNSSandbox: true,
	}, base); err != nil {
		t.Fatalf("Upsert(1): %v", err)
	}
	later := base.Add(time.Hour)
	if err := repo.Upsert(ctx, pushreg.Upsert{
		RegionID: 1, Token: "tok-1", OperatingSystem: pushreg.OSIOS, APNSSandbox: false, KeepStoredAPNSSandbox: true,
	}, later); err != nil {
		t.Fatalf("Upsert(2, keep): %v", err)
	}
	got, err := repo.Get(ctx, 1, "tok-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.APNSSandbox {
		t.Errorf("APNSSandbox = false, want true (KeepStoredAPNSSandbox must preserve the stored value)")
	}
	if !got.LastSeenAt.Equal(later) {
		t.Errorf("LastSeenAt = %v, want %v", got.LastSeenAt, later)
	}
}

// testLocaleOverwrittenOnlyWhenSet asserts Locale's set-flag is independent
// of the other two sticky fields: an Upsert with only Locale set must
// overwrite locale and nothing else, and a following Upsert with Locale nil
// must leave the just-written value alone.
func testLocaleOverwrittenOnlyWhenSet(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	if err := repo.Upsert(ctx, fullUpsert(1, "tok-1"), base); err != nil {
		t.Fatalf("Upsert(1): %v", err)
	}
	if err := repo.Upsert(ctx, pushreg.Upsert{
		RegionID: 1, Token: "tok-1", OperatingSystem: pushreg.OSIOS, APNSSandbox: false,
		Locale: ptr("fr"),
	}, base.Add(time.Hour)); err != nil {
		t.Fatalf("Upsert(2, locale=fr): %v", err)
	}
	got, err := repo.Get(ctx, 1, "tok-1")
	if err != nil {
		t.Fatalf("Get(after set): %v", err)
	}
	if got.Locale != "fr" {
		t.Fatalf("Locale = %q, want %q", got.Locale, "fr")
	}

	if upsertErr := repo.Upsert(ctx, pushreg.Upsert{
		RegionID: 1, Token: "tok-1", OperatingSystem: pushreg.OSIOS, APNSSandbox: false,
	}, base.Add(2*time.Hour)); upsertErr != nil {
		t.Fatalf("Upsert(3, locale nil): %v", upsertErr)
	}
	got, err = repo.Get(ctx, 1, "tok-1")
	if err != nil {
		t.Fatalf("Get(after nil): %v", err)
	}
	if got.Locale != "fr" {
		t.Errorf("Locale = %q, want unchanged %q (pointer was nil)", got.Locale, "fr")
	}
}

// testDescriptionOverwrittenOnlyWhenSet asserts Description's set-flag is
// independent of TestDevice's: an Upsert that sets Description while
// leaving TestDevice nil must overwrite the description and keep the stored
// test_device -- the merged-row invariant (a test device carries a
// description; a non-test row carries none) belongs to the handler, not the
// store, so the store must not couple the two flags together.
func testDescriptionOverwrittenOnlyWhenSet(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	if err := repo.Upsert(ctx, fullUpsert(1, "tok-1"), base); err != nil {
		t.Fatalf("Upsert(1): %v", err)
	}
	if err := repo.Upsert(ctx, pushreg.Upsert{
		RegionID: 1, Token: "tok-1", OperatingSystem: pushreg.OSIOS, APNSSandbox: false,
		Description: ptr("new"),
	}, base.Add(time.Hour)); err != nil {
		t.Fatalf("Upsert(2, description=new, test_device nil): %v", err)
	}

	got, err := repo.Get(ctx, 1, "tok-1")
	if err != nil {
		t.Fatalf("Get(after set): %v", err)
	}
	if got.Description != "new" {
		t.Errorf("Description = %q, want %q", got.Description, "new")
	}
	if !got.TestDevice {
		t.Errorf("TestDevice = %v, want unchanged true (its pointer was nil, must not follow Description's flag)", got.TestDevice)
	}

	if upsertErr := repo.Upsert(ctx, pushreg.Upsert{
		RegionID: 1, Token: "tok-1", OperatingSystem: pushreg.OSIOS, APNSSandbox: false,
	}, base.Add(2*time.Hour)); upsertErr != nil {
		t.Fatalf("Upsert(3, description nil): %v", upsertErr)
	}
	got, err = repo.Get(ctx, 1, "tok-1")
	if err != nil {
		t.Fatalf("Get(after nil): %v", err)
	}
	if got.Description != "new" {
		t.Errorf("Description = %q, want unchanged %q (pointer was nil)", got.Description, "new")
	}
}

// testPushRegDeleteReportsNotFound asserts Delete reports pushreg.ErrNotFound
// for an unknown (region, token) pair and succeeds for a known one, after
// which the row is actually gone.
func testPushRegDeleteReportsNotFound(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	if err := repo.Delete(ctx, 1, "ghost"); !errors.Is(err, pushreg.ErrNotFound) {
		t.Errorf("Delete(unknown) = %v, want pushreg.ErrNotFound", err)
	}

	if err := repo.Upsert(ctx, fullUpsert(1, "tok-1"), base); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if err := repo.Delete(ctx, 1, "tok-1"); err != nil {
		t.Fatalf("Delete(known) = %v, want nil", err)
	}
	if _, err := repo.Get(ctx, 1, "tok-1"); !errors.Is(err, pushreg.ErrNotFound) {
		t.Errorf("Get after Delete = %v, want pushreg.ErrNotFound", err)
	}
}

// testDeleteByTokenSpansRegions asserts DeleteByToken removes every row for
// a token regardless of region: terminal APNs feedback names only the
// device token, not a region, so a device registered from two regions must
// lose both rows in one call.
func testDeleteByTokenSpansRegions(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	putStoretestRegion(t, regionRepo, 2)

	if err := repo.Upsert(ctx, fullUpsert(1, "shared-tok"), base); err != nil {
		t.Fatalf("Upsert(region 1): %v", err)
	}
	if err := repo.Upsert(ctx, fullUpsert(2, "shared-tok"), base); err != nil {
		t.Fatalf("Upsert(region 2): %v", err)
	}
	// A different token in region 1 must survive: DeleteByToken must not
	// over-match every row in a region it touches.
	if err := repo.Upsert(ctx, fullUpsert(1, "other-tok"), base); err != nil {
		t.Fatalf("Upsert(region 1, other token): %v", err)
	}

	n, err := repo.DeleteByToken(ctx, "shared-tok")
	if err != nil {
		t.Fatalf("DeleteByToken: %v", err)
	}
	if n != 2 {
		t.Fatalf("DeleteByToken = %d, want 2", n)
	}

	if _, err := repo.Get(ctx, 1, "shared-tok"); !errors.Is(err, pushreg.ErrNotFound) {
		t.Errorf("Get(region 1, shared-tok) after DeleteByToken = %v, want pushreg.ErrNotFound", err)
	}
	if _, err := repo.Get(ctx, 2, "shared-tok"); !errors.Is(err, pushreg.ErrNotFound) {
		t.Errorf("Get(region 2, shared-tok) after DeleteByToken = %v, want pushreg.ErrNotFound", err)
	}
	if _, err := repo.Get(ctx, 1, "other-tok"); err != nil {
		t.Errorf("Get(region 1, other-tok) after DeleteByToken = %v, want no error (must not be over-matched)", err)
	}
}

// testPruneRemovesOnlyStale asserts Prune removes rows whose last_seen_at is
// strictly before cutoff and leaves rows at or after it, reporting the
// number removed. The at-cutoff row is what actually pins the boundary as
// strict "<" rather than "<=": a fresh row 24h clear of the cutoff would
// still survive under either comparison, so it alone cannot distinguish
// them.
func testPruneRemovesOnlyStale(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	cutoff := base.Add(time.Hour)

	stale := fullUpsert(1, "stale-tok")
	if err := repo.Upsert(ctx, stale, base); err != nil {
		t.Fatalf("Upsert(stale): %v", err)
	}
	atCutoff := fullUpsert(1, "at-cutoff-tok")
	if err := repo.Upsert(ctx, atCutoff, cutoff); err != nil {
		t.Fatalf("Upsert(at-cutoff): %v", err)
	}
	fresh := fullUpsert(1, "fresh-tok")
	if err := repo.Upsert(ctx, fresh, base.Add(24*time.Hour)); err != nil {
		t.Fatalf("Upsert(fresh): %v", err)
	}

	n, err := repo.Prune(ctx, cutoff)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if n != 1 {
		t.Fatalf("Prune = %d, want 1", n)
	}

	if _, err := repo.Get(ctx, 1, "stale-tok"); !errors.Is(err, pushreg.ErrNotFound) {
		t.Errorf("Get(stale) after Prune = %v, want pushreg.ErrNotFound", err)
	}
	if _, err := repo.Get(ctx, 1, "at-cutoff-tok"); err != nil {
		t.Errorf("Get(at-cutoff) after Prune = %v, want no error (a row exactly at the cutoff must survive: the boundary is strict <)", err)
	}
	if _, err := repo.Get(ctx, 1, "fresh-tok"); err != nil {
		t.Errorf("Get(fresh) after Prune = %v, want no error (must survive)", err)
	}
}

// testPushRegRegionScoping asserts the same token registered from two
// different regions is stored as two independent rows: writing or deleting
// one must not affect the other.
func testPushRegRegionScoping(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)
	putStoretestRegion(t, regionRepo, 2)

	in1 := fullUpsert(1, "shared-tok")
	in1.Locale = ptr("es-MX")
	if err := repo.Upsert(ctx, in1, base); err != nil {
		t.Fatalf("Upsert(region 1): %v", err)
	}
	in2 := fullUpsert(2, "shared-tok")
	in2.Locale = ptr("fr")
	if err := repo.Upsert(ctx, in2, base); err != nil {
		t.Fatalf("Upsert(region 2): %v", err)
	}

	got1, err := repo.Get(ctx, 1, "shared-tok")
	if err != nil {
		t.Fatalf("Get(region 1): %v", err)
	}
	if got1.Locale != "es-MX" {
		t.Errorf("region 1 Locale = %q, want %q", got1.Locale, "es-MX")
	}
	got2, err := repo.Get(ctx, 2, "shared-tok")
	if err != nil {
		t.Fatalf("Get(region 2): %v", err)
	}
	if got2.Locale != "fr" {
		t.Errorf("region 2 Locale = %q, want %q", got2.Locale, "fr")
	}

	if err := repo.Delete(ctx, 1, "shared-tok"); err != nil {
		t.Fatalf("Delete(region 1): %v", err)
	}
	if _, err := repo.Get(ctx, 2, "shared-tok"); err != nil {
		t.Errorf("Get(region 2) after deleting region 1's row = %v, want no error (rows are independent)", err)
	}
}

// testConcurrentFirstRegistrationRaces asserts the Upsert contract's core
// promise: many goroutines racing to register the same brand-new (region,
// token) pair for the first time must all succeed with no error, and must
// leave exactly one row behind. This is what pins Upsert to a single atomic
// INSERT ... ON CONFLICT DO UPDATE rather than a check-then-write pattern
// that could double-insert or return a raw UNIQUE constraint violation to
// the loser of the race.
func testConcurrentFirstRegistrationRaces(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = repo.Upsert(ctx, fullUpsert(1, "race-tok"), base)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("goroutine %d: Upsert = %v, want nil", i, err)
		}
	}

	got, err := repo.Get(ctx, 1, "race-tok")
	if err != nil {
		t.Fatalf("Get after race: %v", err)
	}
	if got.Token != "race-tok" {
		t.Errorf("Get after race Token = %q, want %q", got.Token, "race-tok")
	}

	// DeleteByToken's row count is what actually proves "exactly one row",
	// rather than merely "at least one": a broken adapter that let two
	// goroutines both INSERT (violating the UNIQUE index only one of them
	// would hit) is ruled out by every Upsert call reporting nil above, and a
	// duplicate-row adapter that somehow bypassed the unique index entirely
	// is ruled out here.
	n2, err := repo.DeleteByToken(ctx, "race-tok")
	if err != nil {
		t.Fatalf("DeleteByToken after race: %v", err)
	}
	if n2 != 1 {
		t.Fatalf("DeleteByToken after race = %d, want 1 (exactly one row must exist)", n2)
	}
}

// testListAudiencePagesByID pins the cursor contract the alert push
// dispatcher resumes on (design spec §2.3): ascending id, strictly greater
// than afterID, region-scoped, test-only filter, and a limit.
func testListAudiencePagesByID(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionsRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionsRepo, 1)
	putStoretestRegion(t, regionsRepo, 2)

	// Five in region 1 (the third is a test device), one in region 2.
	for i, tok := range []string{"a", "b", "c", "d", "e"} {
		up := pushreg.Upsert{RegionID: 1, Token: tok, OperatingSystem: pushreg.OSIOS}
		if i == 2 {
			up.TestDevice, up.Description = ptr(true), ptr("QA phone")
		}
		if err := repo.Upsert(ctx, up, base); err != nil {
			t.Fatalf("Upsert(%s): %v", tok, err)
		}
	}
	if err := repo.Upsert(ctx, pushreg.Upsert{RegionID: 2, Token: "z", OperatingSystem: pushreg.OSAndroid}, base); err != nil {
		t.Fatalf("Upsert(z): %v", err)
	}

	page1, err := repo.ListAudience(ctx, 1, false, 0, 2)
	if err != nil {
		t.Fatalf("ListAudience page 1: %v", err)
	}
	if got := tokensOf(page1); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("page 1 tokens = %v, want [a b]", got)
	}
	if page1[0].ID <= 0 || page1[1].ID <= page1[0].ID {
		t.Fatalf("ids not ascending/positive: %d, %d", page1[0].ID, page1[1].ID)
	}
	page2, err := repo.ListAudience(ctx, 1, false, page1[1].ID, 2)
	if err != nil {
		t.Fatalf("ListAudience page 2: %v", err)
	}
	if got := tokensOf(page2); !reflect.DeepEqual(got, []string{"c", "d"}) {
		t.Errorf("page 2 tokens = %v, want [c d]", got)
	}
	page3, err := repo.ListAudience(ctx, 1, false, page2[1].ID, 2)
	if err != nil {
		t.Fatalf("ListAudience page 3: %v", err)
	}
	if got := tokensOf(page3); !reflect.DeepEqual(got, []string{"e"}) {
		t.Errorf("page 3 tokens = %v, want [e] (region 2's row must not leak)", got)
	}
	page4, err := repo.ListAudience(ctx, 1, false, page3[0].ID, 2)
	if err != nil {
		t.Fatalf("ListAudience page 4: %v", err)
	}
	if len(page4) != 0 {
		t.Errorf("page 4 = %v, want empty", tokensOf(page4))
	}

	testOnly, err := repo.ListAudience(ctx, 1, true, 0, 10)
	if err != nil {
		t.Fatalf("ListAudience test-only: %v", err)
	}
	if got := tokensOf(testOnly); !reflect.DeepEqual(got, []string{"c"}) {
		t.Errorf("test-only tokens = %v, want [c]", got)
	}
}

// tokensOf projects a page of registrations down to its tokens, so the
// paging assertions can compare whole pages in one line.
func tokensOf(regs []pushreg.Registration) []string {
	out := make([]string, 0, len(regs))
	for _, r := range regs {
		out = append(out, r.Token)
	}
	return out
}

// testCountAudienceSplitsByPlatform asserts the audience size the admin API
// reports before a send (design spec §2.3) is region-scoped, honors the
// test-only filter, and splits by platform with Total = IOS + Android.
func testCountAudienceSplitsByPlatform(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionsRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionsRepo, 1)
	putStoretestRegion(t, regionsRepo, 2)
	seed := []pushreg.Upsert{
		{RegionID: 1, Token: "i1", OperatingSystem: pushreg.OSIOS},
		{RegionID: 1, Token: "i2", OperatingSystem: pushreg.OSIOS, TestDevice: ptr(true), Description: ptr("QA")},
		{RegionID: 1, Token: "a1", OperatingSystem: pushreg.OSAndroid},
		{RegionID: 2, Token: "other", OperatingSystem: pushreg.OSAndroid},
	}
	for _, up := range seed {
		if err := repo.Upsert(ctx, up, base); err != nil {
			t.Fatalf("Upsert(%s): %v", up.Token, err)
		}
	}
	all, err := repo.CountAudience(ctx, 1, false)
	if err != nil {
		t.Fatalf("CountAudience(all): %v", err)
	}
	if want := (pushreg.AudienceCount{Total: 3, IOS: 2, Android: 1}); all != want {
		t.Errorf("all = %+v, want %+v", all, want)
	}
	test, err := repo.CountAudience(ctx, 1, true)
	if err != nil {
		t.Fatalf("CountAudience(test): %v", err)
	}
	if want := (pushreg.AudienceCount{Total: 1, IOS: 1, Android: 0}); test != want {
		t.Errorf("test = %+v, want %+v", test, want)
	}
	paired, err := repo.CountAudiences(ctx, 1)
	if err != nil {
		t.Fatalf("CountAudiences(1): %v", err)
	}
	if paired.All != all || paired.Test != test {
		t.Errorf("CountAudiences(1) = %+v, want {All:%+v Test:%+v}", paired, all, test)
	}
	emptyCounts, err := repo.CountAudiences(ctx, 3)
	if err != nil || emptyCounts != (pushreg.AudienceCounts{}) {
		t.Errorf("CountAudiences(3) = (%+v, %v), want zero", emptyCounts, err)
	}
}

// testUpsertRejectsInvalidInput pins that Upsert refuses empty/oversized
// tokens and unsupported OperatingSystem values cleanly in Go rather than
// accepting empty tokens or relying solely on database CHECK constraints,
// writes nothing, and never echoes the token in the returned error.
func testUpsertRejectsInvalidInput(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	secret := "secret-push-tok-invalid"
	oversized := secret + strings.Repeat("x", pushreg.MaxTokenLen)
	badCases := []struct {
		name string
		up   pushreg.Upsert
	}{
		{"empty token", pushreg.Upsert{RegionID: 1, Token: "", OperatingSystem: pushreg.OSIOS}},
		{"whitespace-only token", pushreg.Upsert{RegionID: 1, Token: "   ", OperatingSystem: pushreg.OSIOS}},
		{"tab and newline token", pushreg.Upsert{RegionID: 1, Token: "\t\n", OperatingSystem: pushreg.OSAndroid}},
		{"oversized token", pushreg.Upsert{RegionID: 1, Token: oversized, OperatingSystem: pushreg.OSIOS}},
		{"empty os", pushreg.Upsert{RegionID: 1, Token: secret, OperatingSystem: ""}},
		{"unknown os", pushreg.Upsert{RegionID: 1, Token: secret, OperatingSystem: "windows"}},
		{"uppercase os", pushreg.Upsert{RegionID: 1, Token: secret, OperatingSystem: "IOS"}},
	}
	for _, tc := range badCases {
		err := repo.Upsert(ctx, tc.up, base)
		if err == nil {
			t.Errorf("%s: Upsert = nil, want error", tc.name)
			continue
		}
		if tc.up.Token != "" && (strings.Contains(err.Error(), tc.up.Token) || strings.Contains(err.Error(), secret)) {
			t.Errorf("%s: Upsert error leaked token: %v", tc.name, err)
		}
	}
	count, err := repo.CountAudience(ctx, 1, false)
	if err != nil || count.Total != 0 {
		t.Errorf("CountAudience after rejected upserts = %+v, err=%v; want 0 rows", count, err)
	}
}

func testRegisterEnforcesTestDeviceInvariants(t *testing.T, newStore newPushRegStoreFunc) {
	repo, regionRepo := newStore(t)
	ctx := context.Background()
	putStoretestRegion(t, regionRepo, 1)

	if err := repo.Register(ctx, pushreg.Upsert{
		RegionID: 1, Token: "bad-1", OperatingSystem: pushreg.OSIOS, TestDevice: ptr(true),
	}, base); !errors.Is(err, pushreg.ErrDescriptionRequired) {
		t.Fatalf("Register test_device=true without description: err = %v, want ErrDescriptionRequired", err)
	}
	if err := repo.Register(ctx, pushreg.Upsert{
		RegionID: 1, Token: "bad-ws", OperatingSystem: pushreg.OSIOS, TestDevice: ptr(true),
		Description: ptr("   \t"),
	}, base); !errors.Is(err, pushreg.ErrDescriptionRequired) {
		t.Fatalf("Register test_device=true with whitespace description: err = %v, want ErrDescriptionRequired", err)
	}
	if err := repo.Register(ctx, pushreg.Upsert{
		RegionID: 1, Token: "bad-2", OperatingSystem: pushreg.OSIOS, TestDevice: ptr(true),
		Description: ptr(strings.Repeat("x", pushreg.MaxDescriptionLen+1)),
	}, base); !errors.Is(err, pushreg.ErrDescriptionTooLong) {
		t.Fatalf("Register oversized description: err = %v, want ErrDescriptionTooLong", err)
	}

	const rounds = 25
	for round := range rounds {
		tok := fmt.Sprintf("reg-race-%d", round)
		if err := repo.Register(ctx, pushreg.Upsert{
			RegionID: 1, Token: tok, OperatingSystem: pushreg.OSIOS, TestDevice: ptr(true), Description: ptr("old"),
		}, base); err != nil {
			t.Fatalf("seed round %d: %v", round, err)
		}
		if err := runConcurrently(
			func() error {
				return repo.Register(ctx, pushreg.Upsert{
					RegionID: 1, Token: tok, OperatingSystem: pushreg.OSIOS, TestDevice: ptr(false),
				}, base.Add(time.Minute))
			},
			func() error {
				return repo.Register(ctx, pushreg.Upsert{
					RegionID: 1, Token: tok, OperatingSystem: pushreg.OSIOS, Description: ptr("new"),
				}, base.Add(time.Minute))
			},
		); err != nil {
			t.Fatalf("round %d concurrent Register: %v", round, err)
		}
		got, err := repo.Get(ctx, 1, tok)
		if err != nil {
			t.Fatalf("round %d Get: %v", round, err)
		}
		if (got.TestDevice && got.Description == "") || (!got.TestDevice && got.Description != "") {
			t.Fatalf("round %d invariant violated: TestDevice=%v Description=%q", round, got.TestDevice, got.Description)
		}
	}
}
