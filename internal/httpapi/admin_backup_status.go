package httpapi

import "net/http"

type adminBackupHandler struct {
	deps Deps
}

type backupStatusJSON struct {
	State               string  `json:"state"`
	CheckedAt           *string `json:"checked_at"`
	Lag                 *uint64 `json:"lag"`
	MaxLag              *uint64 `json:"max_lag"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
}

func (h *adminBackupHandler) status(w http.ResponseWriter, _ *http.Request) {
	out := backupStatusJSON{State: "unconfigured"}
	if h.deps.BackupMonitor != nil {
		status := h.deps.BackupMonitor.Status()
		out.State = "unknown"
		out.Lag, out.MaxLag = status.Lag, &status.MaxLag
		out.ConsecutiveFailures = status.ConsecutiveFailures
		if !status.CheckedAt.IsZero() {
			checkedAt := formatInstant(status.CheckedAt)
			out.CheckedAt = &checkedAt
			out.State = "healthy"
			if status.ConsecutiveFailures > 0 {
				out.State = "failing"
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, h.deps.Logger, http.StatusOK, out)
}
