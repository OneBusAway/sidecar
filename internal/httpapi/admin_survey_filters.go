package httpapi

import (
	"errors"
	"net/url"
	"strconv"
	"time"

	"github.com/OneBusAway/sidecar/internal/surveys"
)

type surveyCatalogFilter struct {
	studyID int64
	state   string
}

func parseSurveyCatalogFilter(query url.Values) (surveyCatalogFilter, error) {
	var filter surveyCatalogFilter
	if values, present := query["study_id"]; present {
		if len(values) != 1 {
			return filter, errors.New("study_id must be specified once")
		}
		id, err := strconv.ParseInt(values[0], 10, 64)
		if err != nil || id <= 0 {
			return filter, errors.New("study_id must be a positive integer")
		}
		filter.studyID = id
	}
	if values, present := query["state"]; present {
		if len(values) != 1 {
			return filter, errors.New("state must be specified once")
		}
		switch values[0] {
		case "active", "scheduled", "ended", "unavailable":
			filter.state = values[0]
		default:
			return filter, errors.New("state must be active, scheduled, ended or unavailable")
		}
	}
	return filter, nil
}

func (f surveyCatalogFilter) matches(s surveys.Survey, now time.Time) bool {
	if f.studyID != 0 && f.studyID != s.StudyID {
		return false
	}
	switch f.state {
	case "active":
		return s.ActiveAt(now)
	case "scheduled":
		return s.Available && s.StartTime != nil && s.StartTime.Unix() > now.Unix()
	case "ended":
		return s.Available && s.EndTime != nil && s.EndTime.Unix() < now.Unix()
	case "unavailable":
		return !s.Available
	default:
		return true
	}
}
