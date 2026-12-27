package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MobilityData/gtfs-realtime-bindings/golang/gtfs"

	"github.com/OneBusAway/sidecar/internal/alerts"
	"github.com/OneBusAway/sidecar/internal/pushreg"
	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/store/sqlite"
	"github.com/OneBusAway/sidecar/internal/store/sqlitetest"
)

// newDB opens and migrates a temp database, returning its path (for the CLI's
// --db flag) and a store handle the test can use to seed fixtures and read
// back through the repositories directly -- the same interfaces the CLI
// itself writes through.
func newDB(t *testing.T) (string, *sqlite.Store) {
	t.Helper()
	return sqlitetest.OpenAt(t)
}

// seedRegion inserts a directory-sourced region row directly through the
// repository, bypassing `region sync`'s network fetch.
func seedRegion(t *testing.T, repo regions.Repository, id int64) {
	t.Helper()
	if err := repo.UpsertFromDirectory(context.Background(), []regions.Region{{
		ID: id, Name: "Test Region", OBABaseURL: "https://example.org/", Active: true,
	}}, time.Now()); err != nil {
		t.Fatalf("UpsertFromDirectory(%d): %v", id, err)
	}
}

// cli runs one sidecar-admin invocation against dbPath through the run seam
// -- no subprocess -- with empty stdin (unused by every command exercised in
// this file), and returns stdout, stderr, and the error.
func cli(t *testing.T, dbPath string, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	full := append([]string{"--db", dbPath}, args...)
	err := run(strings.NewReader(""), &stdout, &stderr, full)
	return stdout.String(), stderr.String(), err
}

// cliErrContains runs the CLI and fails the test unless it returned an error
// whose message contains want -- the shape every rejection assertion in the
// alert-push tests takes, where "any error at all" would be too weak.
func cliErrContains(t *testing.T, dbPath, want string, args ...string) {
	t.Helper()
	_, stderr, err := cli(t, dbPath, args...)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%v err = %v (stderr %q), want an error containing %q", args, err, stderr, want)
	}
}

// parseCreatedID extracts the id `alert create` prints on success.
func parseCreatedID(t *testing.T, stdout string) int64 {
	t.Helper()
	var id int64
	if _, err := fmt.Sscanf(strings.TrimSpace(stdout), "created alert %d", &id); err != nil {
		t.Fatalf("parse created id from %q: %v", stdout, err)
	}
	return id
}

// assertNoAlerts fails the test if region has any alert at all -- the
// assertion every rejection-path test uses to confirm an error left nothing
// written, rather than an error alongside a partial write.
func assertNoAlerts(t *testing.T, store *sqlite.Store, regionID int64) {
	t.Helper()
	rid := regionID
	list, err := store.Alerts().List(context.Background(), alerts.ListFilter{RegionID: &rid})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("List(region %d) = %d alerts, want 0 (rejection must write nothing)", regionID, len(list))
	}
}

func hasTranslation(msg *gtfs.FeedMessage, lang string) bool {
	for _, e := range msg.GetEntity() {
		for _, tr := range e.GetAlert().GetHeaderText().GetTranslation() {
			if tr.GetLanguage() == lang {
				return true
			}
		}
	}
	return false
}

func TestRoundTrip_CreatePublishAppearsInFeed(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)

	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "40", "--timezone", "America/Los_Angeles"); err != nil {
		t.Fatalf("region set: %v", err)
	}

	stdout, _, err := cli(t, dbPath, "alert", "create", "--region", "1",
		"--header", "Route 44 detoured", "--start", "2026-08-15T14:00:00-07:00",
		"--cause", "CONSTRUCTION", "--effect", "DETOUR")
	if err != nil {
		t.Fatalf("alert create: %v", err)
	}
	id := parseCreatedID(t, stdout)

	if _, _, pubErr := cli(t, dbPath, "alert", "publish", strconv.FormatInt(id, 10)); pubErr != nil {
		t.Fatalf("alert publish: %v", pubErr)
	}

	feed, err := store.Alerts().Feed(context.Background(), 1, "", false, alerts.FeedLimit)
	if err != nil {
		t.Fatalf("Feed: %v", err)
	}
	if len(feed) != 1 {
		t.Fatalf("Feed = %d alerts, want 1", len(feed))
	}
	if feed[0].AgencyID != "40" {
		t.Errorf("AgencyID = %q, want %q", feed[0].AgencyID, "40")
	}
	if feed[0].HeaderText != "Route 44 detoured" {
		t.Errorf("HeaderText = %q, want %q", feed[0].HeaderText, "Route 44 detoured")
	}
}

func TestDraftNotInFeed(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "40", "--timezone", "UTC"); err != nil {
		t.Fatalf("region set: %v", err)
	}

	if _, _, err := cli(t, dbPath, "alert", "create", "--region", "1", "--header", "Draft", "--start", "2026-08-15T14:00:00Z"); err != nil {
		t.Fatalf("alert create: %v", err)
	}

	feed, err := store.Alerts().Feed(context.Background(), 1, "", false, alerts.FeedLimit)
	if err != nil {
		t.Fatalf("Feed: %v", err)
	}
	if len(feed) != 0 {
		t.Fatalf("Feed = %d alerts, want 0 (draft never published)", len(feed))
	}
}

func TestNaiveStartRejected(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "40", "--timezone", "America/Los_Angeles"); err != nil {
		t.Fatalf("region set: %v", err)
	}

	_, _, err := cli(t, dbPath, "alert", "create", "--region", "1", "--header", "H", "--start", "2026-08-15 14:00:00")
	if err == nil {
		t.Fatal("alert create with a naive start: want error, got nil")
	}
	if !strings.Contains(err.Error(), "America/Los_Angeles") {
		t.Errorf("error = %v, want it to mention the region's timezone", err)
	}
	assertNoAlerts(t, store, 1)
}

func TestPre2000StartRejected(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "40", "--timezone", "UTC"); err != nil {
		t.Fatalf("region set: %v", err)
	}

	// A typo'd negative epoch: this is exactly the case that would wrap to
	// an enormous uint64 in the proto's TimeRange if it reached BuildFeed.
	_, _, err := cli(t, dbPath, "alert", "create", "--region", "1", "--header", "H", "--start", "1969-12-31T23:00:00Z")
	if err == nil {
		t.Fatal("alert create with a pre-2000 start: want error, got nil")
	}
	assertNoAlerts(t, store, 1)
}

func TestEndBeforeStartRejected(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "40", "--timezone", "UTC"); err != nil {
		t.Fatalf("region set: %v", err)
	}

	_, _, err := cli(t, dbPath, "alert", "create", "--region", "1", "--header", "H",
		"--start", "2026-08-15T14:00:00Z", "--end", "2026-08-15T13:00:00Z")
	if err == nil {
		t.Fatal("alert create with end <= start: want error, got nil")
	}
	assertNoAlerts(t, store, 1)
}

func TestMissingAgencyResolutionRejected(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	// Region has no default agency id and none is passed on the command line.

	_, _, err := cli(t, dbPath, "alert", "create", "--region", "1", "--header", "H", "--start", "2026-08-15T14:00:00Z")
	if err == nil {
		t.Fatal("alert create with no agency resolution: want error, got nil")
	}
	// This is the single most likely first-run failure -- exactly what a user
	// hits by copying the README's `alert create` without its `region set`
	// predecessor -- so the message must name both fixes with commands the
	// user can actually run, not just state the problem.
	if !strings.Contains(err.Error(), "region set") {
		t.Errorf("error = %q, want it to name the `region set` fix", err.Error())
	}
	if !strings.Contains(err.Error(), "--agency-id") {
		t.Errorf("error = %q, want it to name the --agency-id fix", err.Error())
	}
	assertNoAlerts(t, store, 1)
}

