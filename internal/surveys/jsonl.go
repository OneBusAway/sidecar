package surveys

import (
	"encoding/json"
	"io"
)

// StreamResponsesJSONL writes one response document per line. The caller
// supplies ordered pages from a consistent read snapshot.
func StreamResponsesJSONL(w io.Writer, pages func(yield func([]Response) error) error) error {
	encoder := json.NewEncoder(w)
	return pages(func(page []Response) error {
		for _, response := range page {
			if err := encoder.Encode(DocumentFromResponse(response)); err != nil {
				return err
			}
		}
		return nil
	})
}
