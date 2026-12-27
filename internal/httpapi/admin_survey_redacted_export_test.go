package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestAdminResponsesCSVCanOmitRiderDetails(t *testing.T) {
	t.Parallel()
	f := newFullAdminFixture(t)
	id := f.seedSurveyWithResponses(t, regionPuget, []string{"Helpful driver", "On time"})
	path := fmt.Sprintf("/api/admin/v1/regions/1/surveys/%d/responses.csv", id)

	rec := f.do(http.MethodGet, path+"?omit_rider_details=true", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("CSV status = %d: %s", rec.Code, rec.Body.String())
	}
	data := rec.Body.String()
	if strings.Contains(data, "resp-") || strings.Contains(data, "dev-") {
		t.Errorf("CSV includes original response and device IDs: %s", data)
	}
	if !strings.Contains(data, "\n1,,,,,") || !strings.Contains(data, "\n2,,,,,") ||
		!strings.Contains(data, "Helpful driver") || !strings.Contains(data, "On time") {
		t.Errorf("CSV lost grouping or answer data: %s", data)
	}
	for _, invalid := range []string{"maybe", "%ZZ", "true&omit_rider_details=false"} {
		r := f.do(http.MethodGet, path+"?omit_rider_details="+invalid, "")
		if r.Code != http.StatusBadRequest {
			t.Errorf("invalid filter %q returned %d, want 400", invalid, r.Code)
		}
	}
}