// TestRegionDefaultAgencyApplied asserts that a blank --agency-id resolves
// like an omitted one.
func TestRegionDefaultAgencyApplied(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "77", "--timezone", "UTC"); err != nil {
		t.Fatalf("region set: %v", err)
	}

	for _, extra := range [][]string{nil, {"--agency-id", ""}, {"--agency-id", " \t"}} {
		args := append([]string{"alert", "create", "--region", "1", "--header", "H", "--start", "2026-08-15T14:00:00Z"}, extra...)
		stdout, _, err := cli(t, dbPath, args...)
		if err != nil {
			t.Fatalf("alert create %q: %v", extra, err)
		}
		id := parseCreatedID(t, stdout)

		got, err := store.Alerts().Get(context.Background(), id)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.AgencyID != "77" {
			t.Errorf("alert create %q: AgencyID = %q, want the region default %q", extra, got.AgencyID, "77")
		}
	}
}

// TestEditTestFalseClearsTestFlag reproduces the finding that `alert edit ID
// --test=false` was a silent no-op: the old code branched on the flag's
// *value* (`if *test`) rather than on whether it was passed, so
// `--test=false` looked indistinguishable from the flag being absent
// entirely and IsTest never changed. An author promoting a verified test
// alert to a real one with the natural `--test=false` syntax believed it was
// live; riders would never see it.
func TestEditTestFalseClearsTestFlag(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)

	created, err := store.Alerts().Create(context.Background(), alerts.NewAlert{
		RegionID: 1, AgencyID: "40", HeaderText: "Test alert",
		Cause: "UNKNOWN_CAUSE", Effect: "UNKNOWN_EFFECT", Severity: "WARNING",
		StartTime: time.Date(2026, 8, 15, 14, 0, 0, 0, time.UTC), IsTest: true,
	}, time.Now())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !created.IsTest {
		t.Fatalf("fixture setup: created alert must start with IsTest = true")
	}

	if _, _, editErr := cli(t, dbPath, "alert", "edit", strconv.FormatInt(created.ID, 10), "--test=false"); editErr != nil {
		t.Fatalf("alert edit --test=false: %v", editErr)
	}

	got, err := store.Alerts().Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.IsTest {
		t.Error("IsTest = true after --test=false, want false")
	}
}

// TestEditTestAndNoTestTogetherRejected asserts that passing both --test and
// --no-test in one invocation is an error rather than one silently winning.
func TestEditTestAndNoTestTogetherRejected(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)

	created, err := store.Alerts().Create(context.Background(), alerts.NewAlert{
		RegionID: 1, AgencyID: "40", HeaderText: "Alert",
		Cause: "UNKNOWN_CAUSE", Effect: "UNKNOWN_EFFECT", Severity: "WARNING",
		StartTime: time.Date(2026, 8, 15, 14, 0, 0, 0, time.UTC),
	}, time.Now())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	_, _, err = cli(t, dbPath, "alert", "edit", strconv.FormatInt(created.ID, 10), "--test", "--no-test")
	if err == nil {
		t.Fatal("alert edit --test --no-test: want error, got nil")
	}
}

func TestUnknownCauseRejected(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "40", "--timezone", "UTC"); err != nil {
		t.Fatalf("region set: %v", err)
	}

	_, _, err := cli(t, dbPath, "alert", "create", "--region", "1", "--header", "H",
		"--start", "2026-08-15T14:00:00Z", "--cause", "BOGUS_CAUSE")
	if err == nil {
		t.Fatal("alert create with unknown cause: want error, got nil")
	}
	if !strings.Contains(err.Error(), "valid values") {
		t.Errorf("error = %v, want it to list valid values", err)
	}
	assertNoAlerts(t, store, 1)
}

// TestAlertCreateBlankHeaderRejected pins the CLI-level guard
// against `--header ""`: the flag is seen (so the "requires --header" check
// does not catch it), and without this check it would reach the repository,
// which now rejects it too, but with a bare storage-layer message rather
// than one naming the flag the author typed.
func TestAlertCreateBlankHeaderRejected(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "40", "--timezone", "UTC"); err != nil {
		t.Fatalf("region set: %v", err)
	}

	for _, blank := range []string{"", " \t"} {
		_, _, err := cli(t, dbPath, "alert", "create", "--region", "1", "--start", "2026-08-15T14:00:00Z", "--header", blank)
		if err == nil {
			t.Errorf("alert create with --header %q: want error, got nil", blank)
			continue
		}
		if !strings.Contains(err.Error(), "--header") {
			t.Errorf("alert create with --header %q: error = %v, want it to name --header", blank, err)
		}
	}
	assertNoAlerts(t, store, 1)
}

// TestAlertEditOrTranslateBlankFlagRejected pins the CLI-level guards
// against a blank --header or --agency-id on alert edit, or a blank
// --header or --description on alert translate, changing an alert.
func TestAlertEditOrTranslateBlankFlagRejected(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "40", "--timezone", "UTC"); err != nil {
		t.Fatalf("region set: %v", err)
	}
	stdout, _, err := cli(t, dbPath, "alert", "create", "--region", "1", "--header", "Original",
		"--start", "2026-08-15T14:00:00Z")
	if err != nil {
		t.Fatalf("alert create: %v", err)
	}
	id := parseCreatedID(t, stdout)
	edit := []string{"alert", "edit", strconv.FormatInt(id, 10)}
	translate := []string{"alert", "translate", strconv.FormatInt(id, 10), "--language", "es"}

	for _, c := range []struct {
		cmd  []string
		flag string
	}{
		{edit, "--header"}, {edit, "--agency-id"},
		{translate, "--header"}, {translate, "--description"},
	} {
		name := strings.Join(c.cmd[:2], " ")
		for _, blank := range []string{"", " \t"} {
			_, _, editErr := cli(t, dbPath, slices.Concat(c.cmd, []string{c.flag, blank})...)
			if editErr == nil {
				t.Errorf("%s with %s %q: want error, got nil", name, c.flag, blank)
				continue
			}
			if !strings.Contains(editErr.Error(), c.flag) {
				t.Errorf("%s with %s %q: error = %v, want it to name %s", name, c.flag, blank, editErr, c.flag)
			}
		}
	}

	got, gerr := store.Alerts().Get(context.Background(), id)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	if got.HeaderText != "Original" || got.AgencyID != "40" || len(got.Translations) != 0 {
		t.Errorf("after rejected edits: header = %q, agency = %q, translations = %+v, want unchanged %q, %q and none",
			got.HeaderText, got.AgencyID, got.Translations, "Original", "40")
	}
}

