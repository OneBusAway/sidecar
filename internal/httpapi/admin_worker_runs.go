package httpapi

import "net/http"

type adminWorkerHandler struct {
	deps Deps
}

type workerRunJSON struct {
	Name           string  `json:"name"`
	Running        bool    `json:"running"`
	LastStartedAt  *string `json:"last_started_at"`
	LastFinishedAt *string `json:"last_finished_at"`
}

func (h *adminWorkerHandler) list(w http.ResponseWriter, _ *http.Request) {
	workers := h.deps.WorkerRuns()
	out := make([]workerRunJSON, 0, len(workers))
	for _, worker := range workers {
		row := workerRunJSON{Name: worker.Name, Running: worker.Running}
		if !worker.LastStarted.IsZero() {
			startedAt := formatInstant(worker.LastStarted)
			row.LastStartedAt = &startedAt
		}
		if !worker.LastFinished.IsZero() {
			finishedAt := formatInstant(worker.LastFinished)
			row.LastFinishedAt = &finishedAt
		}
		out = append(out, row)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}
