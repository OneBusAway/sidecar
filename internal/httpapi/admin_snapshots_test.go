package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/ghostbus"
	"github.com/OneBusAway/sidecar/internal/surveys"
)

type midExportGhostBus struct {
	ghostbus.Repository
	once sync.Once
	hook func()
}

func (g *midExportGhostBus) ExportWindowSnapshot(ctx context.Context, regionID int64, window ghostbus.ExportWindow, fn func(map[ghostbus.TripKey]int, func(int64, int) ([]ghostbus.Report, error)) error) error {
	return g.Repository.ExportWindowSnapshot(ctx, regionID, window, func(counts map[ghostbus.TripKey]int, nextPage func(int64, int) ([]ghostbus.Report, error)) error {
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
		_, insertErr = hook.Create(context.Background(), ghostbus.NewReport{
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

func (s *midExportSurveys) ExportResponsesSnapshot(ctx context.Context, surveyID int64, window surveys.ResponseExportWindow, fn func(func(surveys.ResponseCursor, int) ([]surveys.Response, error)) error) error {
	return s.Repository.ExportResponsesSnapshot(ctx, surveyID, window, func(nextPage func(surveys.ResponseCursor, int) ([]surveys.Response, error)) error {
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
	sv, err := hook.GetSurvey(context.Background(), surveyID)
	if err != nil {
		t.Fatal(err)
	}
	var insertErr error
	hook.hook = func() {
		_, insertErr = hook.CreateResponse(context.Background(), surveys.NewResponse{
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
