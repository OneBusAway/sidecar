package httpapi_test

import (
	"testing"
	"time"

	"github.com/MobilityData/gtfs-realtime-bindings/golang/gtfs"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/OneBusAway/sidecar/internal/alerts"
)

func TestAlertFeedAgencyFilterAppliesBeforeLimit(t *testing.T) {
	t.Parallel()
	h, repo, region := newTestServer(t)
	putRegion(t, region, 1)
	const header = "Metro alert"
	target := publishAlert(t, repo, 1, header, false)
	testAlert := publishAlert(t, repo, 1, "Metro test alert", true)
	if err := repo.UpsertTranslation(t.Context(), target, alerts.Translation{
		Language: "es", Field: alerts.FieldHeader, Text: "Aviso de Metro",
		SourceSHA256: alerts.SourceHash(header),
	}, base); err != nil {
		t.Fatal(err)
	}
	for range alerts.FeedLimit {
		a, err := repo.Create(t.Context(), alerts.NewAlert{
			RegionID: 1, AgencyID: "42", HeaderText: "Other agency alert",
			Cause: "UNKNOWN_CAUSE", Effect: "UNKNOWN_EFFECT", Severity: "WARNING",
			StartTime: base.Add(time.Hour),
		}, base)
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.SetPublished(t.Context(), a.ID, true, base); err != nil {
			t.Fatal(err)
		}
	}

	const path = "/api/v1/regions/1/alerts"
	for _, tc := range []struct {
		query string
		text  bool
		want  []string
	}{
		{query: ".pb?agency_id=40", want: []string{"Alert_" + itoa(target)}},
		{query: ".pbtext?agency_id=40&test=1", text: true, want: []string{"Alert_" + itoa(testAlert), "Alert_" + itoa(target)}},
	} {
		r := doGet(t, h, path+tc.query)
		if r.Code != 200 {
			t.Fatalf("%s status = %d, want 200", tc.query, r.Code)
		}
		var msg gtfs.FeedMessage
		unmarshal := proto.Unmarshal
		if tc.text {
			unmarshal = protojson.Unmarshal
		}
		if err := unmarshal(r.Body.Bytes(), &msg); err != nil {
			t.Fatal(err)
		}
		if got := entityIDs(&msg); !cmp.Equal(got, tc.want) {
			t.Fatalf("%s entity IDs = %v, want %v", tc.query, got, tc.want)
		}
		translated := msg.GetEntity()[len(tc.want)-1].GetAlert().GetHeaderText().GetTranslation()
		if len(translated) != 2 || translated[1].GetText() != "Aviso de Metro" {
			t.Errorf("%s target translations = %v", tc.query, translated)
		}
	}
}
