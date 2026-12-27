package sqlite_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/alarms"
	"github.com/OneBusAway/sidecar/internal/alertpush"
	"github.com/OneBusAway/sidecar/internal/alerts"
	"github.com/OneBusAway/sidecar/internal/deliveries"
	"github.com/OneBusAway/sidecar/internal/ghostbus"
	"github.com/OneBusAway/sidecar/internal/liveactivities"
	"github.com/OneBusAway/sidecar/internal/pushreg"
	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/store/sqlitetest"
	"github.com/OneBusAway/sidecar/internal/surveys"
)

func seedSnapshotRegion(t *testing.T, repo regions.Repository, base time.Time) {
	t.Helper()
	if err := repo.UpsertFromDirectory(context.Background(), []regions.Region{{
		ID:         1,
		Name:       "Puget Sound",
		OBABaseURL: "https://puget.example.org/",
		Language:   "en",
		Active:     true,
	}}, base); err != nil {
		t.Fatalf("seed region: %v", err)
	}
}

// TestGhostBusExportSnapshot_IgnoresConcurrentInserts proves ExportWindowSnapshot holds
// one WAL read snapshot across per-trip report counting and every subsequent
// page call: a report committed concurrently while paging is invisible to both
// counts and remaining pages, instead of landing in page 2 with count 0.
func TestGhostBusExportSnapshot_IgnoresConcurrentInserts(t *testing.T) {
	t.Parallel()
	store := sqlitetest.Open(t)
	base := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	seedSnapshotRegion(t, store.Regions(), base)

	ctx := context.Background()
	gb := store.GhostBus()
	for i := range 2 {
		if _, err := gb.Create(ctx, ghostbus.NewReport{
			RegionID:            1,
			PublicID:            fmt.Sprintf("gb-snap-%d", i),
			UserIdentifier:      fmt.Sprintf("user-%d", i),
			TripIdentifier:      "trip-1",
			ServiceDate:         base.UnixMilli(),
			WaitDurationMinutes: 10,
		}, base.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("seed report %d: %v", i, err)
		}
	}

	var snapshotIDs []string
	var snapshotCounts map[ghostbus.TripKey]int
	err := gb.ExportWindowSnapshot(ctx, 1, ghostbus.ExportWindow{}, func(counts map[ghostbus.TripKey]int, nextPage func(int64, int) ([]ghostbus.Report, error)) error {
		snapshotCounts = counts
		first, pageErr := nextPage(0, 1)
		if pageErr != nil {
			return pageErr
		}
		for _, r := range first {
			snapshotIDs = append(snapshotIDs, r.PublicID)
		}
		// Commit a concurrent report while the read transaction stays open.
		if _, createErr := gb.Create(ctx, ghostbus.NewReport{
			RegionID:            1,
			PublicID:            "gb-concurrent-late",
			UserIdentifier:      "user-late",
			TripIdentifier:      "trip-late",
			ServiceDate:         base.UnixMilli(),
			WaitDurationMinutes: 15,
		}, base.Add(time.Minute)); createErr != nil {
			return fmt.Errorf("concurrent create: %w", createErr)
		}
		rest, restErr := nextPage(first[len(first)-1].ID, 10)
		if restErr != nil {
			return restErr
		}
		for _, r := range rest {
			snapshotIDs = append(snapshotIDs, r.PublicID)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ExportWindowSnapshot: %v", err)
	}
	if len(snapshotIDs) != 2 {
		t.Fatalf("snapshot exported %v (%d rows), want exactly 2 pre-snapshot rows", snapshotIDs, len(snapshotIDs))
	}
	for _, id := range snapshotIDs {
		if id == "gb-concurrent-late" {
			t.Fatalf("post-snapshot report %q leaked into active ExportWindowSnapshot page", id)
		}
	}
	key1 := ghostbus.TripKey{TripIdentifier: "trip-1", ServiceDate: base.UnixMilli()}
	if snapshotCounts[key1] != 2 {
		t.Errorf("snapshotCounts[trip-1] = %d, want 2", snapshotCounts[key1])
	}
	after, err := gb.ListForExport(ctx, 1, ghostbus.ExportWindow{})
	if err != nil {
		t.Fatalf("ListForExport after snapshot: %v", err)
	}
	if len(after) != 3 {
		t.Fatalf("ListForExport after snapshot = %d rows, want 3", len(after))
	}
}

// TestSurveyExportResponsesSnapshot_IgnoresConcurrentInserts proves
// ExportResponsesSnapshot isolates multi-page response CSV reads from concurrent
// survey submissions.
func TestSurveyExportResponsesSnapshot_IgnoresConcurrentInserts(t *testing.T) {
	t.Parallel()
	store := sqlitetest.Open(t)
	base := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	seedSnapshotRegion(t, store.Regions(), base)

	ctx := context.Background()
	sr := store.Surveys()
	st, err := sr.CreateStudy(ctx, 1, "Study", "", base)
	if err != nil {
		t.Fatalf("CreateStudy: %v", err)
	}
	sv, err := sr.CreateSurvey(ctx, st.ID, surveys.Definition{
		Name: "Survey",
		Questions: []surveys.QuestionDefinition{
			{Content: surveys.Content{Type: surveys.TypeText, LabelText: "Q1"}},
		},
	}, base)
	if err != nil {
		t.Fatalf("CreateSurvey: %v", err)
	}
	for i := range 2 {
		if _, respErr := sr.CreateResponse(ctx, surveys.NewResponse{
			SurveyID:       sv.ID,
			PublicID:       fmt.Sprintf("resp-%d", i),
			UserIdentifier: fmt.Sprintf("u-%d", i),
			Answers: []surveys.Answer{{
				QuestionID: sv.Questions[0].ID, QuestionType: surveys.TypeText, QuestionLabel: "Q1", Answer: "ok",
			}},
		}, base.Add(time.Duration(i)*time.Second)); respErr != nil {
			t.Fatalf("CreateResponse %d: %v", i, respErr)
		}
	}

	var exported []string
	err = sr.ExportResponsesSnapshot(ctx, sv.ID, func(nextPage func(surveys.ResponseCursor, int) ([]surveys.Response, error)) error {
		first, pageErr := nextPage(surveys.ResponseCursor{}, 1)
		if pageErr != nil {
			return pageErr
		}
		for _, r := range first {
			exported = append(exported, r.PublicID)
		}
		if _, createErr := sr.CreateResponse(ctx, surveys.NewResponse{
			SurveyID:       sv.ID,
			PublicID:       "resp-late",
			UserIdentifier: "u-late",
			Answers: []surveys.Answer{{
				QuestionID: sv.Questions[0].ID, QuestionType: surveys.TypeText, QuestionLabel: "Q1", Answer: "late",
			}},
		}, base.Add(time.Minute)); createErr != nil {
			return fmt.Errorf("concurrent response: %w", createErr)
		}
		rest, restErr := nextPage(surveys.CursorAfter(first[len(first)-1]), 10)
		if restErr != nil {
			return restErr
		}
		for _, r := range rest {
			exported = append(exported, r.PublicID)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ExportResponsesSnapshot: %v", err)
	}
	if len(exported) != 2 {
		t.Fatalf("exported = %v, want 2 pre-snapshot responses", exported)
	}
}

// TestSnapshotPairedMethods verifies every paired *WithCount / SummaryInputs /
// CountAudiences / SnapshotWithActive / ListSurveysWithCounts SQLite method
// executes cleanly in a read-only tx and returns matching totals and rows.
func TestSnapshotPairedMethods(t *testing.T) {
	t.Parallel()
	store := sqlitetest.Open(t)
	base := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	seedSnapshotRegion(t, store.Regions(), base)
	ctx := context.Background()

	// Push registrations
	pr := store.PushRegs()
	testTrue := true
	desc := "QA phone"
	if err := pr.Upsert(ctx, pushreg.Upsert{RegionID: 1, Token: "t1", OperatingSystem: pushreg.OSIOS, TestDevice: &testTrue, Description: &desc}, base); err != nil {
		t.Fatal(err)
	}
	if err := pr.Upsert(ctx, pushreg.Upsert{RegionID: 1, Token: "t2", OperatingSystem: pushreg.OSAndroid}, base); err != nil {
		t.Fatal(err)
	}
	ac, err := pr.CountAudiences(ctx, 1)
	if err != nil || ac.All.Total != 2 || ac.Test.Total != 1 {
		t.Fatalf("CountAudiences = (%+v, %v), want All=2 Test=1", ac, err)
	}
	td, tdTotal, err := pr.ListTestDevicesWithCount(ctx, 1, 10, 0)
	if err != nil || tdTotal != 1 || len(td) != 1 || td[0].Token != "t1" {
		t.Fatalf("ListTestDevicesWithCount = (%v, %d, %v)", td, tdTotal, err)
	}

	// Live activities
	la := store.LiveActivities()
	if _, err = la.Upsert(ctx, liveactivities.NewLiveActivity{
		RegionID: 1, Token: "la-1", ActivityID: "act-1", PushToken: "pt-1",
		StopID: "1_1", RouteShortName: "8", TripHeadsign: "Downtown", ExpiresAt: base.Add(time.Hour),
	}, base); err != nil {
		t.Fatal(err)
	}
	page, err := la.SnapshotWithActive(ctx, 1, base, base.Add(-time.Minute), liveactivities.ActivePageRequest{Limit: 10})
	if err != nil || page.Snapshot.Active != 1 || len(page.Activities) != 1 {
		t.Fatalf("SnapshotWithActive = (%+v, %v)", page, err)
	}

	// Alarms
	al := store.Alarms()
	if _, err = al.Create(ctx, alarms.NewAlarm{
		RegionID: 1, Token: "al-1", APIVersion: 2, UserPushID: "u-1", OperatingSystem: "ios",
		StopID: "1_1", TripID: "1_t", SecondsBefore: 60, Message: "msg",
	}, 0, base); err != nil {
		t.Fatal(err)
	}
	alPage, alTotal, err := al.ListByRegionPageWithCount(ctx, 1, 0, 10, alarms.QueueFilter{})
	if err != nil || alTotal != 1 || len(alPage) != 1 {
		t.Fatalf("ListByRegionPageWithCount = (%d, %d, %v)", len(alPage), alTotal, err)
	}
	alOff, alOffTotal, err := al.ListByRegionOffsetWithCount(ctx, 1, 10, 0, true, alarms.QueueFilter{})
	if err != nil || alOffTotal != 1 || len(alOff) != 1 {
		t.Fatalf("ListByRegionOffsetWithCount = (%d, %d, %v)", len(alOff), alOffTotal, err)
	}

	// Surveys & responses
	sr := store.Surveys()
	st, err := sr.CreateStudy(ctx, 1, "Study", "", base)
	if err != nil {
		t.Fatal(err)
	}
	sv, err := sr.CreateSurvey(ctx, st.ID, surveys.Definition{
		Name: "Sv", Questions: []surveys.QuestionDefinition{{Content: surveys.Content{Type: surveys.TypeText, LabelText: "Q"}}},
	}, base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sr.CreateResponse(ctx, surveys.NewResponse{SurveyID: sv.ID, PublicID: "r1", UserIdentifier: "u1"}, base); err != nil {
		t.Fatal(err)
	}
	sw, err := sr.ListSurveysWithCounts(ctx, 1)
	if err != nil || len(sw) != 1 || sw[0].ResponseCount != 1 {
		t.Fatalf("ListSurveysWithCounts = (%+v, %v)", sw, err)
	}
	rPage, rTotal, err := sr.ListResponsesPageWithCount(ctx, sv.ID, surveys.ResponseCursor{}, 10)
	if err != nil || rTotal != 1 || len(rPage) != 1 {
		t.Fatalf("ListResponsesPageWithCount = (%d, %d, %v)", len(rPage), rTotal, err)
	}
	rOff, rOffTotal, err := sr.ListResponsesOffsetWithCount(ctx, sv.ID, 10, 0)
	if err != nil || rOffTotal != 1 || len(rOff) != 1 {
		t.Fatalf("ListResponsesOffsetWithCount = (%d, %d, %v)", len(rOff), rOffTotal, err)
	}

	// Alert pushes
	a, err := store.Alerts().Create(ctx, alerts.NewAlert{RegionID: 1, AgencyID: "1", HeaderText: "H", StartTime: base}, base)
	if err != nil {
		t.Fatal(err)
	}
	ap := store.AlertPushes()
	if _, err = ap.Create(ctx, alertpush.NewPush{
		AlertID: a.ID, RegionID: 1, Audience: alertpush.AudienceAll,
		Messages: alertpush.Messages{"en": {Title: "T", Body: "B"}},
	}, 0, base); err != nil {
		t.Fatal(err)
	}
	apList, apTotal, err := ap.ListByRegionWithCount(ctx, 1, 10, 0)
	if err != nil || apTotal != 1 || len(apList) != 1 {
		t.Fatalf("ListByRegionWithCount = (%d, %d, %v)", len(apList), apTotal, err)
	}

	// Deliveries
	dl := store.Deliveries()
	if err = dl.Record(ctx, []deliveries.Delivery{{
		RegionID: 1, Kind: deliveries.KindAlarm, Platform: deliveries.PlatformIOS,
		Status: deliveries.StatusFailed, ErrorMessage: "BadDeviceToken", TokenSuffix: "1234",
	}}, base); err != nil {
		t.Fatal(err)
	}
	in, err := dl.SummaryInputs(ctx, 1, base.Add(-time.Hour), base.Add(time.Hour), 5*time.Minute, 10, "")
	if err != nil || len(in.Counts) != 1 || len(in.Reasons) != 1 {
		t.Fatalf("SummaryInputs = (%+v, %v)", in, err)
	}
	dlList, dlTotal, err := dl.ListWithCount(ctx, deliveries.Filter{RegionID: 1}, 10, 0)
	if err != nil || dlTotal != 1 || len(dlList) != 1 {
		t.Fatalf("ListWithCount = (%d, %d, %v)", len(dlList), dlTotal, err)
	}
}
