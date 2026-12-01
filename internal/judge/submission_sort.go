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

// ParseSubmissionSort parses single-problem submission ordering keys.
// Accepts up to 7 distinct keys; unknown or duplicate keys are rejected.
func ParseSubmissionSort(raw string) ([]SubmissionSort, error) {
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) > 7 {
		return nil, ErrInvalidSubmission
	}
	out := []SubmissionSort{}
	seen := map[string]bool{}
	for _, part := range parts {
		pair := strings.Split(part, ":")
		if len(pair) != 2 || seen[pair[0]] || (pair[1] != "asc" && pair[1] != "desc") {
			return nil, ErrInvalidSubmission
		}
		switch pair[0] {
		case "createdAt", "score", "totalTimeMs", "maxTimeMs", "peakMemoryKb", "codeBytes", "language":
		default:
			return nil, ErrInvalidSubmission
		}
		seen[pair[0]] = true
		out = append(out, SubmissionSort{pair[0], pair[1] == "desc"})
	}
	return out, nil
}

func sortSubmissionViews(items []SubmissionView, order []SubmissionSort) {
	metricHidden := func(item SubmissionView) bool {
		r := item.CurrentRevision
		return item.ResultVisibility == "compile_only" || (r.Status != SubmissionStatusDone && r.Status != SubmissionStatusFailed) || r.VerdictCode == "compile_error" || r.VerdictCode == "system_error"
	}
	compareKey := func(a, b SubmissionView, key SubmissionSort) int {
		applyOrder := func(c int) int {
			if key.Desc {
				return -c
			}
			return c
		}
		switch key.Field {
		case "createdAt":
			return applyOrder(a.CreatedAt.Compare(b.CreatedAt))
		case "score":
			aok := a.ResultVisibility != "compile_only" && (a.CurrentRevision.Status == SubmissionStatusDone || a.CurrentRevision.Status == SubmissionStatusFailed)
			bok := b.ResultVisibility != "compile_only" && (b.CurrentRevision.Status == SubmissionStatusDone || b.CurrentRevision.Status == SubmissionStatusFailed)
			if aok != bok {
				if aok {
					return -1
				}
				return 1
			}
			if !aok {
				return 0
			}
			return applyOrder(cmp.Compare(a.CurrentRevision.Score, b.CurrentRevision.Score))
		case "totalTimeMs", "maxTimeMs", "peakMemoryKb":
			aok := !metricHidden(a)
			bok := !metricHidden(b)
			if aok != bok {
				if aok {
					return -1
				}
				return 1
			}
			if !aok {
				return 0
			}
			var av, bv int64
			switch key.Field {
			case "totalTimeMs":
				av, bv = a.CurrentRevision.TotalTimeMS, b.CurrentRevision.TotalTimeMS
			case "maxTimeMs":
				av, bv = a.CurrentRevision.MaxTimeMS, b.CurrentRevision.MaxTimeMS
			default:
				av, bv = a.CurrentRevision.PeakMemoryKB, b.CurrentRevision.PeakMemoryKB
			}
			return applyOrder(cmp.Compare(av, bv))
		case "codeBytes":
			aok := a.CodeBytes > 0
			bok := b.CodeBytes > 0
			if aok != bok {
				if aok {
					return -1
				}
				return 1
			}
			if !aok {
				return 0
			}
			return applyOrder(cmp.Compare(a.CodeBytes, b.CodeBytes))
		case "language":
			al := strings.ToLower(strings.TrimSpace(a.Language))
			bl := strings.ToLower(strings.TrimSpace(b.Language))
			aok := al != "" && al != "output_only"
			bok := bl != "" && bl != "output_only"
			if aok != bok {
				if aok {
					return -1
				}
				return 1
			}
			if !aok {
				return 0
			}
			return applyOrder(strings.Compare(al, bl))
		default:
			return 0
		}
	}
	slices.SortFunc(items, func(a, b SubmissionView) int {
		for _, key := range order {
			if c := compareKey(a, b, key); c != 0 {
				return c
			}
		}
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(b.ID.String(), a.ID.String())
	})
}
