package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/surveys"
)

func TestSurveyResponsesDoesNotCreateMissingDatabase(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "missing.db")
	if _, _, err := cli(t, path, "survey", "responses", "1"); err == nil {
		t.Fatal("export unexpectedly succeeded")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("export created the missing database: stat error = %v", err)
	}
}

func TestSurveyResponsesReadsExistingDatabaseWithoutChangingMode(t *testing.T) {
	t.Parallel()
	path, store := newDB(t)
	seedRegion(t, store.Regions(), 1)
	id := createSurvey(t, path, createStudy(t, path), surveyDoc)
	if _, err := store.Surveys().CreateResponse(t.Context(), surveys.NewResponse{
		SurveyID: id, PublicID: "existing-response", UserIdentifier: "test-rider",
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	const readOnly = 0o400
	if err := os.Chmod(path, readOnly); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"csv", "jsonl"} {
		out, _, err := cli(t, path, "survey", "responses", itoa(id), "--format", format)
		if err != nil || !strings.Contains(out, "existing-response") {
			t.Errorf("%s export = %q, %v; want existing response", format, out, err)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != readOnly {
		t.Errorf("database mode = %04o; want %04o", got, readOnly)
	}
}
