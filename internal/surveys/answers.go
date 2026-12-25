package surveys

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/OneBusAway/sidecar/internal/jsonnum"
)

// maxSafeJSONInt is the largest integer magnitude (2^53 - 1) below 2^53, where
// every JSON number remains unambiguously distinct under IEEE-754 float64
// decoders on downstream clients.
const maxSafeJSONInt int64 = (1 << 53) - 1

// MaxAnswers caps the distinct question_ids one response may hold. The 64 KB
// body limit bounds a single request; amends accumulate, so without this an
// unauthenticated caller could grow one row without limit (design spec §2.6).
const MaxAnswers = 500

// MaxAnswerBytes, MaxQuestionLabelBytes, and MaxQuestionTypeBytes cap the
// three string fields of one answer element, checked in bytes after
// stringish coercion (design spec §2.5). Combined with MaxAnswers this
// bounds a stored response row to a few MB, which matters because every
// amend rewrites the whole row inside one immediate transaction that holds
// the process-wide write lock (design spec §2.6): an unbounded row would
// serialize every other survey write behind copying it.
const (
	MaxAnswerBytes        = 4096
	MaxQuestionLabelBytes = 1024
	MaxQuestionTypeBytes  = 64
)

// MaxIdentifierLen caps a response's user_identifier and stop_identifier in
// bytes (design spec sections 2.5, 2.7); the rider API and import share it.
const MaxIdentifierLen = 255

// ParseAnswers decodes the responses parameter: a string holding a JSON
// array of objects (spec §7.2). Structure is strict -- anything that is not
// an array of objects each carrying an integral question_id is
// ErrMalformedAnswers. Values are lenient, matching the reference's
// attribute coercion: answer, question_type and question_label become
// strings (numbers and booleans stringified, null/absent -> "", arrays and
// objects kept as compact JSON text), extra keys are dropped, and a repeated question_id keeps its first position with its
// last value so the caller always sees one answer per question. Each of the
// three string fields is capped (MaxAnswerBytes, MaxQuestionLabelBytes,
// MaxQuestionTypeBytes); exceeding any one is ErrAnswerTooLong.
func ParseAnswers(raw string) ([]Answer, error) {
	var elems []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &elems); err != nil || elems == nil {
		return nil, ErrMalformedAnswers
	}
	out := make([]Answer, 0, len(elems))
	index := make(map[int64]int, len(elems))
	for _, elem := range elems {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(elem, &fields); err != nil || fields == nil {
			return nil, ErrMalformedAnswers
		}
		id, ok := questionID(fields["question_id"])
		if !ok {
			return nil, ErrMalformedAnswers
		}
		a := Answer{
			QuestionID:    id,
			QuestionType:  stringish(fields["question_type"]),
			QuestionLabel: stringish(fields["question_label"]),
			Answer:        stringish(fields["answer"]),
		}
		if len(a.Answer) > MaxAnswerBytes || len(a.QuestionLabel) > MaxQuestionLabelBytes || len(a.QuestionType) > MaxQuestionTypeBytes {
			return nil, ErrAnswerTooLong
		}
		if i, seen := index[id]; seen {
			out[i] = a
			continue
		}
		index[id] = len(out)
		out = append(out, a)
	}
	if len(out) > MaxAnswers {
		return nil, ErrTooManyAnswers
	}
	return out, nil
}

// questionID accepts an integral JSON number within (-2^53, 2^53), or a string
// that strconv.ParseInt accepts after trimming; anything else (absent, null,
// 1.5, 1.0000000000000001, 1e-400, "abc") is malformed.
func questionID(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return 0, false
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return 0, false
	}
	switch t := v.(type) {
	case json.Number:
		// Validate integrality directly on the raw JSON number token before any
		// float64 conversion so values like 1.0000000000000001 or 1e-400 cannot
		// round or underflow onto an adjacent integer. Keep the (-2^53, 2^53)
		// bound because 2^53 and 2^53+1 collapse in float64 decoders elsewhere.
		n, ok := jsonnum.ParseInt64(t.String())
		if !ok || n > maxSafeJSONInt || n < -maxSafeJSONInt {
			return 0, false
		}
		return n, true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

// stringish coerces a JSON value to its string form: strings as-is,
// numbers and booleans formatted, null and absent "". An array or object
// (a client sending a native checkbox list rather than the string form
// both shipped apps use) is kept as its compact JSON text: the server never
// interprets answers, and an answer that vanishes with a 201 is the one
// outcome an agency cannot detect.
func stringish(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	case nil:
		return ""
	default:
		var b bytes.Buffer
		if err := json.Compact(&b, raw); err != nil {
			return ""
		}
		return b.String()
	}
}

// MergeAnswers applies an amend (spec §7.2): an incoming answer replaces the
// stored answer with the same question_id in place; other stored answers
// are kept; new question_ids are appended in incoming order. Neither input
// is mutated.
func MergeAnswers(stored, incoming []Answer) []Answer {
	out := make([]Answer, 0, len(stored)+len(incoming))
	index := make(map[int64]int, len(stored))
	for _, a := range stored {
		index[a.QuestionID] = len(out)
		out = append(out, a)
	}
	for _, a := range incoming {
		if i, ok := index[a.QuestionID]; ok {
			out[i] = a
			continue
		}
		index[a.QuestionID] = len(out)
		out = append(out, a)
	}
	return out
}