// TestAlertDescriptionRejectsBlank asserts that a whitespace-only
// --description writes nothing on alert create or alert edit, while ""
// still clears it.
func TestAlertDescriptionRejectsBlank(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "40", "--timezone", "UTC"); err != nil {
		t.Fatalf("region set: %v", err)
	}
	create := []string{"alert", "create", "--region", "1", "--header", "x", "--start", "2026-08-15T14:00:00Z"}
	stdout, _, err := cli(t, dbPath, create...)
	if err != nil {
		t.Fatalf("alert create: %v", err)
	}
	edit := []string{"alert", "edit", strconv.FormatInt(parseCreatedID(t, stdout), 10)}

	for _, step := range []struct {
		cmd     []string
		value   string
		wantErr bool
		want    string // the one alert's description afterwards
	}{
		{cmd: create, value: " \t", wantErr: true, want: ""},
		{cmd: edit, value: "Detail", want: "Detail"},
		{cmd: edit, value: " \t", wantErr: true, want: "Detail"},
		{cmd: edit, value: "", want: ""},
	} {
		name := strings.Join(step.cmd[:2], " ")
		_, _, err := cli(t, dbPath, slices.Concat(step.cmd, []string{"--description", step.value})...)
		if (err != nil) != step.wantErr {
			t.Errorf("%s --description %q: err = %v, want error %v", name, step.value, err, step.wantErr)
		} else if err != nil && !strings.Contains(err.Error(), "--description") {
			t.Errorf("%s --description %q: error = %v, want one naming --description", name, step.value, err)
		}
		list, listErr := store.Alerts().List(context.Background(), alerts.ListFilter{})
		if listErr != nil {
			t.Fatalf("List: %v", listErr)
		}
		if len(list) != 1 {
			t.Errorf("after %s --description %q: %d alerts, want 1", name, step.value, len(list))
		} else if got := list[0].DescriptionText; got != step.want {
			t.Errorf("after %s --description %q: description = %q, want %q", name, step.value, got, step.want)
		}
	}
}

func TestUnknownTimezoneRejected(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)

	_, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--timezone", "America/Seatle")
	if err == nil {
		t.Fatal("region set with unknown timezone: want error, got nil")
	}

	got, gerr := store.Regions().Get(context.Background(), 1)
	if gerr != nil {
		t.Fatalf("Get: %v", gerr)
	}
	// A freshly-synced, never-configured region has no timezone (""); the
	// assertion is that the rejected --timezone never overwrote it.
	if got.Timezone != "" {
		t.Errorf("Timezone = %q, want it still unconfigured (rejection must write nothing)", got.Timezone)
	}
}

func TestRegionSetUnknownIDErrors(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)

	_, _, err := cli(t, dbPath, "region", "set", "--id", "999", "--agency-id", "1", "--timezone", "UTC")
	if err == nil {
		t.Fatal("region set on an unknown id: want error, got nil")
	}

	if _, gerr := store.Regions().Get(context.Background(), 999); gerr == nil {
		t.Fatal("region 999 exists after a rejected `region set`; want it never inserted")
	}
}

func TestAlertListRegionZeroFiltersToThatRegion(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 0) // Tampa Bay
	seedRegion(t, store.Regions(), 1)
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "0", "--agency-id", "40", "--timezone", "UTC"); err != nil {
		t.Fatalf("region set 0: %v", err)
	}
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "40", "--timezone", "UTC"); err != nil {
		t.Fatalf("region set 1: %v", err)
	}

	if _, _, err := cli(t, dbPath, "alert", "create", "--region", "0", "--header", "Region0Alert", "--start", "2026-08-15T14:00:00Z"); err != nil {
		t.Fatalf("alert create region 0: %v", err)
	}
	if _, _, err := cli(t, dbPath, "alert", "create", "--region", "1", "--header", "Region1Alert", "--start", "2026-08-15T14:00:00Z"); err != nil {
		t.Fatalf("alert create region 1: %v", err)
	}

	stdout, _, err := cli(t, dbPath, "alert", "list", "--region", "0")
	if err != nil {
		t.Fatalf("alert list --region 0: %v", err)
	}
	if !strings.Contains(stdout, "Region0Alert") {
		t.Errorf("stdout = %q, want it to contain region 0's alert", stdout)
	}
	if strings.Contains(stdout, "Region1Alert") {
		t.Errorf("stdout = %q, want it to NOT contain region 1's alert", stdout)
	}
}

func TestTranslateThenEditWithholdsStaleTranslation(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "40", "--timezone", "UTC"); err != nil {
		t.Fatalf("region set: %v", err)
	}

	stdout, _, err := cli(t, dbPath, "alert", "create", "--region", "1", "--header", "Original", "--description", "Detour", "--start", "2026-08-15T14:00:00Z")
	if err != nil {
		t.Fatalf("alert create: %v", err)
	}
	idStr := strconv.FormatInt(parseCreatedID(t, stdout), 10)
	assertShowContains := func(when string, wants ...string) {
		t.Helper()
		shown, _, showErr := cli(t, dbPath, "alert", "show", idStr)
		if showErr != nil {
			t.Fatalf("alert show %s: %v", when, showErr)
		}
		for _, want := range wants {
			if !strings.Contains(shown, want) {
				t.Errorf("alert show %s = %q, want it to contain %q", when, shown, want)
			}
		}
	}

	if _, _, pubErr := cli(t, dbPath, "alert", "publish", idStr); pubErr != nil {
		t.Fatalf("alert publish: %v", pubErr)
	}
	if _, _, trErr := cli(t, dbPath, "alert", "translate", idStr, "--language", "es", "--header", "Original ES", "--description", "Detalle"); trErr != nil {
		t.Fatalf("alert translate: %v", trErr)
	}

	assertShowContains("before the English edit", "translation[es/header]: Original ES", "translation[es/description]: Detalle")

	ctx := context.Background()
	// A CLI translation is written by a person: provenance "edited", stamped.
	stored, err := store.Alerts().Get(ctx, mustParseID(t, idStr))
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range stored.Translations {
		if tr.Status != alerts.TranslationEdited || tr.TranslatedAt == nil {
			t.Errorf("CLI translation %s/%s provenance = %q %v, want edited with a time", tr.Language, tr.Field, tr.Status, tr.TranslatedAt)
		}
	}
	feed, err := store.Alerts().Feed(ctx, 1, "", false, alerts.FeedLimit)
	if err != nil {
		t.Fatalf("Feed: %v", err)
	}
	msg := alerts.BuildFeed(feed, alerts.FeedOptions{Now: time.Now()})
	if !hasTranslation(msg, "es") {
		t.Fatal("fresh es translation missing from feed before the English edit")
	}

	if _, _, editErr := cli(t, dbPath, "alert", "edit", idStr, "--header", "Updated"); editErr != nil {
		t.Fatalf("alert edit: %v", editErr)
	}

	feed2, err := store.Alerts().Feed(ctx, 1, "", false, alerts.FeedLimit)
	if err != nil {
		t.Fatalf("Feed: %v", err)
	}
	msg2 := alerts.BuildFeed(feed2, alerts.FeedOptions{Now: time.Now()})
	if hasTranslation(msg2, "es") {
		t.Fatal("stale es translation still present in feed after the English edit; want it withheld")
	}

	// Only the header changed, so only its translation is stale.
	assertShowContains("after the English edit", "translation[es/header]: (stale; withheld from the feed) Original ES", "translation[es/description]: Detalle")
}

