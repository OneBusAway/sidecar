package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/alarms"
	"github.com/OneBusAway/sidecar/internal/alertpush"
	"github.com/OneBusAway/sidecar/internal/alerts"
	"github.com/OneBusAway/sidecar/internal/deliveries"
	"github.com/OneBusAway/sidecar/internal/ghostbus"
	"github.com/OneBusAway/sidecar/internal/liveactivities"
	"github.com/OneBusAway/sidecar/internal/pushreg"
	"github.com/OneBusAway/sidecar/internal/surveys"
)

type midExportGhostBus struct {
	ghostbus.Repository
	once sync.Once
	hook func()
}

func (g *midExportGhostBus) ExportSnapshot(ctx context.Context, regionID, since int64, fn func(map[ghostbus.TripKey]int, func(int64, int) ([]ghostbus.Report, error)) error) error {
	return g.Repository.ExportSnapshot(ctx, regionID, since, func(counts map[ghostbus.TripKey]int, nextPage func(int64, int) ([]ghostbus.Report, error)) error {
		return fn(counts, func(afterID int64, limit int) ([]ghostbus.Report, error) {
			if afterID > 0 && g.hook != nil {
				g.once.Do(g.hook)
			}
			return nextPage(afterID, limit)
		})
	})
}

// TestAdminGhostBus_CSVSnapshotIgnoresConcurrentInserts deterministically inserts
// a brand-new report for a brand-new trip between page 1 and page 2 of
// ghost_bus_reports.csv and proves the CSV export never emits it with
// trip_report_count = "0".
func TestAdminGhostBus_CSVSnapshotIgnoresConcurrentInserts(t *testing.T) {
	t.Parallel()
	var hook *midExportGhostBus
	f := newAdminFixtureWith(t, true, func(d *Deps) {
		d.AdminListCap = 1
		hook = &midExportGhostBus{Repository: d.GhostBus}
		d.GhostBus = hook
	})
	for i := range 2 {
		f.seedReportWith(t, regionPuget, fmt.Sprintf("pre-%d", i), testNow, func(in *ghostbus.NewReport) {
			in.TripIdentifier = "trip-pre"
			in.ServiceDate = testNow.UnixMilli()
		})
	}
	var insertErr error
	hook.hook = func() {
		_, insertErr = hook.Repository.Create(context.Background(), ghostbus.NewReport{
			RegionID:            regionPuget,
			PublicID:            "gb-mid-export",
			UserIdentifier:      "user-mid",
			TripIdentifier:      "trip-mid-export",
			ServiceDate:         testNow.UnixMilli(),
			WaitDurationMinutes: 15,
		}, testNow.Add(time.Minute))
	}

	rows := csvRows(t, f.do(http.MethodGet, "/api/admin/v1/regions/1/ghost_bus_reports.csv", ""))
	if insertErr != nil {
		t.Fatalf("concurrent report insert: %v", insertErr)
	}
	if len(rows) != 1+2 {
		t.Fatalf("csv rows = %d, want header + 2 pre-snapshot rows: %v", len(rows), rows)
	}
	col := -1
	for i, h := range rows[0] {
		if h == "trip_report_count" {
			col = i
		}
	}
	for _, r := range rows[1:] {
		if r[col] != "2" {
			t.Fatalf("trip_report_count = %q, want 2 on every row", r[col])
		}
	}
}

type midExportSurveys struct {
	surveys.Repository
	once sync.Once
	hook func()
}

func (s *midExportSurveys) ExportResponsesSnapshot(ctx context.Context, surveyID int64, fn func(func(surveys.ResponseCursor, int) ([]surveys.Response, error)) error) error {
	return s.Repository.ExportResponsesSnapshot(ctx, surveyID, func(nextPage func(surveys.ResponseCursor, int) ([]surveys.Response, error)) error {
		return fn(func(after surveys.ResponseCursor, limit int) ([]surveys.Response, error) {
			if after.Started() && s.hook != nil {
				s.once.Do(s.hook)
			}
			return nextPage(after, limit)
		})
	})
}

