package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/OneBusAway/sidecar/internal/store/sqlite"
	"github.com/OneBusAway/sidecar/internal/surveys"
)

func surveyCopy(ctx context.Context, stdout io.Writer, store *sqlite.Store, now time.Time, args []string) error {
	const op = "survey copy"
	fs := flag.NewFlagSet(op, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	name := fs.String("name", "", "name for the new draft survey (required)")
	id, err := parseIDAndFlags(op, "survey", fs, args)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*name) == "" {
		return errors.New(op + " requires a non-blank --name")
	}

	repo := store.Surveys()
	source, err := repo.GetSurvey(ctx, id)
	if err != nil {
		return wrapSurveyErr(op, id, err)
	}
	region, err := regionForStudy(ctx, store, source.StudyID)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	available := false
	doc := surveys.DocumentFromSurvey(source)
	doc.Name = *name
	doc.Available = &available
	doc.StartDate, doc.EndDate = nil, nil
	for i := range doc.Questions {
		doc.Questions[i].ID = nil
	}
	def, err := definitionFromDocument(doc, region)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}

	draft, err := repo.CreateSurvey(ctx, source.StudyID, def, now)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	_, err = fmt.Fprintf(stdout, "created survey %d\n", draft.ID)
	return err
}