func mustParseID(t *testing.T, s string) int64 {
	t.Helper()
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestEditNoTestSpellings exercises all five --test/--no-test spellings
// against a fixed starting IsTest value, reproducing the finding that
// `alert edit --no-test=false` inverted the flag. An earlier fix changed the
// branch to key off which flags were *visited* rather than their values
// (see TestEditTestFalseClearsTestFlag above), but computed
// `v := !*noTest` for the --no-test arm: --no-test=false (the standard Go
// spelling for "don't do what this flag does") made seen["no-test"] true and
// *noTest false, so v became true and a published, rider-visible alert
// edited with `alert edit ID --no-test=false --header "..."` silently
// vanished from the public feed. --no-test=false is now a no-op: there is
// no reading of "decline to unmark this as test" that means "mark it as
// test".
func TestEditNoTestSpellings(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		startIsTest bool
		flag        string
		wantIsTest  bool
	}{
		{"--test marks as test", false, "--test", true},
		{"--test=true marks as test", false, "--test=true", true},
		{"--test=false clears test", true, "--test=false", false},
		{"--no-test clears test", true, "--no-test", false},
		{"--no-test=true clears test", true, "--no-test=true", false},
		// This is the regression: --no-test=false must be a no-op, not an
		// inversion that sets IsTest to true.
		{"--no-test=false is a no-op (regression)", false, "--no-test=false", false},
		{"--no-test=false is a no-op even starting true", true, "--no-test=false", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dbPath, store := newDB(t)
			seedRegion(t, store.Regions(), 1)

			created, err := store.Alerts().Create(context.Background(), alerts.NewAlert{
				RegionID: 1, AgencyID: "40", HeaderText: "Alert",
				Cause: "UNKNOWN_CAUSE", Effect: "UNKNOWN_EFFECT", Severity: "WARNING",
				StartTime: time.Date(2026, 8, 15, 14, 0, 0, 0, time.UTC), IsTest: tt.startIsTest,
			}, time.Now())
			if err != nil {
				t.Fatalf("Create: %v", err)
			}

			if _, _, editErr := cli(t, dbPath, "alert", "edit", strconv.FormatInt(created.ID, 10), tt.flag); editErr != nil {
				t.Fatalf("alert edit %s: %v", tt.flag, editErr)
			}

			got, err := store.Alerts().Get(context.Background(), created.ID)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if got.IsTest != tt.wantIsTest {
				t.Errorf("after %s (starting IsTest=%t): IsTest = %t, want %t", tt.flag, tt.startIsTest, got.IsTest, tt.wantIsTest)
			}
		})
	}
}

// TestMigrateStatusDoesNotMigrate reproduces the finding that `run` migrated
// the database unconditionally before dispatch, so `migrate status` -- a
// read-only inspection command -- applied every pending migration and then
// reported "up to date": the opposite of the truth, having silently mutated
// the schema. Run against a database that has never been touched, this must
// report pending work and leave the schema untouched.
func TestMigrateStatusDoesNotMigrate(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "test.db")

	stdout, _, err := cli(t, dbPath, "migrate", "status")
	if err != nil {
		t.Fatalf("migrate status: %v", err)
	}
	if !strings.Contains(stdout, "pending") {
		t.Errorf("stdout = %q, want it to report pending migrations on a never-touched database", stdout)
	}
	if strings.Contains(stdout, "up to date") {
		t.Errorf("stdout = %q, want it to NOT report up to date -- migrate status must not migrate first", stdout)
	}

	store, err := sqlite.Open(dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	statuses, err := store.MigrationStatuses(context.Background())
	if err != nil {
		t.Fatalf("MigrationStatuses: %v", err)
	}
	pending := 0
	for _, s := range statuses {
		if s.Pending {
			pending++
		}
	}
	if pending == 0 {
		t.Error("pending migrations = 0 after `migrate status`, want > 0 (it must leave the schema untouched)")
	}
}

// TestMigrateUpStillMigrates guards against a fix that skips auto-migrate
// too broadly: every subcommand other than `migrate status` -- including
// `migrate up` itself -- must still run against a migrated schema.
func TestMigrateUpStillMigrates(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "test.db")

	stdout, _, err := cli(t, dbPath, "migrate", "up")
	if err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	if !strings.Contains(stdout, "up to date") {
		t.Errorf("stdout = %q, want it to report up to date after migrating", stdout)
	}

	statusOut, _, err := cli(t, dbPath, "migrate", "status")
	if err != nil {
		t.Fatalf("migrate status: %v", err)
	}
	if !strings.Contains(statusOut, "up to date") {
		t.Errorf("stdout = %q, want up to date after a prior `migrate up`", statusOut)
	}
}

// TestRegionSetRejectsEmptyAndLocalTimezone asserts that region set rejects
// "" and "Local" explicitly. Both make time.LoadLocation return a nil error,
// so neither was caught by the pre-existing LoadLocation check: "" would
// silently blank a configured timezone, and "Local" resolves to whatever zone
// the invoking machine happens to have -- exactly the machine-local
// dependence this design bans everywhere else.
func TestRegionSetRejectsEmptyAndLocalTimezone(t *testing.T) {
	t.Parallel()
	for _, tz := range []string{"", "Local"} {
		t.Run(fmt.Sprintf("%q", tz), func(t *testing.T) {
			t.Parallel()
			dbPath, store := newDB(t)
			seedRegion(t, store.Regions(), 1)
			// Configure a zone first: a fresh region is already "", so asserting
			// it stays "" could not catch a rejected value that was written anyway.
			if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--timezone", "America/Los_Angeles"); err != nil {
				t.Fatalf("region set: %v", err)
			}

			if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--timezone", tz); err == nil {
				t.Fatalf("region set --timezone %q: want error, got nil", tz)
			}

			got, err := store.Regions().Get(context.Background(), 1)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if got.Timezone != "America/Los_Angeles" {
				t.Errorf("Timezone = %q, want unchanged %q (rejection must write nothing)", got.Timezone, "America/Los_Angeles")
			}
		})
	}
}

// TestRegionSetRejectsBlankAgencyID asserts that a whitespace-only
// --agency-id writes nothing, while "" still clears the default.
func TestRegionSetRejectsBlankAgencyID(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	assertAgency := func(want string) {
		t.Helper()
		got, err := store.Regions().Get(context.Background(), 1)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.DefaultAgencyID != want {
			t.Errorf("DefaultAgencyID = %q, want %q", got.DefaultAgencyID, want)
		}
	}
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "40"); err != nil {
		t.Fatalf("region set: %v", err)
	}

	_, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", " \t")
	if err == nil || !strings.Contains(err.Error(), "--agency-id") {
		t.Errorf("region set --agency-id blank: error = %v, want one naming --agency-id", err)
	}
	assertAgency("40")

	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", ""); err != nil {
		t.Fatalf("region set --agency-id \"\": %v", err)
	}
	assertAgency("")
}

// erroringRegionRepo satisfies regions.Repository but fails every Get with
// something other than regions.ErrNotFound, letting a test exercise
// alertShow's "surface anything else" branch without needing a genuinely
// corrupt database.
type erroringRegionRepo struct {
	regions.Repository
}

var errRegionLookupBroken = errors.New("regions: simulated corrupt row")

func (erroringRegionRepo) Get(context.Context, int64) (regions.Region, error) {
	return regions.Region{}, errRegionLookupBroken
}

// notFoundRegionRepo satisfies regions.Repository but always reports
// regions.ErrNotFound, for asserting the other side of the same branch: a
// genuinely missing region is still tolerated.
type notFoundRegionRepo struct {
	regions.Repository
}

func (notFoundRegionRepo) Get(context.Context, int64) (regions.Region, error) {
	return regions.Region{}, regions.ErrNotFound
}

type fakeAlertShowStore struct {
	alertsRepo  alerts.Repository
	regionsRepo regions.Repository
}

func (f fakeAlertShowStore) Alerts() alerts.Repository   { return f.alertsRepo }
func (f fakeAlertShowStore) Regions() regions.Repository { return f.regionsRepo }

