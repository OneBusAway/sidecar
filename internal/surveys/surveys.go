// Package surveys is the domain for spec §7: agency-authored rider
// questionnaires and the incremental responses riders submit to them. The
// package is pure -- types, validation, answer parsing and merging, wire
// formatting -- so every contract in the design spec is testable without a
// database or an HTTP server. Storage lives behind Repository.
package surveys

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"
)

var (
	// ErrNotFound is returned for an unknown study, survey, or response id.
	// Callers know which entity they asked for; the HTTP layer maps it to
	// the entity-specific 404 body (design spec §2.7).
	ErrNotFound = errors.New("not found")
	// ErrUnknownQuestion blocks a write whose document names a question id
	// that is not this survey's (or names one twice, or names any on
	// create): ids are server-owned, and a wrong one would silently rebind
	// stored answers (migration design spec section 2.7). The HTTP layer
	// maps it to 422.
	ErrUnknownQuestion = errors.New("question id does not belong to this survey")
	// ErrMalformedAnswers is the reference implementation's exact message
	// for a responses parameter that is not a JSON-array string of objects
	// (design spec §2.5); the HTTP layer writes err.Error() to the wire.
	ErrMalformedAnswers = errors.New("responses must be a JSON-encoded array of answer objects")
	// ErrTooManyAnswers is the MaxAnswers cap (design spec §2.5, §2.6).
	ErrTooManyAnswers = errors.New("responses has too many answers")
	// ErrTooManyResponses is the per-rider cap on creates (SC-09): one
	// rider may not exceed the survey's per-rider limit. The HTTP layer
	// maps it to 422.
	ErrTooManyResponses = errors.New("user identifier has already responded to this survey")
	// ErrAnswerTooLong is the per-field byte cap on one answer element
	// (design spec §2.5, §2.6).
	ErrAnswerTooLong = errors.New("responses contains an answer that is too long")
	// ErrInvalid is returned (wrapped) when domain validation rejects a survey
	// definition or window. Callers match it with errors.Is; the HTTP admin
	// layer maps it to 422.
	ErrInvalid = errors.New("invalid survey")
)

// ValidationError is a domain validation failure wrapping ErrInvalid while
// preserving the caller-facing validation message.
type ValidationError struct {
	Reason error
}

// Error returns the caller-facing validation reason.
func (e *ValidationError) Error() string { return e.Reason.Error() }

// Unwrap exposes both ErrInvalid and the underlying Reason to errors.Is / errors.As.
func (e *ValidationError) Unwrap() []error { return []error{ErrInvalid, e.Reason} }

// Invalid wraps err as a *ValidationError so callers can match ErrInvalid with
// errors.Is while preserving the bare validation error text.
func Invalid(err error) error {
	if err == nil {
		return nil
	}
	var ve *ValidationError
	if errors.As(err, &ve) {
		return err
	}
	return &ValidationError{Reason: err}
}

