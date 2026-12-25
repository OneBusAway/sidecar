package export_test

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/OneBusAway/sidecar/internal/export"
)

var base = time.Date(2026, 8, 28, 12, 0, 0, 0, time.UTC)

// validDoc carries one row of every id family the document holds.
func validDoc() *export.Document {
	return &export.Document{
		Format: export.Format, ExportedAt: base, RegionID: 1,
		Alerts: []export.Alert{{ID: 10, AgencyID: "1", HeaderText: "h", StartTime: base}},
		Studies: []export.Study{{ID: 20, Name: "s", Surveys: []export.Survey{{
			ID: 30, Name: "sv",
			Questions: []export.Question{{ID: 40, Position: 1, Content: json.RawMessage(`{"type":"text","label_text":"q"}`)}},
		}}}},
		SurveyResponses: []export.SurveyResponse{{SurveyID: 30, PublicID: "r1", UserIdentifier: "u"}},
	}
}

// TestValidate_IDFloor (SC-13): every id the document carries verbatim
// must sit below the sidecar's sequence floor. An id at or above it would
// either collide with ids this database mints after `sequence bump`, or --
// at MaxInt64 -- park an AUTOINCREMENT sequence where SQLite has no id left
// to mint, for every region sharing the table.
func TestValidate_IDFloor(t *testing.T) {
	t.Parallel()
	if export.DefaultIDFloor != 1_000_000 {
		t.Fatalf("DefaultIDFloor = %d; the runbook's `sequence bump --min` and OBACloud's ID_HEADROOM are 1000000", export.DefaultIDFloor)
	}
	families := map[string]func(d *export.Document, id int64){
		"alert":    func(d *export.Document, id int64) { d.Alerts[0].ID = id },
		"study":    func(d *export.Document, id int64) { d.Studies[0].ID = id },
		"survey":   func(d *export.Document, id int64) { d.Studies[0].Surveys[0].ID, d.SurveyResponses[0].SurveyID = id, id },
		"question": func(d *export.Document, id int64) { d.Studies[0].Surveys[0].Questions[0].ID = id },
		// A response may name a survey migrated by an earlier run, so its
		// survey_id is checked on its own too.
		"response survey_id": func(d *export.Document, id int64) { d.SurveyResponses[0].SurveyID = id },
	}
	for name, set := range families {
		for _, id := range []int64{export.DefaultIDFloor, export.DefaultIDFloor + 1, math.MaxInt64} {
			d := validDoc()
			set(d, id)
			err := d.Validate()
			if err == nil || !strings.Contains(err.Error(), "sequence floor") {
				t.Errorf("%s id %d: err %v, want a sequence-floor rejection", name, id, err)
			}
		}
	}
	d := validDoc()
	d.Alerts[0].ID = export.DefaultIDFloor - 1
	if err := d.Validate(); err != nil {
		t.Fatalf("id just below the floor rejected: %v", err)
	}

	// A deployment that raised its floor in lockstep with OBACloud passes
	// the new floor; zero means the default.
	d = validDoc()
	d.Alerts[0].ID = 1_500_000
	d.IDFloor = 2_000_000
	if err := d.Validate(); err != nil {
		t.Fatalf("raised floor: %v", err)
	}
	d.IDFloor = 1_200_000
	if err := d.Validate(); err == nil {
		t.Fatal("id above a lowered floor accepted")
	}
}

// TestDocument_IDFloorNotOnTheWire: the floor is the importer's setting,
// never something the document can carry for itself.
func TestDocument_IDFloorNotOnTheWire(t *testing.T) {
	t.Parallel()
	d := validDoc()
	d.IDFloor = 5
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(b)), "floor") {
		t.Fatalf("IDFloor leaked into the wire format: %s", b)
	}
}

// TestValidate_TranslationStatus pins the status values accepted on an
// exported translation: "machine", "edited", or "" (unknown); anything else
// fails Validate before a database transaction opens.
func TestValidate_TranslationStatus(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"", "machine", "edited"} {
		d := validDoc()
		d.Alerts[0].Translations = []export.AlertTranslation{{Language: "es", HeaderText: "h", Status: status}}
		if err := d.Validate(); err != nil {
			t.Errorf("status %q rejected: %v", status, err)
		}
	}
	for _, bad := range []string{"robot", " ", "MACHINE"} {
		d := validDoc()
		d.Alerts[0].Translations = []export.AlertTranslation{{Language: "es", HeaderText: "h", Status: bad}}
		if err := d.Validate(); err == nil {
			t.Errorf("status %q accepted, want error", bad)
		}
	}
}

// TestUnmarshalJSON_ParityFields verifies strict JSON decoding accepts
// translation provenance (including null) and require_stop_id_in_response
// while still rejecting unknown fields.
func TestUnmarshalJSON_ParityFields(t *testing.T) {
	t.Parallel()
	raw := `{
		"format": "sidecar-export/1",
		"exported_at": "2026-08-28T12:00:00Z",
		"region_id": 1,
		"alerts": [{
			"id": 10, "agency_id": "1", "header_text": "h", "start_time": "2026-08-28T12:00:00Z",
			"translations": [
				{"language": "es", "header_text": "hola", "status": "machine", "translated_at": "2026-08-28T11:00:00Z"},
				{"language": "fr", "header_text": "bonjour", "status": null, "translated_at": null}
			]
		}],
		"studies": [{
			"id": 20, "name": "s",
			"surveys": [{
				"id": 30, "name": "sv", "available": true, "show_on_stops": true,
				"require_stop_id_in_response": true,
				"questions": [{"id": 40, "position": 1, "content": {"type": "text", "label_text": "q"}}]
			}]
		}]
	}`
	var doc export.Document
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got := doc.Alerts[0].Translations[0]; got.Status != "machine" || got.TranslatedAt == nil {
		t.Fatalf("es provenance = %+v", got)
	}
	if got := doc.Alerts[0].Translations[1]; got.Status != "" || got.TranslatedAt != nil {
		t.Fatalf("fr null provenance = %+v, want empty/nil", got)
	}
	if !doc.Studies[0].Surveys[0].RequireStopIDInResponse {
		t.Fatal("RequireStopIDInResponse = false, want true")
	}
	if err := doc.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	var bad export.Document
	if err := json.Unmarshal([]byte(`{"format":"sidecar-export/1","region_id":1,"bogus":true}`), &bad); err == nil {
		t.Fatal("unknown field accepted")
	}
}