// TestAlertShowSurfacesNonNotFoundRegionError reproduces the finding that
// alertShow treated every region lookup failure -- a corrupt database, a
// cancelled context, not just a missing region -- identically: print the
// alert in UTC and exit 0. Anything other than regions.ErrNotFound must be
// surfaced, not swallowed.
func TestAlertShowSurfacesNonNotFoundRegionError(t *testing.T) {
	t.Parallel()
	_, store := newDB(t)
	seedRegion(t, store.Regions(), 1)

	created, err := store.Alerts().Create(context.Background(), alerts.NewAlert{
		RegionID: 1, AgencyID: "40", HeaderText: "H",
		Cause: "UNKNOWN_CAUSE", Effect: "UNKNOWN_EFFECT", Severity: "WARNING",
		StartTime: time.Date(2026, 8, 15, 14, 0, 0, 0, time.UTC),
	}, time.Now())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	fake := fakeAlertShowStore{alertsRepo: store.Alerts(), regionsRepo: erroringRegionRepo{}}

	var stdout bytes.Buffer
	err = alertShow(context.Background(), &stdout, fake, []string{strconv.FormatInt(created.ID, 10)})
	if err == nil {
		t.Fatal("alertShow with a non-ErrNotFound region lookup error: want error, got nil")
	}
	if !errors.Is(err, errRegionLookupBroken) {
		t.Errorf("error = %v, want it to wrap the underlying region lookup error", err)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want nothing written (exit 0 with UTC output would hide the real failure)", stdout.String())
	}
}

// TestAlertShowToleratesUnknownRegion is the other side of the same branch:
// a genuinely missing region must still degrade to UTC-only output rather
// than becoming an error.
func TestAlertShowToleratesUnknownRegion(t *testing.T) {
	t.Parallel()
	_, store := newDB(t)
	seedRegion(t, store.Regions(), 1)

	created, err := store.Alerts().Create(context.Background(), alerts.NewAlert{
		RegionID: 1, AgencyID: "40", HeaderText: "H",
		Cause: "UNKNOWN_CAUSE", Effect: "UNKNOWN_EFFECT", Severity: "WARNING",
		StartTime: time.Date(2026, 8, 15, 14, 0, 0, 0, time.UTC),
	}, time.Now())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	fake := fakeAlertShowStore{alertsRepo: store.Alerts(), regionsRepo: notFoundRegionRepo{}}

	var stdout bytes.Buffer
	if err := alertShow(context.Background(), &stdout, fake, []string{strconv.FormatInt(created.ID, 10)}); err != nil {
		t.Fatalf("alertShow with an unknown region: %v, want no error", err)
	}
	if !strings.Contains(stdout.String(), "id: ") {
		t.Errorf("stdout = %q, want the alert printed despite the missing region", stdout.String())
	}
}

// TestParseInstantWrapsUnderlyingError reproduces the finding that
// parseInstant checked time.Parse's error but never wrapped it, so a
// truncated offset and an out-of-range month produced the identical generic
// message -- indistinguishable to whoever is debugging a rejected --start.
func TestParseInstantWrapsUnderlyingError(t *testing.T) {
	t.Parallel()
	reg := regions.Region{ID: 1, Timezone: "America/Los_Angeles"}

	_, truncatedErr := parseInstant("2026-08-15T14:00:00-07:0", reg)
	_, monthErr := parseInstant("2026-13-15T14:00:00-07:00", reg)

	if truncatedErr == nil || monthErr == nil {
		t.Fatalf("want both malformed inputs to fail; got %v / %v", truncatedErr, monthErr)
	}
	if truncatedErr.Error() == monthErr.Error() {
		t.Errorf("truncated-offset and out-of-range-month errors are identical (%q); want the underlying time.Parse detail wrapped in with %%w so they're distinguishable", truncatedErr.Error())
	}
	for _, err := range []error{truncatedErr, monthErr} {
		if !strings.Contains(err.Error(), "RFC 3339") {
			t.Errorf("error = %q, want it to still mention the RFC 3339 guidance", err.Error())
		}
		if !strings.Contains(err.Error(), "America/Los_Angeles") {
			t.Errorf("error = %q, want it to still mention the region's configured timezone", err.Error())
		}
	}
}

// A region with no timezone used to render as "region 16 is configured as
// :" -- a sentence that stops mid-clause. It now says the region has no
// configured timezone, matching the admin API's wording.
func TestParseInstantNamesUnconfiguredZone(t *testing.T) {
	t.Parallel()
	_, err := parseInstant("2026-08-15T14:00:00", regions.Region{ID: 16})
	if err == nil {
		t.Fatal("naive instant: want error, got nil")
	}
	if !strings.Contains(err.Error(), "region 16 has no configured timezone") {
		t.Errorf("error = %q, want it to say region 16 has no configured timezone", err.Error())
	}
	if strings.Contains(err.Error(), "configured as") {
		t.Errorf("error = %q, want no \"configured as\" clause for an empty zone", err.Error())
	}
}

// region list spells an unconfigured timezone out rather than printing a bare
// "tz=", and still prints a configured one as-is.
func TestRegionList_ShowsUnconfiguredTimezone(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	seedRegion(t, store.Regions(), 2)
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "2", "--timezone", "America/Los_Angeles"); err != nil {
		t.Fatalf("region set 2: %v", err)
	}

	stdout, _, err := cli(t, dbPath, "region", "list")
	if err != nil {
		t.Fatalf("region list: %v", err)
	}
	if !strings.Contains(stdout, "tz=(not configured)") {
		t.Errorf("region list = %q, want tz=(not configured) for region 1", stdout)
	}
	if strings.Contains(stdout, "tz=\t") {
		t.Errorf("region list = %q, want no bare tz= field", stdout)
	}
	if !strings.Contains(stdout, "tz=America/Los_Angeles") {
		t.Errorf("region list = %q, want region 2's configured zone", stdout)
	}
}

// The CLI prints a status word, never the key: `region list` output routinely
// ends up pasted into issues and chat.
func TestRegionSet_OBAAPIKeyIsNeverPrinted(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)

	const secret = "SENTINEL-CLI-KEY"
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--oba-api-key", secret); err != nil {
		t.Fatalf("region set: %v", err)
	}

	stdout, _, err := cli(t, dbPath, "region", "list")
	if err != nil {
		t.Fatalf("region list: %v", err)
	}
	if strings.Contains(stdout, secret) {
		t.Fatalf("region list printed the key: %q", stdout)
	}
	if !strings.Contains(stdout, "oba-key=own key") {
		t.Errorf("region list = %q, want it to report the key as configured", stdout)
	}

	got, err := store.Regions().Get(context.Background(), 1)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.OBAAPIKey != secret {
		t.Errorf("stored OBAAPIKey = %q, want %q", got.OBAAPIKey, secret)
	}
}

// A padded key is stored trimmed, and a whitespace-only key is refused without
// touching the stored key.
func TestRegionSet_OBAAPIKeyIsTrimmedAndNotBlank(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)

	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--oba-api-key", " abc123\n"); err != nil {
		t.Fatalf("region set: %v", err)
	}
	_, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--oba-api-key", " \t")
	if err == nil || !strings.Contains(err.Error(), "--oba-api-key") {
		t.Errorf("region set --oba-api-key blank: error = %v, want one naming --oba-api-key", err)
	}

	got, err := store.Regions().Get(context.Background(), 1)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.OBAAPIKey != "abc123" {
		t.Errorf("OBAAPIKey = %q, want the trimmed abc123, untouched by the blank set", got.OBAAPIKey)
	}
}

// An explicit empty value clears the key and restores the process-default
// fallback. This is why the flag is read through visitedFlags rather than by
// testing for the empty string.
func TestRegionSet_EmptyOBAAPIKeyClears(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)

	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--oba-api-key", "clear-me"); err != nil {
		t.Fatalf("region set: %v", err)
	}
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--oba-api-key", ""); err != nil {
		t.Fatalf("region set (clear): %v", err)
	}

	got, err := store.Regions().Get(context.Background(), 1)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.OBAAPIKey != "" {
		t.Errorf("OBAAPIKey = %q, want empty after an explicit clear", got.OBAAPIKey)
	}

	stdout, _, err := cli(t, dbPath, "region", "list")
	if err != nil {
		t.Fatalf("region list: %v", err)
	}
	if !strings.Contains(stdout, "oba-key=none (may inherit server default)") {
		t.Errorf("region list = %q, want it to report the key as not configured", stdout)
	}
}