// Study is a questionnaire collection authored by an agency for a region.
type Study struct {
	ID          int64
	RegionID    int64
	Name        string
	Description string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Survey is one questionnaire as stored. Questions is in position order
// and Study is populated on every read, because the iOS client rejects a
// survey without a study object (design spec §2.3).
type Survey struct {
	ID                      int64
	StudyID                 int64
	Name                    string
	Available               bool
	StartTime               *time.Time // both nil or both set (design spec §2.4)
	EndTime                 *time.Time
	ShowOnMap               bool
	ShowOnStops             bool
	AlwaysVisible           bool
	AllowsMultipleResponses bool
	// RequireStopIDInResponse makes the rider create refuse a response
	// without a stop_identifier (OBACloud parity).
	RequireStopIDInResponse bool
	VisibleStopList         []string // nil = everywhere; never empty (design spec §2.11)
	VisibleRouteList        []string
	Questions               []Question
	Study                   Study
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// Question is a single question in a survey, with its content and metadata.
type Question struct {
	ID       int64
	Position int64
	Required bool
	Content  Content
}

// Answer is one element of the responses array, stored verbatim as
// strings: the two apps disagree on the checkbox answer format and the
// server never interprets it (design spec §2.5).
type Answer struct {
	QuestionID    int64  `json:"question_id"`
	QuestionType  string `json:"question_type"`
	QuestionLabel string `json:"question_label"`
	Answer        string `json:"answer"`
}

// Response is a rider's submission of answers to a survey.
type Response struct {
	ID             int64
	SurveyID       int64
	PublicID       string
	UserIdentifier string
	StopIdentifier string   // "" = absent
	StopLatitude   *float64 // nil = absent
	StopLongitude  *float64
	Answers        []Answer
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// ResponseCursor is a position in ListResponses' order: the CreatedAt (epoch
// seconds) and ID of the last response already read. The zero value is the
// start.
type ResponseCursor struct {
	CreatedAtUnix int64
	ID            int64
}

// Started reports whether the cursor names a position past the start.
func (c ResponseCursor) Started() bool { return c != ResponseCursor{} }

// CursorAfter is the cursor positioned just after r.
func CursorAfter(r Response) ResponseCursor {
	return ResponseCursor{CreatedAtUnix: r.CreatedAt.Unix(), ID: r.ID}
}

// NewResponse is what the create endpoint hands the repository. PublicID is
// minted by the caller (securetoken) so the repository never needs an
// entropy source.
type NewResponse struct {
	SurveyID       int64
	PublicID       string
	UserIdentifier string
	StopIdentifier string
	StopLatitude   *float64
	StopLongitude  *float64
	Answers        []Answer
}

// QuestionDefinition is one question in an authoring document; position is
// implied by array order (design spec §2.13). ID, when set on an edit, is
// the stored question this entry keeps: apps persist question ids, so an
// edit that changes one question must not renumber the rest. An entry
// without an id is a new question.
type QuestionDefinition struct {
	ID       *int64  `json:"id,omitempty"`
	Required bool    `json:"required"`
	Content  Content `json:"content"`
}

// Definition is the authoring document of design spec §2.13 -- the wire
// Survey minus every server-owned key, plus Available.
type Definition struct {
	Name                    string
	Available               bool
	StartTime               *time.Time
	EndTime                 *time.Time
	ShowOnMap               bool
	ShowOnStops             bool
	AlwaysVisible           bool
	AllowsMultipleResponses bool
	RequireStopIDInResponse bool
	VisibleStopList         []string
	VisibleRouteList        []string
	Questions               []QuestionDefinition
}

// StudyPatch carries optional partial updates to a study's mutable fields.
// A nil field leaves the stored value untouched; a non-nil field overwrites it.
type StudyPatch struct {
	Name        *string
	Description *string
}

// Repository is the storage contract. Implementations are safe for
// concurrent use; CreateSurvey, UpdateSurvey, DeleteSurvey and
// AmendResponse each run in one write transaction (design spec §2.6, §3.2).
type Repository interface {
	CreateStudy(ctx context.Context, regionID int64, name, description string, now time.Time) (Study, error)
	GetStudy(ctx context.Context, id int64) (Study, error) // ErrNotFound
	ListStudies(ctx context.Context, regionID int64) ([]Study, error)
	// UpdateStudy renames a study. The region is a query condition, so a
	// study in another region is ErrNotFound and nothing is written
	// (design spec section 3.2).
	UpdateStudy(ctx context.Context, regionID, id int64, name, description string, now time.Time) (Study, error)
	// PatchStudy atomically applies non-nil fields in patch onto the study
	// inside one write transaction, scoped to regionID. Returns ErrNotFound if
	// no matching study exists in that region (design spec section 3.2).
	PatchStudy(ctx context.Context, regionID, id int64, patch StudyPatch, now time.Time) (Study, error)
	// DeleteStudy removes a study with its surveys, their questions and
	// their responses (Postgres parity). The region is a query condition,
	// so a study in another region is ErrNotFound and nothing is deleted.
	DeleteStudy(ctx context.Context, regionID, id int64) error

	// CreateSurvey refuses a definition whose questions carry ids with
	// ErrUnknownQuestion: question ids are server-owned and there is
	// nothing to keep on a create, and refuses an invalid window with ErrInvalid.
	CreateSurvey(ctx context.Context, studyID int64, def Definition, now time.Time) (Survey, error) // ErrNotFound for the study, ErrUnknownQuestion, ErrInvalid
	// CreateSurveyInRegion is CreateSurvey with the study's region as a
	// JOIN condition: a study_id that arrived in a request body but belongs
	// to another region is ErrNotFound. Body-borne ids never go through a
	// load-then-compare. Question ids are refused as in CreateSurvey and
	// invalid windows return ErrInvalid.
	CreateSurveyInRegion(ctx context.Context, regionID, studyID int64, def Definition, now time.Time) (Survey, error)
	GetSurvey(ctx context.Context, id int64) (Survey, error)           // ErrNotFound; with Questions and Study
	ListSurveys(ctx context.Context, regionID int64) ([]Survey, error) // every survey, authoring
	// ListSurveysWithCounts lists one region's surveys together with each
	// survey's response count from a single consistent read snapshot.
	ListSurveysWithCounts(ctx context.Context, regionID int64) ([]SurveyWithCount, error)
	ListActiveSurveys(ctx context.Context, regionID int64, now time.Time) ([]Survey, error) // spec §7.1 filter
	// UpdateSurvey replaces the question set only when it differs from the
	// stored one. A question the document names by id keeps that id; one
	// without an id is new; a stored question the document omits is
	// deleted; positions follow document order. An id that is not this
	// survey's -- or named twice -- is ErrUnknownQuestion. Responses do not
	// freeze the questions (Postgres parity): each stored answer snapshots
	// its question's label and type.
	UpdateSurvey(ctx context.Context, id int64, def Definition, now time.Time) (Survey, error) // ErrNotFound, ErrUnknownQuestion, ErrInvalid
	// DeleteSurvey removes the survey with its questions and responses.
	DeleteSurvey(ctx context.Context, id int64) error // ErrNotFound
	// DeleteSurveyIfEmpty deletes a survey only if it has no responses.
	// A nonzero count means the deletion was refused. The response count
	// and deletion are atomic with respect to response creation.
	DeleteSurveyIfEmpty(ctx context.Context, id int64) (responses int64, err error) // ErrNotFound
	CountResponses(ctx context.Context, surveyID int64) (int64, error)
	// CountResponsesByUser counts one rider's responses to one survey (the
	// per-rider cap on creates).
	CountResponsesByUser(ctx context.Context, surveyID int64, userIdentifier string) (int64, error)

	CreateResponse(ctx context.Context, in NewResponse, now time.Time) (Response, error) // ErrNotFound for the survey
	// CreateResponseCapped is CreateResponse with an atomic per-rider cap
	// enforced inside the write transaction (not a separate
	// CountResponsesByUser pre-check): after the write lock is held, one
	// rider's existing responses to the survey are counted and, if already
	// at maxPerRider, nothing is inserted and ErrTooManyResponses is
	// returned. Concurrent creates from the same user can't race past the
	// cap. maxPerRider <= 0 means no cap. ErrNotFound for the survey.
	CreateResponseCapped(ctx context.Context, in NewResponse, now time.Time, maxPerRider int64) (Response, error)
	GetResponse(ctx context.Context, publicID string) (Response, error)                                     // ErrNotFound
	AmendResponse(ctx context.Context, publicID string, incoming []Answer, now time.Time) (Response, error) // ErrNotFound, ErrTooManyAnswers
	ListResponses(ctx context.Context, surveyID int64) ([]Response, error)
	// ResponseCoverage counts non-blank answers for each current question
	// and all submissions in one read snapshot. A foreign survey is ErrNotFound.
	ResponseCoverage(ctx context.Context, regionID, surveyID int64) (ResponseCoverage, error)
	// RadioChoiceCounts counts submissions for each current radio choice
	// of one survey in question and option order. Unknown surveys and
	// surveys outside regionID return ErrNotFound.
	RadioChoiceCounts(ctx context.Context, regionID, surveyID int64) ([]RadioChoiceCount, error)
	// ListResponsesPageWithCount returns one bounded page of ListResponses
	// (SC-21) -- at most limit responses strictly after the cursor in
	// ListResponses' (CreatedAt, ID) order -- paired with the survey's total
	// response count from a single consistent read snapshot.
	ListResponsesPageWithCount(ctx context.Context, surveyID int64, after ResponseCursor, limit int) ([]Response, int64, error)
	// ListResponsesOffsetWithCount returns one offset page in ListResponses'
	// order paired with the survey's total response count from a single
	// consistent read snapshot.
	ListResponsesOffsetWithCount(ctx context.Context, surveyID int64, limit, offset int) ([]Response, int64, error)
	// ExportResponsesSnapshot runs fn inside a single read snapshot so every
	// bounded page fetched through nextPage observes the same committed state.
	ExportResponsesSnapshot(ctx context.Context, surveyID int64, fn func(nextPage func(after ResponseCursor, limit int) ([]Response, error)) error) error
	// GetResponseInRegion resolves one response through its survey's study's
	// region, in a single query.
	GetResponseInRegion(ctx context.Context, regionID int64, publicID string) (Response, error)
}

// QuestionCoverage counts the responses with a non-blank answer for one
// current survey question.
type QuestionCoverage struct {
	QuestionID int64
	Answered   int64
}

// ResponseCoverage pairs the number of submissions with each current
// question's coverage, in survey question order.
type ResponseCoverage struct {
	Responses int64
	Questions []QuestionCoverage
}

// RadioChoiceCount counts submissions that selected a current radio option.
type RadioChoiceCount struct {
	QuestionID int64
	Choice     string
	Responses  int64
}

// SurveyWithCount pairs a survey definition with its response count from a
// single read snapshot.
type SurveyWithCount struct {
	Survey        Survey
	ResponseCount int64
}

// ActiveAt reports whether the survey is one the rider-facing list shows at
// now (spec §7.1): available, and inside its window when one is set, both
// bounds inclusive at whole-second precision like ListActiveSurveys.
func (s Survey) ActiveAt(now time.Time) bool {
	if !s.Available {
		return false
	}
	sec := now.Unix()
	if s.StartTime != nil && s.StartTime.Unix() > sec {
		return false
	}
	if s.EndTime != nil && s.EndTime.Unix() < sec {
		return false
	}
	return true
}

// canonicalJSON is the one place json.RawMessage values are normalized, so
// equality comparisons (QuestionsEqual) and stored bytes never depend on
// the author's whitespace or escaping. It produces exactly the bytes
// encoding/json will emit for the value when the row is stored (compact,
// with <, >, & HTML-escaped), which is what a later read hands back to
// ContentEqual. Empty or a JSON null in, nil out: "sdk_configuration_values":
// null is how a document spells "unset", the same as the targeting lists.
func canonicalJSON(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	return b, nil
}