func TestValidate_RejectsBlankPushTokens(t *testing.T) {
	t.Parallel()
	for _, blank := range []string{"", " ", "\t\n", "\u00a0"} {
		d := validDoc()
		d.PushRegistrations = []export.PushRegistration{{Token: blank, OperatingSystem: "ios"}}
		if err := d.Validate(); err == nil {
			t.Errorf("token %q accepted, want error", blank)
		}
	}
}

func TestValidate_RedactsPushTokens(t *testing.T) {
	t.Parallel()

	const secretToken = "apns-secret-device-token-1234567890"
	const secretPrefix = "apns-secret-device-token"

	cases := []struct {
		name       string
		regs       []export.PushRegistration
		wantSubstr string
		forbid     string
	}{
		{
			name: "invalid os redacts full token",
			regs: []export.PushRegistration{
				{Token: secretToken, OperatingSystem: "windows"},
			},
			wantSubstr: "…34567890",
			forbid:     secretPrefix,
		},
		{
			name: "duplicate token redacts full token",
			regs: []export.PushRegistration{
				{Token: secretToken, OperatingSystem: "ios"},
				{Token: secretToken, OperatingSystem: "android"},
			},
			wantSubstr: "…34567890",
			forbid:     secretPrefix,
		},
		{
			name: "short token never echoed in full",
			regs: []export.PushRegistration{
				{Token: "tok-1", OperatingSystem: "windows"},
			},
			wantSubstr: "…-1",
			forbid:     "tok-1",
		},
		{
			name: "blank token gives no suffix leak",
			regs: []export.PushRegistration{
				{Token: "   ", OperatingSystem: "ios"},
			},
			wantSubstr: "push registration",
			forbid:     "   ",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := validDoc()
			d.PushRegistrations = tc.regs
			err := d.Validate()
			if err == nil {
				t.Fatalf("Validate() = nil, want error")
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.wantSubstr) {
				t.Errorf("Validate() error = %q, want substring %q", msg, tc.wantSubstr)
			}
			if strings.Contains(msg, tc.forbid) {
				t.Errorf("Validate() error = %q leaked forbidden token material %q", msg, tc.forbid)
			}
		})
	}

	t.Run("distinct tokens sharing suffix are not flagged duplicate", func(t *testing.T) {
		t.Parallel()
		d := validDoc()
		d.PushRegistrations = []export.PushRegistration{
			{Token: "aaaa-shared-12345678", OperatingSystem: "ios"},
			{Token: "bbbb-shared-12345678", OperatingSystem: "android"},
		}
		if err := d.Validate(); err != nil {
			t.Fatalf("Validate() = %v, want nil", err)
		}
	})
}

func TestValidate_RejectsWhitespaceRequiredFields(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		wantSubstr string
		mutate     func(*export.Document)
	}{
		{"whitespace study name", "needs a positive id and a name", func(d *export.Document) { d.Studies[0].Name = "   \t" }},
		{"whitespace survey name", "needs a positive id and a name", func(d *export.Document) { d.Studies[0].Surveys[0].Name = " \n " }},
		{"empty response public_id", "public_id must be 1-64 URL-safe characters", func(d *export.Document) { d.SurveyResponses[0].PublicID = "" }},
		{"whitespace response public_id", "public_id must be 1-64 URL-safe characters", func(d *export.Document) { d.SurveyResponses[0].PublicID = "   " }},
		{"whitespace response user_identifier", "needs survey_id and user_identifier", func(d *export.Document) { d.SurveyResponses[0].UserIdentifier = "\t " }},
		{"empty report public_id", "public_id must be 1-64 URL-safe characters", func(d *export.Document) {
			d.GhostBusReports = []export.GhostBusReport{{PublicID: "", UserIdentifier: "u-1", TripIdentifier: "t-1", SnapshotStatus: "pending"}}
		}},
		{"whitespace report public_id", "public_id must be 1-64 URL-safe characters", func(d *export.Document) {
			d.GhostBusReports = []export.GhostBusReport{{PublicID: "\t ", UserIdentifier: "u-1", TripIdentifier: "t-1", SnapshotStatus: "pending"}}
		}},
		{"whitespace report user_identifier", "needs user_identifier and trip_identifier", func(d *export.Document) {
			d.GhostBusReports = []export.GhostBusReport{{PublicID: "gb-1", UserIdentifier: " \t ", TripIdentifier: "t-1", SnapshotStatus: "pending"}}
		}},
		{"whitespace report trip_identifier", "needs user_identifier and trip_identifier", func(d *export.Document) {
			d.GhostBusReports = []export.GhostBusReport{{PublicID: "gb-1", UserIdentifier: "u-1", TripIdentifier: "   ", SnapshotStatus: "pending"}}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := validDoc()
			tc.mutate(d)
			err := d.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("Validate(%s) = %v, want substring %q", tc.name, err, tc.wantSubstr)
			}
		})
	}
}
