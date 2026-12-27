package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/OneBusAway/sidecar/internal/surveys"
)

// Paging for the admin lists over rider rows (SC-21): alarms, survey
// responses and ghost bus reports. A caller that sends neither parameter
// gets every row, as before, up to the cap; past it the response carries
// truncatedHeader and a nextCursorHeader to resume from. The cap bounds one
// response's memory and time; the CSV exports never truncate, they stream
// in pages of the cap.
const (
	// defaultAdminListCap is the default for Deps.AdminListCap.
	defaultAdminListCap = 10000
	// truncatedHeader is "true" when more rows follow this page.
	truncatedHeader = "X-Sidecar-Truncated"
	// nextCursorHeader is the opaque cursor to pass back as ?cursor= for
	// the next page. Present exactly when truncatedHeader is.
	nextCursorHeader = "X-Sidecar-Next-Cursor"
	// totalCountHeader is the number of rows the list would return without
	// limit or offset (admin parity contract).
	totalCountHeader = "X-Total-Count"
)

var (
	errBadPaging = errors.New("limit must be a positive integer and cursor a value from " + nextCursorHeader)
	// errBadOffset rejects an offset that is not a non-negative integer.
	errBadOffset = errors.New("offset must be a non-negative integer")
	// errOffsetWithCursor rejects a request naming both paging modes.
	errOffsetWithCursor = errors.New("offset and cursor cannot be combined; page with one or the other")
	// errOffsetOnly rejects a cursor on a list that pages only by offset.
	errOffsetOnly = errors.New("this list pages with limit and offset, not cursor")
)

// adminListCap is Deps.AdminListCap, defaulted.
func (d Deps) adminListCap() int {
	if d.AdminListCap <= 0 {
		return defaultAdminListCap
	}
	return d.AdminListCap
}

// pageLimit reads ?limit= (1..cap; larger values are clamped to the cap;
// absent is the cap).
func pageLimit(r *http.Request, listCap int) (int, error) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return listCap, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, errBadPaging
	}
	return min(n, listCap), nil
}

// idCursor reads ?cursor= as a non-negative row id (alarms, ghost bus
// reports); absent is 0, the start.
func idCursor(r *http.Request) (int64, error) {
	raw := r.URL.Query().Get("cursor")
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, errBadPaging
	}
	return n, nil
}

// responseCursor reads ?cursor= as "<created_at unix>.<id>" (survey
// responses, which are ordered by creation time then id).
func responseCursor(r *http.Request) (surveys.ResponseCursor, error) {
	created, id, err := parseCreatedCursor(r.URL.Query().Get("cursor"))
	return surveys.ResponseCursor{CreatedAtUnix: created, ID: id}, err
}

func formatResponseCursor(c surveys.ResponseCursor) string {
	return formatCreatedCursor(c.CreatedAtUnix, c.ID)
}

func parseCreatedCursor(raw string) (int64, int64, error) {
	if raw == "" {
		return 0, 0, nil
	}
	created, id, ok := strings.Cut(raw, ".")
	c, err1 := strconv.ParseInt(created, 10, 64)
	n, err2 := strconv.ParseInt(id, 10, 64)
	if !ok || err1 != nil || err2 != nil || c < 0 || n < 0 {
		return 0, 0, errBadPaging
	}
	return c, n, nil
}

func formatCreatedCursor(created, id int64) string {
	return strconv.FormatInt(created, 10) + "." + strconv.FormatInt(id, 10)
}

// trimPage cuts a page fetched with limit+1 rows back to limit and, when
// the extra row proved more follow, sets the truncation headers with the
// cursor of the last row kept.
func trimPage[T any](w http.ResponseWriter, rows []T, limit int, cursorOf func(T) string) []T {
	if len(rows) <= limit {
		return rows
	}
	rows = rows[:limit]
	w.Header().Set(truncatedHeader, "true")
	w.Header().Set(nextCursorHeader, cursorOf(rows[len(rows)-1]))
	return rows
}

// Offset paging (admin parity contract): ?offset= skips that many rows of
// the list's order and pairs with ?limit=; it never combines with ?cursor=.
// Lists that take it also report X-Total-Count, the total matching rows
// regardless of limit and offset, so a client can render "page N of M".

// pageOffset reads ?offset=. set is false when the parameter is absent. A
// request naming both offset and cursor is errOffsetWithCursor.
func pageOffset(r *http.Request) (offset int, set bool, err error) {
	q := r.URL.Query()
	raw := q.Get("offset")
	if raw == "" {
		return 0, false, nil
	}
	if q.Get("cursor") != "" {
		return 0, false, errOffsetWithCursor
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, false, errBadOffset
	}
	return n, true, nil
}

// offsetPage reads ?limit= (default def, clamped to maxLimit) and ?offset=
// for the lists that page only by offset; a ?cursor= there is a 400.
func offsetPage(r *http.Request, def, maxLimit int) (limit, offset int, err error) {
	if offset, _, err = pageOffset(r); err != nil {
		return 0, 0, err
	}
	if r.URL.Query().Get("cursor") != "" {
		return 0, 0, errOffsetOnly
	}
	limit = def
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, convErr := strconv.Atoi(raw)
		if convErr != nil || n <= 0 {
			return 0, 0, errBadPaging
		}
		limit = min(n, maxLimit)
	}
	return limit, offset, nil
}

// setTotalCount writes X-Total-Count. It must run before the body is
// written.
func setTotalCount(w http.ResponseWriter, n int64) {
	w.Header().Set(totalCountHeader, strconv.FormatInt(n, 10))
}
