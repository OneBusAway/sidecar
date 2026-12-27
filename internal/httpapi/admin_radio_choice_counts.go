package httpapi

import "net/http"

type radioChoiceCountJSON struct {
	QuestionID int64  `json:"question_id"`
	Choice     string `json:"choice"`
	Responses  int64  `json:"responses"`
}

func (h *adminResponsesHandler) radioChoiceCounts(w http.ResponseWriter, r *http.Request) {
	region, ok := mustRegion(w, r, h.deps)
	if !ok {
		return
	}
	id, err := pathInt64(r, "id")
	if err != nil {
		writeJSONError(w, h.deps.Logger, http.StatusBadRequest, err.Error())
		return
	}
	counts, err := h.deps.Surveys.RadioChoiceCounts(r.Context(), region.ID, id)
	if err != nil {
		writeSurveyStoreError(r.Context(), w, h.deps.Logger, "survey radio choice counts", err)
		return
	}
	choices := make([]radioChoiceCountJSON, 0, len(counts))
	for _, count := range counts {
		choices = append(choices, radioChoiceCountJSON{
			QuestionID: count.QuestionID, Choice: count.Choice, Responses: count.Responses,
		})
	}
	writeJSON(w, h.deps.Logger, http.StatusOK, struct {
		Choices []radioChoiceCountJSON `json:"choices"`
	}{Choices: choices})
}
