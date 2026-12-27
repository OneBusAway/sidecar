package surveys

import "strconv"

// ResponsePages visits export rows one ordered page at a time.
type ResponsePages func(yield func([]Response) error) error

// OmitRiderDetails gives each response a local export number and removes
// the device ID and coordinates. The original rows stay unmodified.
func OmitRiderDetails(pages ResponsePages) ResponsePages {
	return func(yield func([]Response) error) error {
		var number int64
		return pages(func(page []Response) error {
			scrubbed := make([]Response, len(page))
			for i, row := range page {
				number++
				row.ID = number
				row.PublicID = strconv.FormatInt(number, 10)
				row.UserIdentifier = ""
				row.StopLatitude = nil
				row.StopLongitude = nil
				scrubbed[i] = row
			}
			return yield(scrubbed)
		})
	}
}
