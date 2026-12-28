package surveys

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
)

// wireTimeLayout is what the reference emits and the iOS fixture decodes:
// RFC 3339 in UTC with exactly three fractional digits (design spec §2.3).
const wireTimeLayout = "2006-01-02T15:04:05.000Z"

// FormatTime renders t for the wire.
func FormatTime(t time.Time) string { return t.UTC().Format(wireTimeLayout) }

// ValidateWindow enforces "both or neither" and end > start. A half-set
// window would be "always active" under the reference's predicate but is
// never a thing an author means (design spec §2.4).
func ValidateWindow(start, end *time.Time) error {
	if (start == nil) != (end == nil) {
		return Invalid(errors.New("both start_date and end_date must be set, or neither"))
	}
	// Persisted surveys store start/end as whole-second Unix epochs, so check at
	// that same granularity to avoid accepting a sub-second window that
	// collapses to zero duration on save and fails post-load validation.
	if start != nil && end.Unix() <= start.Unix() {
		if end.After(*start) {
			return Invalid(errors.New("end_date must be after start_date at whole-second precision"))
		}
		return Invalid(errors.New("end_date must be after start_date"))
	}
	return nil
}

// NormalizeList trims entries, drops blanks, and collapses an empty result
// to nil, which the store writes as NULL and the wire emits as null --
// "everywhere" (design spec §2.11).
func NormalizeList(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Validate checks and normalizes a single question definition in place:
// sdk_configuration_values is canonicalized per canonicalJSON before Content.Validate,
// and Required is forced false on label/external_survey questions (the reference's
// set_required_param; design spec §2.3).
func (q *QuestionDefinition) Validate() error {
	// Canonicalize before the per-type checks so a spelled-out null
	// reads as absent and the stored bytes match what ContentEqual
	// will compare against on a later edit.
	canonical, err := canonicalJSON(q.Content.SDKConfigurationValues)
	if err != nil {
		return fmt.Errorf("sdk_configuration_values: %w", err)
	}
	q.Content.SDKConfigurationValues = canonical
	if err := q.Content.Validate(); err != nil {
		return err
	}
	if q.Content.Type == TypeLabel || q.Content.Type == TypeExternalSurvey {
		q.Required = false
	}
	return nil
}

// ValidateRequireStopID enforces OBACloud's SurveyData#require_stop_id_sensibility:
// a stop id can only be required of a survey riders reach from a stop, never
// from the map.
func ValidateRequireStopID(require, showOnStops, showOnMap bool) error {
	if require && !showOnStops {
		return Invalid(errors.New("require_stop_id_in_response is only valid if show_on_stops is true"))
	}
	if require && showOnMap {
		return Invalid(errors.New("require_stop_id_in_response is only valid if show_on_map is false"))
	}
	return nil
}

// Validate checks the whole document before anything is stored, and
// normalizes it in place: lists per NormalizeList, and each question per
// QuestionDefinition.Validate.
func (d *Definition) Validate() error {
	if strings.TrimSpace(d.Name) == "" {
		return Invalid(errors.New("name cannot be blank"))
	}
	if err := ValidateWindow(d.StartTime, d.EndTime); err != nil {
		return err
	}
	if err := ValidateRequireStopID(d.RequireStopIDInResponse, d.ShowOnStops, d.ShowOnMap); err != nil {
		return err
	}
	d.VisibleStopList = NormalizeList(d.VisibleStopList)
	d.VisibleRouteList = NormalizeList(d.VisibleRouteList)
	for i := range d.Questions {
		if err := d.Questions[i].Validate(); err != nil {
			return Invalid(fmt.Errorf("question %d: %w", i+1, err))
		}
	}
	return nil
}

// ContentEqual compares two contents field by field.
func ContentEqual(a, b Content) bool {
	return a.Type == b.Type && a.LabelText == b.LabelText &&
		slices.Equal(a.Options, b.Options) && a.URL == b.URL &&
		a.SurveyProvider == b.SurveyProvider && a.buttonLabel() == b.buttonLabel() &&
		slices.Equal(a.EmbeddedDataFields, b.EmbeddedDataFields) &&
		sdkValuesEqual(a.SDKConfigurationValues, b.SDKConfigurationValues)
}

// SDK objects may be serialized in a different key order by the editor or
// the store. Preserve array order and large numeric identifiers when comparing.
func sdkValuesEqual(a, b json.RawMessage) bool {
	if bytes.Equal(a, b) {
		return true
	}
	decode := func(raw json.RawMessage) (any, error) {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var value any
		err := decoder.Decode(&value)
		return value, err
	}
	left, err := decode(a)
	if err != nil {
		return false
	}
	right, err := decode(b)
	return err == nil && reflect.DeepEqual(left, right)
}

// QuestionsEqual reports whether a document's questions are, in order,
// identical to the stored set -- the test for whether an edit touches a
// frozen survey's questions (design spec §2.13). A document entry that
// names an id must name the stored question at that position; an entry
// without an id matches on content alone, which is how a document written
// before ids existed still reads as "unchanged".
func QuestionsEqual(stored []Question, want []QuestionDefinition) bool {
	if len(stored) != len(want) {
		return false
	}
	// The rule: a document that names NO ids matches on content alone; a
	// document that names ANY id must name every stored question's id at
	// its position (a mixed document is a change -- the id-less entry is a
	// new question).
	anyID := false
	for _, q := range want {
		if q.ID != nil {
			anyID = true
			break
		}
	}
	for i := range stored {
		if anyID && (want[i].ID == nil || *want[i].ID != stored[i].ID) {
			return false
		}
		if stored[i].Required != want[i].Required || !ContentEqual(stored[i].Content, want[i].Content) {
			return false
		}
	}
	return true
}

// QuestionEditPlan describes which question IDs an edit will preserve or
// remove, and how many new IDs storage will assign to the proposed questions.
type QuestionEditPlan struct {
	Changed      bool
	RetainedIDs  []int64
	RemovedIDs   []int64
	NewQuestions int
}

// PlanQuestionEdit checks question ownership and projects the result of editing
// a survey. The stored and proposed questions must use normalized content.
func PlanQuestionEdit(stored []Question, want []QuestionDefinition) (QuestionEditPlan, error) {
	if QuestionsEqual(stored, want) {
		// A legacy document may omit every ID while leaving the questions
		// unchanged. In that case the existing IDs stay in place.
		plan := QuestionEditPlan{}
		for _, q := range stored {
			plan.RetainedIDs = append(plan.RetainedIDs, q.ID)
		}
		return plan, nil
	}

	remaining := make(map[int64]bool, len(stored))
	for _, q := range stored {
		remaining[q.ID] = true
	}
	plan := QuestionEditPlan{Changed: true}
	for i, q := range want {
		if q.ID == nil {
			plan.NewQuestions++
			continue
		}
		if !remaining[*q.ID] {
			return QuestionEditPlan{}, fmt.Errorf("question %d (id %d): %w", i+1, *q.ID, ErrUnknownQuestion)
		}
		plan.RetainedIDs = append(plan.RetainedIDs, *q.ID)
		delete(remaining, *q.ID)
	}
	for _, q := range stored {
		if remaining[q.ID] {
			plan.RemovedIDs = append(plan.RemovedIDs, q.ID)
		}
	}
	return plan, nil
}
