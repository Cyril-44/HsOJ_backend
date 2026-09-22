package judge

import "github.com/google/uuid"

// submissionState is the durable per-submission document (persist.go).
// The Redis-backed job queue and SSE subscribers are runtime-only.

type submissionState struct {
	Submission    Submission           `json:"submission"`
	Source        string               `json:"source"`
	PartnerSource string               `json:"partnerSource,omitempty"`
	Revisions     []SubmissionRevision `json:"revisions"`
	Current       uuid.UUID            `json:"currentRevisionId"`
	Jobs          map[string]string    `json:"jobs"` // jobID -> submissionID
}

type judgeSnapshot struct {
	Submissions []submissionState `json:"submissions"`
	NextSubID   int64             `json:"nextSubId"`
	Artifacts   map[string]string `json:"artifacts"` // fileID -> content (fallback store)
}

