package judge

import (
	"cmp"
	"slices"
	"strings"
)

type SubmissionSort struct {
	Field string `json:"field"`
	Desc  bool   `json:"desc"`
}

// Sort applies only within one problem. Unknown/duplicate keys are rejected.
func ParseSubmissionSort(raw string) ([]SubmissionSort, error) {
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) > 3 {
		return nil, ErrInvalidSubmission
	}
	out := []SubmissionSort{}
	seen := map[string]bool{}
	for _, part := range parts {
		pair := strings.Split(part, ":")
		if len(pair) != 2 || seen[pair[0]] || (pair[1] != "asc" && pair[1] != "desc") {
			return nil, ErrInvalidSubmission
		}
		if pair[0] != "totalTimeMs" && pair[0] != "maxTimeMs" && pair[0] != "peakMemoryKb" {
			return nil, ErrInvalidSubmission
		}
		seen[pair[0]] = true
		out = append(out, SubmissionSort{pair[0], pair[1] == "desc"})
	}
	return out, nil
}
func sortSubmissionViews(items []SubmissionView, order []SubmissionSort) {
	value := func(item SubmissionView, key string) (int64, bool) {
		r := item.CurrentRevision
		if item.ResultVisibility == "compile_only" || r.Status != SubmissionStatusDone && r.Status != SubmissionStatusFailed || r.VerdictCode == "compile_error" || r.VerdictCode == "system_error" {
			return 0, false
		}
		switch key {
		case "totalTimeMs":
			return r.TotalTimeMS, true
		case "maxTimeMs":
			return r.MaxTimeMS, true
		default:
			return r.PeakMemoryKB, true
		}
	}
	slices.SortFunc(items, func(a, b SubmissionView) int {
		for _, key := range order {
			av, aok := value(a, key.Field)
			bv, bok := value(b, key.Field)
			if aok != bok {
				if aok {
					return -1
				}
				return 1
			}
			if aok {
				c := cmp.Compare(av, bv)
				if key.Desc {
					c = -c
				}
				if c != 0 {
					return c
				}
			}
		}
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(b.ID.String(), a.ID.String())
	})
}