func TestAdminResponses_CSVSnapshotIgnoresConcurrentInserts(t *testing.T) {
	t.Parallel()
	var hook *midExportSurveys
	f := newAdminFixtureWith(t, true, func(d *Deps) {
		d.AdminListCap = 1
		hook = &midExportSurveys{Repository: d.Surveys}
		d.Surveys = hook
	})
	surveyID := f.seedSurveyWithResponses(t, regionPuget, []string{"first", "second"})
	sv, err := hook.Repository.GetSurvey(context.Background(), surveyID)
	if err != nil {
		t.Fatal(err)
	}
	var insertErr error
	hook.hook = func() {
		_, insertErr = hook.Repository.CreateResponse(context.Background(), surveys.NewResponse{
			SurveyID:       surveyID,
			PublicID:       "resp-mid-export",
			UserIdentifier: "user-mid",
			Answers: []surveys.Answer{{
				QuestionID: sv.Questions[0].ID, QuestionType: surveys.TypeText,
				QuestionLabel: sv.Questions[0].Content.LabelText, Answer: "third",
			}},
		}, testNow.Add(time.Minute))
	}

	rec := f.do(http.MethodGet, fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d/responses.csv", surveyID), "")
	if insertErr != nil {
		t.Fatalf("concurrent response insert: %v", insertErr)
	}
	rows := csvRows(t, rec)
	if len(rows) != 1+2 {
		t.Fatalf("csv rows = %d, want header + 2 pre-snapshot rows", len(rows))
	}
}

func TestAdminPushRegs_ConcurrentCountAndListNoSkew(t *testing.T) {
	t.Parallel()
	f := newAdminFixture(t)

	const totalOps = 50
	var errCount atomic.Int64
	errCh := make(chan string, totalOps*3)

	var writerDone atomic.Bool
	var wg sync.WaitGroup
	wg.Add(3)

	go func() {
		defer wg.Done()
		defer writerDone.Store(true)
		isTest := true
		desc := "QA"
		for i := range totalOps {
			if err := f.store.PushRegs().Upsert(context.Background(), pushreg.Upsert{
				RegionID:        regionPuget,
				Token:           fmt.Sprintf("tok-conc-%d", i),
				OperatingSystem: pushreg.OSIOS,
				TestDevice:      &isTest,
				Description:     &desc,
			}, testNow.Add(time.Duration(i)*time.Second)); err != nil {
				errCount.Add(1)
				errCh <- fmt.Sprintf("upsert %d: %v", i, err)
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		for !writerDone.Load() {
			rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/push_registrations/count", "")
			if rec.Code != http.StatusOK {
				errCount.Add(1)
				errCh <- fmt.Sprintf("count status = %d: %s", rec.Code, rec.Body.String())
				return
			}
			var body struct {
				Total   int64 `json:"total"`
				IOS     int64 `json:"ios"`
				Android int64 `json:"android"`
				Test    struct {
					Total   int64 `json:"total"`
					IOS     int64 `json:"ios"`
					Android int64 `json:"android"`
				} `json:"test"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				errCount.Add(1)
				errCh <- fmt.Sprintf("decode count: %v", err)
				return
			}
			if body.Test.Total > body.Total || body.Test.IOS > body.IOS || body.Test.Android > body.Android {
				errCount.Add(1)
				errCh <- fmt.Sprintf("count skew: %+v", body)
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		for !writerDone.Load() {
			rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/push_registrations?test_device=true&limit=200", "")
			if rec.Code != http.StatusOK {
				errCount.Add(1)
				errCh <- fmt.Sprintf("list status = %d: %s", rec.Code, rec.Body.String())
				return
			}
			var items []map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
				errCount.Add(1)
				errCh <- fmt.Sprintf("decode list: %v", err)
				return
			}
			hdr := rec.Header().Get(totalCountHeader)
			if hdr != fmt.Sprintf("%d", len(items)) {
				errCount.Add(1)
				errCh <- fmt.Sprintf("push_registrations X-Total-Count=%s != len(items)=%d", hdr, len(items))
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	if errCount.Load() > 0 {
		t.Fatal(<-errCh)
	}
}

func TestAdminLiveActivities_ConcurrentNoSkew(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)

	const totalOps = 40
	errCh := make(chan string, totalOps*2)
	var writerDone atomic.Bool
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		defer writerDone.Store(true)
		for i := range totalOps {
			if _, err := f.store.LiveActivities().Upsert(context.Background(), liveactivities.NewLiveActivity{
				RegionID:       regionPuget,
				Token:          fmt.Sprintf("la-tok-%d", i),
				ActivityID:     fmt.Sprintf("la-act-%d", i),
				PushToken:      fmt.Sprintf("la-pt-%d", i),
				StopID:         "1_570",
				RouteShortName: "8",
				TripHeadsign:   "Seattle Center",
				ExpiresAt:      testNow.Add(time.Hour),
			}, testNow); err != nil {
				errCh <- fmt.Sprintf("upsert la %d: %v", i, err)
				return
			}
		}
	}()

	go func() {
		defer wg.Done()
		for !writerDone.Load() {
			rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/live_activities?limit=200", "")
			if rec.Code != http.StatusOK {
				errCh <- fmt.Sprintf("status = %d: %s", rec.Code, rec.Body.String())
				return
			}
			var body struct {
				Summary struct {
					Active int64 `json:"active"`
				} `json:"summary"`
				Items []map[string]any `json:"items"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				errCh <- fmt.Sprintf("decode: %v", err)
				return
			}
			wantTotal := fmt.Sprintf("%d", body.Summary.Active)
			if int64(len(body.Items)) != body.Summary.Active || rec.Header().Get(totalCountHeader) != wantTotal {
				errCh <- fmt.Sprintf("skew: summary.active=%d X-Total-Count=%s len(items)=%d",
					body.Summary.Active, rec.Header().Get(totalCountHeader), len(body.Items))
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
}

func TestAdminPaginatedListsAndDeliveries_ConcurrentNoSkew(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)

	// Seed survey + published alerts for pushes.
	svID := f.seedSurveyWithResponses(t, regionPuget, nil)
	sv, err := f.store.Surveys().GetSurvey(context.Background(), svID)
	if err != nil {
		t.Fatal(err)
	}
	const totalOps = 30
	alertIDs := make([]int64, totalOps)
	for i := range totalOps {
		a, aErr := f.store.Alerts().Create(context.Background(), alerts.NewAlert{
			RegionID: regionPuget, AgencyID: "1", HeaderText: fmt.Sprintf("A-%d", i), StartTime: testNow,
		}, testNow)
		if aErr != nil {
			t.Fatal(aErr)
		}
		alertIDs[i] = a.ID
	}

	errCh := make(chan string, 16)
	var writerDone atomic.Bool
	var wg sync.WaitGroup
	wg.Add(5)

	go func() {
		defer wg.Done()
		defer writerDone.Store(true)
		ctx := context.Background()
		for i := range totalOps {
			if _, aErr := f.store.Alarms().Create(ctx, f.newAlarmFixture(i), testNow); aErr != nil {
				errCh <- fmt.Sprintf("alarm %d: %v", i, aErr)
				return
			}
			if _, rErr := f.store.Surveys().CreateResponse(ctx, surveys.NewResponse{
				SurveyID: svID, PublicID: fmt.Sprintf("resp-c-%d", i), UserIdentifier: fmt.Sprintf("u-%d", i),
				Answers: []surveys.Answer{{
					QuestionID: sv.Questions[0].ID, QuestionType: surveys.TypeText,
					QuestionLabel: sv.Questions[0].Content.LabelText, Answer: "x",
				}},
			}, testNow); rErr != nil {
				errCh <- fmt.Sprintf("response %d: %v", i, rErr)
				return
			}
			if _, pErr := f.store.AlertPushes().Create(ctx, alertpush.NewPush{
				AlertID: alertIDs[i], RegionID: regionPuget, Audience: alertpush.AudienceAll,
				Messages: alertpush.Messages{"en": {Title: "T", Body: "B"}},
			}, testNow); pErr != nil {
				errCh <- fmt.Sprintf("push %d: %v", i, pErr)
				return
			}
			if dErr := f.store.Deliveries().Record(ctx, []deliveries.Delivery{{
				RegionID: regionPuget, Kind: deliveries.KindAlarm, Platform: deliveries.PlatformIOS,
				Status: deliveries.StatusFailed, ErrorMessage: "BadDeviceToken", TokenSuffix: fmt.Sprintf("t%03d", i),
			}}, testNow); dErr != nil {
				errCh <- fmt.Sprintf("delivery %d: %v", i, dErr)
				return
			}
		}
	}()

	checkListTotal := func(path string) {
		defer wg.Done()
		for !writerDone.Load() {
			rec := f.do(http.MethodGet, path, "")
			if rec.Code != http.StatusOK {
				errCh <- fmt.Sprintf("%s status=%d: %s", path, rec.Code, rec.Body.String())
				return
			}
			var items []map[string]any
			if uErr := json.Unmarshal(rec.Body.Bytes(), &items); uErr != nil {
				errCh <- fmt.Sprintf("%s decode: %v", path, uErr)
				return
			}
			if hdr := rec.Header().Get(totalCountHeader); hdr != fmt.Sprintf("%d", len(items)) {
				errCh <- fmt.Sprintf("%s skew: X-Total-Count=%s != len(items)=%d", path, hdr, len(items))
				return
			}
		}
	}

	go checkListTotal("/api/admin/v1/regions/1/alarms?limit=200")
	go checkListTotal(fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d/responses?limit=200&offset=0", svID))
	go checkListTotal("/api/admin/v1/regions/1/pushes?limit=200")

	go func() {
		defer wg.Done()
		since := instantParam(testNow.Add(-time.Hour))
		until := instantParam(testNow.Add(time.Hour))
		summaryPath := fmt.Sprintf("/api/admin/v1/regions/1/push_deliveries/summary?since=%s&until=%s&step_seconds=300", since, until)
		for !writerDone.Load() {
			rec := f.do(http.MethodGet, "/api/admin/v1/regions/1/push_deliveries?limit=200", "")
			if rec.Code != http.StatusOK {
				errCh <- fmt.Sprintf("deliveries list status=%d", rec.Code)
				return
			}
			var items []map[string]any
			if uErr := json.Unmarshal(rec.Body.Bytes(), &items); uErr != nil {
				errCh <- fmt.Sprintf("deliveries decode: %v", uErr)
				return
			}
			if hdr := rec.Header().Get(totalCountHeader); hdr != fmt.Sprintf("%d", len(items)) {
				errCh <- fmt.Sprintf("deliveries list skew: X-Total-Count=%s != len=%d", hdr, len(items))
				return
			}

			sRec := f.do(http.MethodGet, summaryPath, "")
			if sRec.Code != http.StatusOK {
				errCh <- fmt.Sprintf("summary status=%d", sRec.Code)
				return
			}
			var sBody struct {
				Overview struct {
					Failed int64 `json:"failed"`
				} `json:"overview"`
				TopFailureReasons []struct {
					Count int64 `json:"count"`
				} `json:"top_failure_reasons"`
			}
			if uErr := json.Unmarshal(sRec.Body.Bytes(), &sBody); uErr != nil {
				errCh <- fmt.Sprintf("summary decode: %v", uErr)
				return
			}
			var reasonSum int64
			for _, r := range sBody.TopFailureReasons {
				reasonSum += r.Count
			}
			if sBody.Overview.Failed != reasonSum {
				errCh <- fmt.Sprintf("deliveries summary skew: overview.failed=%d != reasonSum=%d", sBody.Overview.Failed, reasonSum)
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
}

func (f *adminFixture) newAlarmFixture(i int) alarms.NewAlarm {
	return alarms.NewAlarm{
		RegionID:        regionPuget,
		Token:           fmt.Sprintf("alarm-tok-%d", i),
		APIVersion:      2,
		UserPushID:      fmt.Sprintf("alarm-up-%d", i),
		OperatingSystem: "ios",
		StopID:          "1_570",
		TripID:          "1_604370",
		SecondsBefore:   60,
		Message:         "Soon",
	}
}