// An omitted flag leaves the key alone. Without this, setting an agency id
// silently destroys the region's vehicle search.
func TestRegionSet_PreservesKeyWhenFlagOmitted(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)

	// Set agency and timezone together first, away from their zero values
	// (seedRegion leaves both "", so a --oba-api-key-only set afterwards
	// could not tell "preserved" from "reset to zero value" -- only a prior
	// non-empty value on both fields can catch that regression).
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "7", "--timezone", "America/Los_Angeles"); err != nil {
		t.Fatalf("region set (agency+timezone): %v", err)
	}

	const secret = "keep-me"
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--oba-api-key", secret); err != nil {
		t.Fatalf("region set (key): %v", err)
	}

	got, err := store.Regions().Get(context.Background(), 1)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.OBAAPIKey != secret {
		t.Errorf("OBAAPIKey = %q, want %q", got.OBAAPIKey, secret)
	}
	if got.DefaultAgencyID != "7" {
		t.Errorf("DefaultAgencyID = %q, want 7 -- an unrelated edit reset it", got.DefaultAgencyID)
	}
	if got.Timezone != "America/Los_Angeles" {
		t.Errorf("Timezone = %q, want America/Los_Angeles -- an unrelated edit reset it", got.Timezone)
	}

	if _, _, err = cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "8", "--timezone", "America/New_York"); err != nil {
		t.Fatalf("region set (agency+timezone, key omitted): %v", err)
	}

	got, err = store.Regions().Get(context.Background(), 1)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.OBAAPIKey != secret {
		t.Errorf("OBAAPIKey = %q, want %q -- an unrelated edit reset it", got.OBAAPIKey, secret)
	}
	if got.DefaultAgencyID != "8" {
		t.Errorf("DefaultAgencyID = %q, want 8", got.DefaultAgencyID)
	}
	if got.Timezone != "America/New_York" {
		t.Errorf("Timezone = %q, want America/New_York", got.Timezone)
	}
}

func TestRegionSet_ReadsKeyFromStdin(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)

	if _, _, err := cliStdin(t, strings.NewReader("from-stdin\n"), dbPath, "region", "set", "--id", "1", "--oba-api-key-stdin"); err != nil {
		t.Fatalf("region set: %v", err)
	}
	got, err := store.Regions().Get(context.Background(), 1)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.OBAAPIKey != "from-stdin" {
		t.Errorf("OBAAPIKey = %q, want from-stdin", got.OBAAPIKey)
	}

	if _, _, err = cliStdin(t, strings.NewReader("  \n"), dbPath, "region", "set", "--id", "1", "--oba-api-key-stdin"); err == nil {
		t.Error("whitespace-only stdin succeeded, want an error")
	}
	if _, _, err = cliStdin(t, strings.NewReader("\n"), dbPath, "region", "set", "--id", "1", "--oba-api-key-stdin"); err == nil {
		t.Error("empty stdin succeeded, want an error")
	}
	if _, _, err = cliStdin(t, strings.NewReader("x"), dbPath, "region", "set", "--id", "1", "--oba-api-key", "y", "--oba-api-key-stdin"); err == nil {
		t.Error("both key flags succeeded, want an error")
	}
	got, err = store.Regions().Get(context.Background(), 1)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.OBAAPIKey != "from-stdin" {
		t.Errorf("OBAAPIKey = %q after rejected sets, want from-stdin", got.OBAAPIKey)
	}
}

// The centroid comes from the directory, so a region seeded without bounds
// shows an em dash rather than 0,0.
func TestRegionList_ShowsCentroid(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	if err := store.Regions().UpsertFromDirectory(context.Background(), []regions.Region{
		{ID: 1, Name: "Puget Sound", OBABaseURL: "https://puget.example/", Active: true,
			Centroid: &regions.LatLon{Lat: 47.7528, Lon: -122.4924}},
		{ID: 2, Name: "Unsynced", OBABaseURL: "https://bare.example/", Active: true},
	}, time.Now()); err != nil {
		t.Fatalf("seed: %v", err)
	}

	stdout, _, err := cli(t, dbPath, "region", "list")
	if err != nil {
		t.Fatalf("region list: %v", err)
	}
	if !strings.Contains(stdout, "centroid=47.7528,-122.4924") {
		t.Errorf("region list = %q, want region 1's centroid", stdout)
	}
	if !strings.Contains(stdout, "centroid=—") {
		t.Errorf("region list = %q, want an em dash for the unsynced region", stdout)
	}
}

