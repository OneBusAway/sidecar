package main

const exportPageSize = 128

// exportPages reads and writes one cursor page at a time. Stop reading as
// soon as stdout fails, so a closed pipe does not scan the remaining rows.
func exportPages[Row, Cursor any](
	nextPage func(Cursor, int) ([]Row, error),
	cursorAfter func(Row) Cursor,
	yield func([]Row) error,
) error {
	var cursor Cursor
	for {
		page, err := nextPage(cursor, exportPageSize)
		if err != nil {
			return err
		}
		if len(page) == 0 {
			return nil
		}
		if err := yield(page); err != nil {
			return err
		}
		if len(page) < exportPageSize {
			return nil
		}
		cursor = cursorAfter(page[len(page)-1])
	}
}
