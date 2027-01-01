package sqlite

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	modernc "modernc.org/sqlite"

	"github.com/OneBusAway/sidecar/internal/alertpush"
	"github.com/OneBusAway/sidecar/internal/alerts"
	"github.com/OneBusAway/sidecar/internal/regions"
)

type queryCountingDriver struct {
	real           *modernc.Driver
	failureQueries int32
}

func (d *queryCountingDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.real.Open(name)
	if err != nil {
		return nil, err
	}

	return &queryCountingConn{Conn: conn, d: d}, nil
}

func (c *queryCountingConn) BeginTx(
	ctx context.Context,
	opts driver.TxOptions,
) (driver.Tx, error) {
	conn, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, driver.ErrSkip
	}

	return conn.BeginTx(ctx, opts)
}

type queryCountingConn struct {
	driver.Conn
	d *queryCountingDriver
}

func (c *queryCountingConn) QueryContext(
	ctx context.Context,
	query string,
	args []driver.NamedValue,
) (driver.Rows, error) {
	if strings.Contains(query, "FROM alert_push_failures") {
		atomic.AddInt32(&c.d.failureQueries, 1)
	}

	queryer, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}

	return queryer.QueryContext(ctx, query, args)
}

func TestListByRegionWithCountBatchesFailureReasons(t *testing.T) {
	counter := &queryCountingDriver{real: &modernc.Driver{}}
	store := openWithDriver(t, "query_count", counter)

	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	seedRegionPushesWithFailures(t, store, ctx, now)

	// Exclude fixture setup queries from the count.
	atomic.StoreInt32(&counter.failureQueries, 0)

	page, total, err := store.AlertPushes().ListByRegionWithCount(ctx, 1, 10, 0)
	if err != nil {
		t.Fatalf("list pushes by region: %v", err)
	}

	if total != 3 {
		t.Fatalf("total = %d; want 3", total)
	}
	if len(page) != 3 {
		t.Fatalf("page length = %d; want 3", len(page))
	}
	assertBatchedFailureReasons(t, page)

	if got := atomic.LoadInt32(&counter.failureQueries); got != 1 {
		t.Errorf(
			"failure-reason queries = %d; want 1 (one batched query for the page)",
			got,
		)
	}
}

func seedRegionPushesWithFailures(t *testing.T, store *Store, ctx context.Context, now time.Time) {
	t.Helper()

	if err := store.Regions().UpsertFromDirectory(ctx, []regions.Region{
		{
			ID:         1,
			Name:       "Region 1",
			OBABaseURL: "https://example.org/",
			Active:     true,
		},
	}, now); err != nil {
		t.Fatalf("create region: %v", err)
	}

	repo := store.AlertPushes()
	for i := 0; i < 3; i++ {
		alertTime := now.Add(time.Duration(i) * time.Minute)
		a, err := store.Alerts().Create(ctx, alerts.NewAlert{
			RegionID:        1,
			AgencyID:        "1",
			HeaderText:      "Service disruption",
			DescriptionText: "Test alert",
			Severity:        "WARNING",
			StartTime:       alertTime,
		}, now)
		if err != nil {
			t.Fatalf("create alert %d: %v", i, err)
		}

		push, err := repo.Create(ctx, alertpush.NewPush{
			AlertID:  a.ID,
			RegionID: 1,
			Audience: alertpush.AudienceAll,
			Messages: alertpush.Messages{
				"en": {
					Title: "Service disruption",
					Body:  "Test alert",
				},
			},
		}, 0, alertTime)
		if err != nil {
			t.Fatalf("create push %d: %v", i, err)
		}

		if err := repo.SetDeviceCount(ctx, push.ID, 5, alertTime); err != nil {
			t.Fatalf("set device count for push %d: %v", push.ID, err)
		}
		for j := 0; j < 2; j++ {
			_, err := repo.RecordFailure(
				ctx,
				push.ID,
				fmt.Sprintf("token-%d-%d", i, j),
				"BadDeviceToken",
				alertTime.Add(time.Second),
			)
			if err != nil {
				t.Fatalf("record failure for push %d: %v", push.ID, err)
			}
		}
	}
}

func assertBatchedFailureReasons(t *testing.T, page []alertpush.Push) {
	t.Helper()

	for _, push := range page {
		if len(push.FailureReasons) != 1 {
			t.Errorf(
				"push %d: failure reasons = %v; want one reason",
				push.ID,
				push.FailureReasons,
			)
			continue
		}

		got := push.FailureReasons[0]
		if got.Reason != "BadDeviceToken" || got.Count != 2 {
			t.Errorf(
				"push %d: failure reason = %+v; want BadDeviceToken count 2",
				push.ID,
				got,
			)
		}
	}
}