// TestAlertPushEnqueuesAndLists covers `alert push` end to end -- the
// preconditions it inherits from alertpush.Enqueuer (published, in-flight,
// audience) and the row `alert pushes` reads back. Nothing is sent: the CLI
// only writes the queued row the server's dispatcher claims.
func TestAlertPushEnqueuesAndLists(t *testing.T) {
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	ctx := context.Background()
	if err := store.PushRegs().Upsert(ctx, pushreg.Upsert{RegionID: 1, Token: "tok", OperatingSystem: pushreg.OSIOS}, time.Now()); err != nil {
		t.Fatal(err)
	}
	out, _, err := cli(t, dbPath, "alert", "create", "--region", "1", "--agency-id", "1", "--header", "Hdr", "--start", "2026-01-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	id := parseCreatedID(t, out)
	idArg := strconv.FormatInt(id, 10)

	if emptyOut, _, listErr := cli(t, dbPath, "alert", "pushes", idArg); listErr != nil || !strings.Contains(emptyOut, "no pushes") {
		t.Fatalf("pushes before any push: out %q err %v", emptyOut, listErr)
	}
	cliErrContains(t, dbPath, "not found", "alert", "pushes", "999")
	cliErrContains(t, dbPath, "not published", "alert", "push", idArg)

	if _, _, pubErr := cli(t, dbPath, "alert", "publish", idArg); pubErr != nil {
		t.Fatal(pubErr)
	}
	out, _, err = cli(t, dbPath, "alert", "push", idArg)
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	if !strings.HasPrefix(out, "queued push 1 for alert") || !strings.Contains(out, "audience all") {
		t.Errorf("stdout = %q", out)
	}
	cliErrContains(t, dbPath, "already queued", "alert", "push", idArg)
	// The in-flight check must run before the audience check.
	cliErrContains(t, dbPath, "already queued", "alert", "push", idArg, "--audience", "test")

	out, _, err = cli(t, dbPath, "alert", "pushes", idArg)
	if err != nil {
		t.Fatalf("pushes: %v", err)
	}
	if !strings.Contains(out, "queued") || !strings.Contains(out, "all") {
		t.Errorf("pushes stdout = %q", out)
	}
	cliErrContains(t, dbPath, "not found", "alert", "push", "999")
	// The audience must be rejected on its own terms: a push is in flight
	// here, so a bare "err != nil" would pass even if an unknown value were
	// silently coerced to "all".
	cliErrContains(t, dbPath, "audience must be", "alert", "push", idArg, "--audience", "everyone")
}

// TestAlertTranslateRejectsEnglish pins that --language en (in any case) is a
// clear usage error. The schema refuses an "en" translation row, and before
// this check the CLI surfaced the raw CHECK constraint failure. The check runs
// before the alert is looked up, so no alert is needed.
func TestAlertTranslateRejectsEnglish(t *testing.T) {
	t.Parallel()
	dbPath, _ := newDB(t)
	for _, lang := range []string{"en", "EN", " en "} {
		cliErrContains(t, dbPath, "non-English", "alert", "translate", "1", "--language", lang, "--header", "Hello")
	}
}

// TestAlertTranslateSavesBothFieldsOrNeither makes the description write fail
// and checks that the header written before it is not kept.
func TestAlertTranslateSavesBothFieldsOrNeither(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	stdout, _, err := cli(t, dbPath, "alert", "create", "--region", "1", "--header", "Original", "--description", "Detour",
		"--agency-id", "40", "--start", "2026-08-15T14:00:00Z")
	if err != nil {
		t.Fatalf("alert create: %v", err)
	}
	id := parseCreatedID(t, stdout)

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err = db.ExecContext(ctx, `CREATE TRIGGER fail_description BEFORE INSERT ON alert_translations WHEN NEW.field='description' BEGIN SELECT RAISE(ABORT,'simulated write failure'); END`); err != nil {
		t.Fatalf("CREATE TRIGGER: %v", err)
	}

	cliErrContains(t, dbPath, "simulated write failure", "alert", "translate", strconv.FormatInt(id, 10),
		"--language", "es", "--header", "Original ES", "--description", "Detalle")

	got, err := store.Alerts().Get(ctx, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(got.Translations) != 0 {
		t.Errorf("translations = %+v, want none after a failed save", got.Translations)
	}
}

// TestSubcommandsRejectTrailingPositionalArgs ensures Go's flag.Parse stopping
// at the first non-flag token never silently drops a typo (like `test` or
// `force` missing `--`) or extra id argument across any subcommand.
func TestSubcommandsRejectTrailingPositionalArgs(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	if _, _, err := cli(t, dbPath, "region", "set", "--id", "1", "--agency-id", "40", "--timezone", "UTC"); err != nil {
		t.Fatalf("region set: %v", err)
	}

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"region list", []string{"region", "list", "extra"}, `unexpected argument "extra"`},
		{"region sync", []string{"region", "sync", "extra"}, `unexpected argument "extra"`},
		{"region inspect", []string{"region", "inspect", "extra"}, `unexpected argument "extra"`},
		{"region set", []string{"region", "set", "--id", "1", "extra"}, `unexpected argument "extra"`},
		{"alert create", []string{"alert", "create", "--region", "1", "--header", "H", "--start", "2026-08-15T14:00:00Z", "test"}, `unexpected argument "test"`},
		{"alert list", []string{"alert", "list", "--all", "extra"}, `unexpected argument "extra"`},
		{"alert show", []string{"alert", "show", "1", "2"}, `unexpected argument "2"`},
		{"alert edit", []string{"alert", "edit", "1", "--header", "H", "extra"}, `unexpected argument "extra"`},
		{"alert publish", []string{"alert", "publish", "1", "2"}, `unexpected argument "2"`},
		{"alert unpublish", []string{"alert", "unpublish", "1", "2"}, `unexpected argument "2"`},
		{"alert delete", []string{"alert", "delete", "1", "2"}, `unexpected argument "2"`},
		{"alert translate", []string{"alert", "translate", "1", "--language", "es", "--header", "H", "extra"}, `unexpected argument "extra"`},
		{"alert push", []string{"alert", "push", "1", "test"}, `unexpected argument "test"`},
		{"alert pushes", []string{"alert", "pushes", "1", "2"}, `unexpected argument "2"`},
		{"study create", []string{"study", "create", "--region", "1", "--name", "S", "extra"}, `unexpected argument "extra"`},
		{"study list", []string{"study", "list", "--region", "1", "extra"}, `unexpected argument "extra"`},
		{"survey create", []string{"survey", "create", "--study", "1", "--file", "-", "extra"}, `unexpected argument "extra"`},
		{"survey list", []string{"survey", "list", "--region", "1", "extra"}, `unexpected argument "extra"`},
		{"survey show", []string{"survey", "show", "1", "2"}, `unexpected argument "2"`},
		{"survey edit", []string{"survey", "edit", "1", "--file", "-", "extra"}, `unexpected argument "extra"`},
		{"survey delete", []string{"survey", "delete", "1", "force"}, `unexpected argument "force"`},
		{"survey responses", []string{"survey", "responses", "1", "2"}, `unexpected argument "2"`},
		{"migrate up", []string{"migrate", "up", "extra"}, `unexpected argument "extra"`},
		{"migrate status", []string{"migrate", "status", "extra"}, `unexpected argument "extra"`},
		{"sequence show", []string{"sequence", "show", "extra"}, `unexpected argument "extra"`},
		{"sequence bump", []string{"sequence", "bump", "--min", "10", "extra"}, `unexpected argument "extra"`},
		{"user create", []string{"user", "create", "--username", "alice", "extra"}, `unexpected argument "extra"`},
		{"user passwd", []string{"user", "passwd", "--username", "alice", "extra"}, `unexpected argument "extra"`},
		{"user list", []string{"user", "list", "extra"}, `unexpected argument "extra"`},
		{"user delete", []string{"user", "delete", "--username", "alice", "force"}, `unexpected argument "force"`},
		{"user sessions", []string{"user", "sessions", "extra"}, `unexpected argument "extra"`},
		{"user revoke", []string{"user", "revoke", "--username", "alice", "extra"}, `unexpected argument "extra"`},
		{"key create", []string{"key", "create", "--region", "1", "--name", "k", "extra"}, `unexpected argument "extra"`},
		{"key list", []string{"key", "list", "--region", "1", "extra"}, `unexpected argument "extra"`},
		{"key revoke", []string{"key", "revoke", "--region", "1", "--id", "1", "extra"}, `unexpected argument "extra"`},
		{"principal create", []string{"principal", "create", "--name", "p", "extra"}, `unexpected argument "extra"`},
		{"principal list", []string{"principal", "list", "extra"}, `unexpected argument "extra"`},
		{"principal revoke", []string{"principal", "revoke", "--id", "1", "extra"}, `unexpected argument "extra"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cliErrContains(t, dbPath, tc.want, tc.args...)
		})
	}
	assertNoAlerts(t, store, 1)
}

// TestAlertPushErrorsIncludeCommandPrefix pins that flag-parse and trailing-arg
// errors both start with `alert push:` (once, never unprefixed and never doubled).
func TestAlertPushErrorsIncludeCommandPrefix(t *testing.T) {
	t.Parallel()
	dbPath, _ := newDB(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"alert", "push", "1", "--bogus"}, "alert push: flag provided but not defined"},
		{[]string{"alert", "push", "1", "test"}, `alert push: unexpected argument "test"`},
		{[]string{"alert", "push", "1", "--audience", "test", "extra"}, `alert push: unexpected argument "extra"`},
	} {
		_, _, err := cli(t, dbPath, tc.args...)
		if err == nil {
			t.Fatalf("%v: want error, got nil", tc.args)
		}
		if !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%v err = %q, want prefix %q", tc.args, err.Error(), tc.want)
		}
	}
}

func TestSubcommandsSupportHelp(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)

	cases := []struct {
		name      string
		args      []string
		usageName string
		wantFlag  string
	}{
		{"region set", []string{"region", "set", "--help"}, "region set", "-timezone"},
		{"alert create", []string{"alert", "create", "-h"}, "alert create", "-header"},
		{"alert list", []string{"alert", "list", "--help"}, "alert list", "-all"},
		{"alert edit before id", []string{"alert", "edit", "--help"}, "alert edit", "-no-end"},
		{"alert edit --h before id", []string{"alert", "edit", "--h"}, "alert edit", "-no-end"},
		{"alert edit after id", []string{"alert", "edit", "1", "-h"}, "alert edit", "-no-test"},
		{"alert translate before id", []string{"alert", "translate", "-h"}, "alert translate", "-language"},
		{"alert translate after id", []string{"alert", "translate", "1", "--help"}, "alert translate", "-description"},
		{"alert push before id", []string{"alert", "push", "--help"}, "alert push", "-audience"},
		{"alert push after id", []string{"alert", "push", "1", "-h"}, "alert push", "-audience"},
		{"study create", []string{"study", "create", "-h"}, "study create", "-description"},
		{"study list", []string{"study", "list", "--help"}, "study list", "-region"},
		{"survey create", []string{"survey", "create", "--help"}, "survey create", "-study"},
		{"survey list", []string{"survey", "list", "-h"}, "survey list", "-region"},
		{"survey edit before id", []string{"survey", "edit", "--help"}, "survey edit", "-file"},
		{"survey edit after id", []string{"survey", "edit", "1", "-h"}, "survey edit", "-file"},
		{"survey delete before id", []string{"survey", "delete", "-h"}, "survey delete", "-force"},
		{"survey delete after id", []string{"survey", "delete", "1", "--help"}, "survey delete", "-force"},
		{"ghostbus export", []string{"ghostbus", "export", "--help"}, "ghostbus export", "-since"},
		{"import", []string{"import", "--help"}, "import", "-dry-run"},
		{"region inspect", []string{"region", "inspect", "--help"}, "region inspect", "-expect-region"},
		{"sequence show", []string{"sequence", "show", "-h"}, "sequence show", ""},
		{"sequence bump", []string{"sequence", "bump", "--help"}, "sequence bump", "-min"},
		{"user create", []string{"user", "create", "--help"}, "user create", "-password-stdin"},
		{"user passwd", []string{"user", "passwd", "-h"}, "user passwd", "-username"},
		{"user list", []string{"user", "list", "--help"}, "user list", ""},
		{"user delete", []string{"user", "delete", "--help"}, "user delete", "-force"},
		{"user sessions", []string{"user", "sessions", "-h"}, "user sessions", "-username"},
		{"user revoke", []string{"user", "revoke", "--help"}, "user revoke", "-session"},
		{"key create", []string{"key", "create", "--help"}, "key create", "-scope"},
		{"key list", []string{"key", "list", "-h"}, "key list", "-minted-by-principal"},
		{"key revoke", []string{"key", "revoke", "--help"}, "key revoke", "-id"},
		{"principal create", []string{"principal", "create", "-h"}, "principal create", "-name"},
		{"principal list", []string{"principal", "list", "--help"}, "principal list", ""},
		{"principal revoke", []string{"principal", "revoke", "--help"}, "principal revoke", "-keep-keys"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := cli(t, dbPath, tc.args...)
			if err != nil {
				t.Fatalf("%v: err = %v, want nil", tc.args, err)
			}
			if stderr != "" {
				t.Errorf("%v: stderr = %q, want empty", tc.args, stderr)
			}
			wantHeader := "Usage of " + tc.usageName + ":"
			if !strings.Contains(stdout, wantHeader) {
				t.Errorf("%v: stdout = %q, want %q", tc.args, stdout, wantHeader)
			}
			if tc.wantFlag != "" && !strings.Contains(stdout, tc.wantFlag) {
				t.Errorf("%v: stdout = %q, want flag %q", tc.args, stdout, tc.wantFlag)
			}
		})
	}
	assertNoAlerts(t, store, 1)
}

func TestRegionList_StripsControlChars(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	if err := store.Regions().UpsertFromDirectory(context.Background(), []regions.Region{{
		ID: 1, Name: "Pu\x1b[2J\u009b\u202eget Sound", OBABaseURL: "https://example.org/", Active: true,
	}}, time.Now()); err != nil {
		t.Fatalf("seed region: %v", err)
	}
	stdout, _, err := cli(t, dbPath, "region", "list")
	if err != nil {
		t.Fatalf("region list: %v", err)
	}
	for _, r := range []rune{0x1b, 0x9b, 0x202e} {
		if strings.ContainsRune(stdout, r) {
			t.Errorf("region list output kept unsafe rune %U: %q", r, stdout)
		}
	}
	if !strings.Contains(stdout, "Pu[2Jget Sound") {
		t.Errorf("region list output = %q, want sanitized name", stdout)
	}
}

func TestRegionSet_ConcurrentDisjointPreservesAllFields(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 1)

	const rounds = 10
	for round := range rounds {
		wantAgency := fmt.Sprintf("ag-%d", round)
		wantTZ := "America/Denver"
		if round%2 == 1 {
			wantTZ = "America/New_York"
		}
		wantKey := fmt.Sprintf("key-%d", round)
		invocations := [][]string{
			{"region", "set", "--id", "1", "--agency-id", wantAgency},
			{"region", "set", "--id", "1", "--timezone", wantTZ},
			{"region", "set", "--id", "1", "--oba-api-key", wantKey},
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make([]error, len(invocations))
		for i, args := range invocations {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _, errs[i] = cli(t, dbPath, args...)
			}()
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d invocation %v: %v", round, invocations[i], err)
			}
		}
		got, err := store.Regions().Get(context.Background(), 1)
		if err != nil {
			t.Fatalf("round %d Get: %v", round, err)
		}
		if got.DefaultAgencyID != wantAgency || got.Timezone != wantTZ || got.OBAAPIKey != wantKey {
			t.Fatalf("round %d lost update: got=(agency=%q tz=%q key=%q), want=(%q %q %q)",
				round, got.DefaultAgencyID, got.Timezone, got.OBAAPIKey, wantAgency, wantTZ, wantKey)
		}
	}
}

func TestRegionInspectChecksDirectoryWithoutOpeningDatabase(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := fmt.Fprint(w, `{"code":200,"data":{"list":[
			{"id":7,"regionName":"Other","obaBaseUrl":"https://oba.example","active":false},
			{"id":0,"regionName":"Tampa Stage","obaBaseUrl":"https://oba-stage.example",
			 "sidecarBaseUrl":"https://stage-sidecar.example/api?fixture=value","active":true}
		]}}`)
		if err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	dbPath := filepath.Join(t.TempDir(), "sidecar.db")
	var stdout, stderr bytes.Buffer
	cmd := []string{"--db", dbPath, "--regions-url", srv.URL, "region", "inspect", "--expect-region", "0"}
	err := run(strings.NewReader(""), &stdout, &stderr, append(slices.Clone(cmd), "--expect-sidecar-host", "stage-sidecar.example"))
	if err != nil {
		t.Errorf("inspect: %v", err)
	}
	if got := stdout.String(); !strings.HasPrefix(got, "0\tTampa Stage") ||
		!strings.Contains(got, "oba=oba-stage.example") || !strings.Contains(got, "sidecar=stage-sidecar.example") ||
		strings.Contains(got, "fixture=value") {
		t.Errorf("unexpected directory summary: %q", got)
	}
	stdout.Reset()
	err = run(strings.NewReader(""), &stdout, &stderr, append(slices.Clone(cmd), "--expect-sidecar-host", "production-sidecar.example"))
	if err == nil || !strings.Contains(err.Error(), `expected Sidecar host "production-sidecar.example"`) {
		t.Errorf("inspect with production host returned %v, want mismatch", err)
	}
	err = run(strings.NewReader(""), &stdout, &stderr, []string{
		"--db", dbPath, "--regions-url", srv.URL, "region", "inspect", "--expect-region", "5",
	})
	if err == nil || !strings.Contains(err.Error(), "region 5 is missing") {
		t.Errorf("inspect with absent region returned %v, want missing region", err)
	}
	if got := stdout.String(); got != "" {
		t.Errorf("failed inspection printed a directory: %q", got)
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("inspect opened the local database: %v", err)
	}
}
