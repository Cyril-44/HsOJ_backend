package api

import (
	"errors"
	"net/url"
	"time"
)

func parseDirectoryDates(values url.Values) (*time.Time, *time.Time, error) {
	parse := func(key string) (*time.Time, error) {
		raw := values.Get(key)
		if raw == "" {
			return nil, nil
		}
		value, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, errors.New(key + " must be RFC3339")
		}
		value = value.UTC()
		return &value, nil
	}
	from, err := parse("createdFrom")
	if err != nil {
		return nil, nil, err
	}
	before, err := parse("createdBefore")
	if err != nil {
		return nil, nil, err
	}
	if from != nil && before != nil && !from.Before(*before) {
		return nil, nil, errors.New("createdFrom must be earlier than createdBefore")
	}
	return from, before, nil
}

func validSubmissionListStatus(value string) bool {
	switch value {
	case "accepted", "wrong_answer", "time_limit_exceeded", "memory_limit_exceeded", "output_limit_exceeded", "runtime_error", "compile_error", "system_error", "uke", "skipped", "pending", "queued", "running", "submitted":
		return true
	default:
		return false
	}
}
