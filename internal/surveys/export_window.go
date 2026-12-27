package surveys

import "github.com/OneBusAway/sidecar/internal/exportwindow"

// ResponseExportWindow bounds creation time with an inclusive start and exclusive end.
type ResponseExportWindow = exportwindow.Window

// ParseResponseExportWindow parses the optional RFC 3339 response export bounds.
func ParseResponseExportWindow(since, before string) (ResponseExportWindow, error) {
	return exportwindow.Parse(since, before)
}
