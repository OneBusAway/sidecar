package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/surveys"
)

// TestCreateResponseCappedConcurrentSameUser pins the atomic per-rider cap
// inside the write transaction: N concurrent creates from the SAME user
// against the same survey with maxPerRider=1 -- exactly one succeeds, the
// rest get ErrTooManyResponses, and one row is stored. The cap is not a
// separate CountResponsesByUser pre-check outside the write lock; with
// _txlock=immediate the count and insert serialize per rider.
func TestCreateResponseCappedConcurrentSameUser(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.db.Close() })
	if err = store.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err = store.Regions().UpsertFromDirectory(ctx, []regions.Region{{
		ID: 1, Name: "Region", OBABaseURL: "https://example.org/", Active: true,
	}}, now); err != nil {
		t.Fatalf("UpsertFromDirectory: %v", err)
	}
	repo := store.Surveys()
	st, err := repo.CreateStudy(ctx, 1, "Study", "", now)
	if err != nil {
		t.Fatalf("CreateStudy: %v", err)
	}
	s, err := repo.CreateSurvey(ctx, st.ID, surveys.Definition{Name: "S", Available: true, Questions: []surveys.QuestionDefinition{
		{Content: surveys.Content{Type: surveys.TypeText, LabelText: "Why?"}},
	}}, now)
	if err != nil {
		t.Fatalf("CreateSurvey: %v", err)
	}
	capper, ok := repo.(surveys.CappedCreator)
	if !ok {
		t.Fatal("sqlite survey repo does not implement surveys.CappedCreator")
	}

	const (
		maxPerRider int64 = 1
		goroutines        = 8
		user              = "same-user"
	)
	var (
		wg      sync.WaitGroup
		success atomic.Int64
		tooMany atomic.Int64
		other   atomic.Int64
		start   = make(chan struct{})
		otherMu sync.Mutex
		otherE  []error
	)
	for i := range goroutines {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, err := capper.CreateResponseCapped(ctx, surveys.NewResponse{
				SurveyID: s.ID, PublicID: "pub-" + strconv.Itoa(i), UserIdentifier: user, Answers: []surveys.Answer{},
			}, now, maxPerRider)
			switch {
			case err == nil:
				success.Add(1)
			case errors.Is(err, surveys.ErrTooManyResponses):
				tooMany.Add(1)
			default:
				other.Add(1)
				otherMu.Lock()
				otherE = append(otherE, err)
				otherMu.Unlock()
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if other.Load() != 0 {
		t.Fatalf("unexpected non-cap errors: %v", otherE)
	}
	if success.Load() != 1 {
		t.Fatalf("successes = %d, want exactly 1", success.Load())
	}
	if tooMany.Load() != goroutines-1 {
		t.Fatalf("ErrTooManyResponses = %d, want %d", tooMany.Load(), goroutines-1)
	}
	n, err := repo.CountResponsesByUser(ctx, s.ID, user)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("stored responses for user = %d, want 1", n)
	}
}
