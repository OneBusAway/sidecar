package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/export"
)

func writeExportDoc(t *testing.T, doc export.Document) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "export.json")
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestImportCommand(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 16)
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	doc := export.Document{
		Format: export.Format, ExportedAt: start, RegionID: 16,
		Alerts:            []export.Alert{{ID: 99, AgencyID: "unitrans", HeaderText: "Line A rerouted", StartTime: start, Published: true}},
		PushRegistrations: []export.PushRegistration{{Token: "t1", OperatingSystem: "ios", LastSeenAt: start}},
	}
	path := writeExportDoc(t, doc)

	stdout, _, err := cli(t, dbPath, "import", "--file", path, "--dry-run")
	if err != nil || !strings.Contains(stdout, "dry run") || !strings.Contains(stdout, "1 alerts") {
		t.Fatalf("dry run: %v %q", err, stdout)
	}
	if _, getErr := store.Alerts().Get(context.Background(), 99); getErr == nil {
		t.Fatal("dry run wrote the alert")
	}

	stdout, _, err = cli(t, dbPath, "import", "--file", path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout, "alerts             1 added, 0 already present") {
		t.Fatalf("stdout %q", stdout)
	}
	if _, getErr := store.Alerts().Get(context.Background(), 99); getErr != nil {
		t.Fatalf("alert not imported: %v", getErr)
	}

	stdout, _, err = cli(t, dbPath, "import", "--file", path)
	if err != nil || !strings.Contains(stdout, "alerts             0 added, 1 already present") {
		t.Fatalf("re-import: %v %q", err, stdout)
	}

	cliErrContains(t, dbPath, "requires --file", "import")
	two := writeExportDoc(t, doc)
	b, _ := os.ReadFile(two)
	if err := os.WriteFile(two, append(b, []byte("\n{}")...), 0o600); err != nil {
		t.Fatal(err)
	}
	cliErrContains(t, dbPath, "after the document", "import", "--file", two)
	bad := doc
	bad.RegionID = 999
	cliErrContains(t, dbPath, "region not found", "import", "--file", writeExportDoc(t, bad))
	if err := os.WriteFile(path, []byte(`{"format":"sidecar-export/1","region_id":16,"bogus":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cliErrContains(t, dbPath, "bogus", "import", "--file", path)
}

// TestImportCommand_ReadsStdin: `--file -` is the cutover runbook's shape
// (`cat export.json | render ssh sidecar -- sidecar-admin import --file -`),
// so there is no file to copy onto the host first.
func TestImportCommand_ReadsStdin(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 16)
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	doc := export.Document{
		Format: export.Format, ExportedAt: start, RegionID: 16,
		Alerts: []export.Alert{{ID: 77, AgencyID: "unitrans", HeaderText: "From stdin", StartTime: start, Published: true}},
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}

	stdout, _, err := cliStdin(t, bytes.NewReader(b), dbPath, "import", "--file", "-", "--dry-run")
	if err != nil || !strings.Contains(stdout, "dry run: stdin is a valid") {
		t.Fatalf("dry run from stdin: %v %q", err, stdout)
	}
	// Without this the import below would cover for a dry run that wrote:
	// the Get at the end passes either way.
	if _, getErr := store.Alerts().Get(context.Background(), 77); getErr == nil {
		t.Fatal("the stdin dry run wrote the alert")
	}
	stdout, _, err = cliStdin(t, bytes.NewReader(b), dbPath, "import", "--file", "-")
	if err != nil || !strings.Contains(stdout, "imported region 16 from stdin") {
		t.Fatalf("import from stdin: %v %q", err, stdout)
	}
	if _, getErr := store.Alerts().Get(context.Background(), 77); getErr != nil {
		t.Fatalf("alert not imported: %v", getErr)
	}

	// A trailing second document on stdin is refused exactly like in a file.
	_, _, err = cliStdin(t, bytes.NewReader(append(b, []byte("\n{}")...)), dbPath, "import", "--file", "-")
	if err == nil || !strings.Contains(err.Error(), "after the document") {
		t.Fatalf("trailing content on stdin: err = %v", err)
	}
}

// TestImportCommand_IDFloor (SC-13): ids at or above the sequence floor are
// refused before anything is written; a deployment that raised its floor in
// lockstep with OBACloud's ID_HEADROOM says so with --id-floor.
func TestImportCommand_IDFloor(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 16)
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	doc := export.Document{
		Format: export.Format, ExportedAt: start, RegionID: 16,
		Alerts: []export.Alert{{ID: 1_500_000, AgencyID: "unitrans", HeaderText: "High id", StartTime: start, Published: true}},
	}
	path := writeExportDoc(t, doc)
	cliErrContains(t, dbPath, "sequence floor 1000000", "import", "--file", path, "--dry-run")
	cliErrContains(t, dbPath, "sequence floor 1000000", "import", "--file", path)
	if _, err := store.Alerts().Get(context.Background(), 1_500_000); err == nil {
		t.Fatal("refused import wrote the alert")
	}
	cliErrContains(t, dbPath, "id-floor must be positive", "import", "--file", path, "--id-floor", "0")
	if _, _, err := cli(t, dbPath, "import", "--file", path, "--id-floor", "2000000"); err != nil {
		t.Fatalf("raised floor: %v", err)
	}
}

// TestDecodeDocument_SizeCap (SC-15): the document reader is bounded, so a
// runaway or hostile input fails with a clear message instead of growing
// the CLI's memory without limit. The production cap is generous: a large
// region's export runs to tens of MB.
func TestDecodeDocument_SizeCap(t *testing.T) {
	t.Parallel()
	if maxImportBytes < 128<<20 {
		t.Fatalf("maxImportBytes = %d; production exports with many thousands of rider rows need room", maxImportBytes)
	}
	doc := export.Document{Format: export.Format, RegionID: 1, Alerts: []export.Alert{{ID: 1, AgencyID: "1", HeaderText: strings.Repeat("h", 4000)}}}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if _, capErr := decodeDocument(bytes.NewReader(b), "doc", int64(len(b))); capErr != nil {
		t.Fatalf("document of exactly the cap: %v", capErr)
	}
	_, err = decodeDocument(bytes.NewReader(b), "doc", int64(len(b))-1)
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("over-cap document: err %v, want a size error", err)
	}
}

// TestImportCommand_RegionZero: 0 is a real regions directory id (Tampa
// Bay), so it imports like any other; a document with no region_id at all
// is still refused rather than landing in region 0.
func TestImportCommand_RegionZero(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 0)
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	doc := export.Document{
		Format: export.Format, ExportedAt: start, RegionID: 0,
		Alerts: []export.Alert{{ID: 78, AgencyID: "1", HeaderText: "Tampa", StartTime: start, Published: true}},
	}
	path := writeExportDoc(t, doc)
	stdout, _, err := cli(t, dbPath, "import", "--file", path)
	if err != nil || !strings.Contains(stdout, "imported region 0 from") {
		t.Fatalf("import region 0: %v %q", err, stdout)
	}
	if _, getErr := store.Alerts().Get(context.Background(), 78); getErr != nil {
		t.Fatalf("alert not imported: %v", getErr)
	}

	missing := filepath.Join(t.TempDir(), "missing.json")
	if err := os.WriteFile(missing, []byte(`{"format":"sidecar-export/1","alerts":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cliErrContains(t, dbPath, "no region_id", "import", "--file", missing)
}

// TestImportCommand_RejectsTrailingArgs pins that `import --file doc.json dry-run`
// (missing `--`) is rejected rather than silently running a live import.
func TestImportCommand_RejectsTrailingArgs(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 16)
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	doc := export.Document{
		Format: export.Format, ExportedAt: start, RegionID: 16,
		Alerts: []export.Alert{{ID: 88, AgencyID: "1", HeaderText: "Live alert", StartTime: start, Published: true}},
	}
	path := writeExportDoc(t, doc)
	cliErrContains(t, dbPath, `unexpected argument "dry-run"`, "import", "--file", path, "dry-run")
	if _, err := store.Alerts().Get(context.Background(), 88); err == nil {
		t.Fatal("rejected trailing arg still imported the alert")
	}
}

// TestImportCommand_ParityFields verifies an export JSON carrying translation
// provenance and survey require_stop_id_in_response decodes through the strict
// CLI decoder (DisallowUnknownFields) and persists both via import.
func TestImportCommand_ParityFields(t *testing.T) {
	t.Parallel()
	dbPath, store := newDB(t)
	seedRegion(t, store.Regions(), 16)
	raw := `{
		"format": "sidecar-export/1",
		"exported_at": "2026-08-01T00:00:00Z",
		"region_id": 16,
		"alerts": [{
			"id": 91, "agency_id": "unitrans", "header_text": "Detour",
			"start_time": "2026-08-01T00:00:00Z", "published": true,
			"translations": [
				{"language": "es", "header_text": "Desvio", "status": "edited", "translated_at": "2026-08-01T00:30:00Z"},
				{"language": "fr", "header_text": "Detour", "status": null, "translated_at": null}
			]
		}],
		"studies": [{
			"id": 21, "name": "Stop feedback",
			"surveys": [{
				"id": 31, "name": "Stop survey", "available": true,
				"show_on_stops": true, "show_on_map": false, "require_stop_id_in_response": true,
				"questions": [{"id": 41, "position": 1, "content": {"type": "text", "label_text": "Feedback?"}}]
			}]
		}]
	}`
	path := filepath.Join(t.TempDir(), "parity.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cli(t, dbPath, "import", "--file", path); err != nil {
		t.Fatalf("import: %v", err)
	}
	alert, err := store.Alerts().Get(context.Background(), 91)
	if err != nil || len(alert.Translations) != 2 {
		t.Fatalf("alert = %+v (%v)", alert, err)
	}
	if tr := alert.Translations[0]; tr.Language != "es" || tr.Status != "edited" || tr.TranslatedAt == nil || !tr.TranslatedAt.Equal(time.Date(2026, 8, 1, 0, 30, 0, 0, time.UTC)) {
		t.Errorf("es provenance = %+v", tr)
	}
	if tr := alert.Translations[1]; tr.Language != "fr" || tr.Status != "" || tr.TranslatedAt != nil {
		t.Errorf("fr provenance = %+v, want unknown", tr)
	}
	sv, err := store.Surveys().GetSurvey(context.Background(), 31)
	if err != nil || !sv.RequireStopIDInResponse {
		t.Fatalf("survey RequireStopIDInResponse = %v (%v), want true", sv.RequireStopIDInResponse, err)
	}
}
