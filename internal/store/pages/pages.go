// Package pages connects cursor-based store reads to streaming exports.
package pages

// From yields first and then successive pages up to size rows each. The first
// page is supplied so an HTTP caller can handle an initial read error before
// committing CSV headers. A writer error stops further store reads.
func From[T, C any](first []T, size int, next func(C, int) ([]T, error), cursor func(T) C) func(func([]T) error) error {
	return func(yield func([]T) error) error {
		page := first
		for {
			if err := yield(page); err != nil {
				return err
			}
			if len(page) < size {
				return nil
			}
			var err error
			page, err = next(cursor(page[len(page)-1]), size)
			if err != nil {
				return err
			}
		}
	}
}
