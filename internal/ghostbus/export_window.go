package ghostbus

import "github.com/OneBusAway/sidecar/internal/exportwindow"

// ExportWindow bounds report creation with an inclusive start and exclusive end.
type ExportWindow = exportwindow.Window

// ParseExportWindow parses the optional RFC 3339 report export bounds.
func ParseExportWindow(since, before string) (ExportWindow, error) {
	return exportwindow.Parse(since, before)
}
