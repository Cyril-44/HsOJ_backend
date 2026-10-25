package domain

import (
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Countdown is a site-wide event on a calendar date, without a time zone.
// It belongs to the root domain so edits use the existing immutable history.
type Countdown struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	Date string    `json:"date"`
}

const MaxCountdowns = 20

func normalizeCountdowns(input []Countdown) ([]Countdown, error) {
	if len(input) > MaxCountdowns {
		return nil, ErrInvalidInput
	}
	out := make([]Countdown, len(input))
	seen := make(map[uuid.UUID]bool, len(input))
	for i, item := range input {
		item.Name = strings.TrimSpace(item.Name)
		date, err := time.Parse(time.DateOnly, item.Date)
		if item.ID == uuid.Nil || seen[item.ID] || item.Name == "" || utf8.RuneCountInString(item.Name) > 100 || err != nil || date.Year() < 1 {
			return nil, ErrInvalidInput
		}
		seen[item.ID] = true
		out[i] = item
	}
	return out, nil
}
