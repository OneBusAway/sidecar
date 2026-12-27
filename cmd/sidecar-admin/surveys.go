package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/OneBusAway/sidecar/internal/regions"
	"github.com/OneBusAway/sidecar/internal/store/sqlite"
	"github.com/OneBusAway/sidecar/internal/surveys"
)

// ---------------------------------------------------------------------------
// study
// ---------------------------------------------------------------------------

func runStudy(ctx context.Context, stdout io.Writer, store *sqlite.Store, now time.Time, args []string) error {
	if len(args) == 0 {
		return errors.New("study requires a subcommand: create, list")
	}
	switch args[0] {
	case "create":
		return studyCreate(ctx, stdout, store, now, args[1:])
	case "list":
		return studyList(ctx, stdout, store, args[1:])
	default:
		return fmt.Errorf("unknown study subcommand %q", args[0])
	}
}

func studyCreate(ctx context.Context, stdout io.Writer, store *sqlite.Store, now time.Time, args []string) error {
	fs := flag.NewFlagSet("study create", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	regionID := fs.Int64("region", 0, "region id (required)")
	name := fs.String("name", "", "study name (required)")
	description := fs.String("description", "", "study description")
	if err := parseSubcommandFlags(fs, args); err != nil {
		return err
	}
	seen := visitedFlags(fs)
	if !seen["region"] || !seen["name"] {
		return errors.New("study create requires --region and --name")
	}
	if strings.TrimSpace(*name) == "" {
		return errors.New("study create: --name cannot be blank")
	}
	if _, err := store.Regions().Get(ctx, *regionID); err != nil {
		return fmt.Errorf("study create: %w", err)
	}
	st, err := store.Surveys().CreateStudy(ctx, *regionID, strings.TrimSpace(*name), strings.TrimSpace(*description), now)
	if err != nil {
		return fmt.Errorf("study create: %w", err)
	}
	fmt.Fprintf(stdout, "created study %d\n", st.ID)
	return nil
}

func studyList(ctx context.Context, stdout io.Writer, store *sqlite.Store, args []string) error {
	fs := flag.NewFlagSet("study list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	regionID := fs.Int64("region", 0, "region id (required)")
	if err := parseSubcommandFlags(fs, args); err != nil {
		return err
	}
	if !visitedFlags(fs)["region"] {
		return errors.New("study list requires --region")
	}
	list, err := store.Surveys().ListStudies(ctx, *regionID)
	if err != nil {
		return fmt.Errorf("study list: %w", err)
	}
	for _, st := range list {
		fmt.Fprintf(stdout, "%d\tregion=%d\t%s\t%s\n", st.ID, st.RegionID, st.Name, st.Description)
	}
	return nil
}

// ---------------------------------------------------------------------------
// survey
// ---------------------------------------------------------------------------

func runSurvey(ctx context.Context, stdin io.Reader, stdout io.Writer, store *sqlite.Store, now time.Time, args []string) error {
	if len(args) == 0 {
		return errors.New("survey requires a subcommand: create, list, show, edit, delete, responses")
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "create":
		return surveyCreate(ctx, stdin, stdout, store, now, rest)
	case "list":
		return surveyList(ctx, stdout, store, rest)
	case "show":
		return surveyShow(ctx, stdout, store, rest)
	case "delete":
		return surveyDelete(ctx, store, rest)
	case "responses":
		return surveyResponses(ctx, stdout, store, rest)
	default:
		return fmt.Errorf("unknown survey subcommand %q", cmd)
	}
}

// maxSurveyDocBytes matches adminSurveysHandler's 256 KB cap on a survey
// authoring document: generous headroom for large surveys while refusing
// runaway stdin or pasted payloads before they reach storage.
const maxSurveyDocBytes = 256 << 10

// readDocument loads a single survey document (surveys.Document, design
// spec 2.13) of at most maxSurveyDocBytes from path, or stdin for "-". Unknown
// fields and trailing content after the object are rejected.
func readDocument(stdin io.Reader, path string) (surveys.Document, error) {
	r := stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return surveys.Document{}, err
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	var doc surveys.Document
	if err := decodeSingleJSON(r, maxSurveyDocBytes, &doc); err != nil {
		return surveys.Document{}, fmt.Errorf("parse survey document: %w", err)
	}
	return doc, nil
}

// definitionFromDocument converts a document to a validated Definition via
// the shared codec (internal/surveys/codec.go), so the CLI and POST/PUT
// /surveys cannot drift on defaults. Dates go through parseInstant with the
// region, so the explicit-offset rule and its timezone hint carry over from
// alert create.
func definitionFromDocument(doc surveys.Document, region regions.Region) (surveys.Definition, error) {
	return surveys.DefinitionFromDocument(doc, func(s string) (time.Time, error) {
		return parseInstant(s, region)
	})
}

// wrapSurveyErr is wrapAlertErr for surveys: "survey show 7: survey not
// found" rather than "survey show 7: sqlite: get survey 7: not found".
func wrapSurveyErr(op string, id int64, err error) error {
	return wrapNotFound(op, id, err, surveys.ErrNotFound, "survey ")
}

// regionForStudy resolves the region a study belongs to, for parseInstant's
// explicit-offset check and timezone hint.
func regionForStudy(ctx context.Context, store *sqlite.Store, studyID int64) (regions.Region, error) {
	st, err := store.Surveys().GetStudy(ctx, studyID)
	if err != nil {
		return regions.Region{}, fmt.Errorf("study %d: %w", studyID, err)
	}
	reg, err := store.Regions().Get(ctx, st.RegionID)
	if err != nil {
		return regions.Region{}, fmt.Errorf("region %d: %w", st.RegionID, err)
	}
	return reg, nil
}

func surveyCreate(ctx context.Context, stdin io.Reader, stdout io.Writer, store *sqlite.Store, now time.Time, args []string) error {
	fs := flag.NewFlagSet("survey create", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	studyID := fs.Int64("study", 0, "study id (required)")
	file := fs.String("file", "", "survey document path, or - for stdin (required)")
	if err := parseSubcommandFlags(fs, args); err != nil {
		return err
	}
	seen := visitedFlags(fs)
	if !seen["study"] || !seen["file"] {
		return errors.New("survey create requires --study and --file")
	}
	reg, err := regionForStudy(ctx, store, *studyID)
	if err != nil {
		return fmt.Errorf("survey create: %w", err)
	}
	doc, err := readDocument(stdin, *file)
	if err != nil {
		return fmt.Errorf("survey create: %w", err)
	}
	def, err := definitionFromDocument(doc, reg)
	if err != nil {
		return fmt.Errorf("survey create: %w", err)
	}
	s, err := store.Surveys().CreateSurvey(ctx, *studyID, def, now)
	if err != nil {
		return fmt.Errorf("survey create: %w", err)
	}
	fmt.Fprintf(stdout, "created survey %d\n", s.ID)
	return nil
}

func surveyList(ctx context.Context, stdout io.Writer, store *sqlite.Store, args []string) error {
	fs := flag.NewFlagSet("survey list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	regionID := fs.Int64("region", 0, "region id (required)")
	if err := parseSubcommandFlags(fs, args); err != nil {
		return err
	}
	if !visitedFlags(fs)["region"] {
		return errors.New("survey list requires --region")
	}
	reg, err := store.Regions().Get(ctx, *regionID)
	if err != nil {
		return fmt.Errorf("survey list: %w", err)
	}
	list, err := store.Surveys().ListSurveysWithCounts(ctx, *regionID)
	if err != nil {
		return fmt.Errorf("survey list: %w", err)
	}
	for _, it := range list {
		s, n := it.Survey, it.ResponseCount
		window := "always"
		if s.StartTime != nil && s.EndTime != nil {
			window = formatInZone(*s.StartTime, reg.Timezone) + " .. " + formatInZone(*s.EndTime, reg.Timezone)
		}
		fmt.Fprintf(stdout, "%d\tstudy=%d\tavailable=%t\tresponses=%d\twindow=%s\t%s\n",
			s.ID, s.StudyID, s.Available, n, window, s.Name)
	}
	return nil
}

func surveyShow(ctx context.Context, stdout io.Writer, store *sqlite.Store, args []string) error {
	id, err := parseSingleIDArg("survey show", "survey", args)
	if err != nil {
		return err
	}
	s, err := store.Surveys().GetSurvey(ctx, id)
	if err != nil {
		return wrapSurveyErr("survey show", id, err)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err = enc.Encode(surveys.DocumentFromSurvey(s)); err != nil {
		return fmt.Errorf("survey show %d: %w", id, err)
	}
	_, err = stdout.Write(buf.Bytes())
	return err
}

type surveyEditOptions struct {
	id     int64
	file   string
	dryRun bool
}

func parseSurveyEdit(args []string) (surveyEditOptions, error) {
	fs := flag.NewFlagSet("survey edit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	file := fs.String("file", "", "survey document path, or - for stdin (required)")
	dryRun := fs.Bool("dry-run", false, "validate the edit and preview question ID changes without writing")
	id, err := parseIDAndFlags("survey edit", "survey", fs, args)
	if err != nil {
		return surveyEditOptions{}, err
	}
	if !visitedFlags(fs)["file"] {
		return surveyEditOptions{}, errors.New("survey edit requires --file")
	}
	return surveyEditOptions{id: id, file: *file, dryRun: *dryRun}, nil
}

func surveyEditDefinition(ctx context.Context, stdin io.Reader, store *sqlite.Store, options surveyEditOptions) (surveys.Survey, surveys.Definition, error) {
	id := options.id
	current, err := store.Surveys().GetSurvey(ctx, id)
	if err != nil {
		return surveys.Survey{}, surveys.Definition{}, wrapSurveyErr("survey edit", id, err)
	}
	reg, err := regionForStudy(ctx, store, current.StudyID)
	if err != nil {
		return surveys.Survey{}, surveys.Definition{}, fmt.Errorf("survey edit %d: %w", id, err)
	}
	doc, err := readDocument(stdin, options.file)
	if err != nil {
		return surveys.Survey{}, surveys.Definition{}, fmt.Errorf("survey edit %d: %w", id, err)
	}
	def, err := definitionFromDocument(doc, reg)
	if err != nil {
		return surveys.Survey{}, surveys.Definition{}, fmt.Errorf("survey edit %d: %w", id, err)
	}
	return current, def, nil
}

func surveyEdit(ctx context.Context, stdin io.Reader, stdout io.Writer, store *sqlite.Store, now time.Time, options surveyEditOptions) error {
	current, def, err := surveyEditDefinition(ctx, stdin, store, options)
	if err != nil {
		return err
	}
	if !options.dryRun {
		if _, err = store.Surveys().UpdateSurvey(ctx, options.id, def, now); err != nil {
			return wrapSurveyErr("survey edit", options.id, err)
		}
		return nil
	}
	plan, err := surveys.PlanQuestionEdit(current.Questions, def.Questions)
	if err != nil {
		return wrapSurveyErr("survey edit", options.id, err)
	}
	_, err = fmt.Fprintf(stdout, "dry run: survey %d is valid (no changes saved)\nretained question IDs: %v\nremoved question IDs: %v\nnew questions: %d\n",
		options.id, plan.RetainedIDs, plan.RemovedIDs, plan.NewQuestions)
	return err
}

func surveyDelete(ctx context.Context, store *sqlite.Store, args []string) error {
	fs := flag.NewFlagSet("survey delete", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	force := fs.Bool("force", false, "delete the survey even though it has responses (they are deleted with it)")
	id, err := parseIDAndFlags("survey delete", "survey", fs, args)
	if err != nil {
		return err
	}
	if *force {
		if deleteErr := store.Surveys().DeleteSurvey(ctx, id); deleteErr != nil {
			return wrapSurveyErr("survey delete", id, deleteErr)
		}
		return nil
	}
	// The repository checks for responses and deletes in one transaction.
	n, err := store.Surveys().DeleteSurveyIfEmpty(ctx, id)
	if err != nil {
		return wrapSurveyErr("survey delete", id, err)
	}
	if n > 0 {
		return fmt.Errorf("survey delete %d: survey has %d response(s), which would be deleted with it; pass --force to delete anyway", id, n)
	}
	return nil
}

// surveyResponses streams the survey's responses as long-format CSV or
// JSON Lines from a single snapshot.
func surveyResponses(ctx context.Context, stdout io.Writer, store *sqlite.Store, args []string) error {
	const op = "survey responses"
	fs := flag.NewFlagSet(op, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "csv", "response export format: csv or jsonl")
	since := fs.String("since", "", "include responses created at or after this RFC 3339 instant")
	before := fs.String("before", "", "include responses created before this RFC 3339 instant")
	id, err := parseIDAndFlags(op, "survey", fs, args)
	if err != nil {
		return err
	}
	if *format != "csv" && *format != "jsonl" {
		return errors.New("survey responses: --format must be csv or jsonl")
	}
	window, err := surveys.ParseResponseExportWindow(*since, *before)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	repo := store.Surveys()
	s, err := repo.GetSurvey(ctx, id)
	if err != nil {
		return wrapSurveyErr(op, id, err)
	}
	err = repo.ExportResponsesSnapshot(ctx, id, window, func(nextPage func(surveys.ResponseCursor, int) ([]surveys.Response, error)) error {
		pages := func(yield func([]surveys.Response) error) error {
			return exportPages(nextPage, surveys.CursorAfter, yield)
		}
		if *format == "jsonl" {
			return surveys.StreamResponsesJSONL(stdout, pages)
		}
		return surveys.StreamResponsesCSV(stdout, s, pages)
	})
	if err != nil {
		return fmt.Errorf("survey responses %d: %w", id, err)
	}
	return nil
}
