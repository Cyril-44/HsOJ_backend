package problem

import (
	"fmt"
	"regexp"
	"strings"
)

var submissionFilePattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)

func ValidSubmissionFileName(name string) bool {
	return submissionFilePattern.MatchString(name) && !strings.Contains(name, "..")
}

// OutputFiles exposes only submission names, never reference-answer metadata.
// Defaults use the published testcase order across all subtasks.
func OutputFiles(data TestDataRevision) ([]string, map[string]string) {
	names, byCase, seen := []string{}, map[string]string{}, map[string]bool{}
	ordinal := 0
	for _, group := range data.Groups {
		for _, item := range group.Cases {
			ordinal++
			name, _ := item.Config["submissionFile"].(string)
			if name == "" {
				name = fmt.Sprintf("answer%d.out", ordinal)
			}
			byCase[item.ID.String()] = name
			if !seen[name] {
				names = append(names, name)
				seen[name] = true
			}
		}
	}
	return names, byCase
}
