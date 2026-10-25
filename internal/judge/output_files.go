package judge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"hsoj/internal/problem"
)

const MaxAnswerFileBytes = 64 << 20
const MaxAnswerTotalBytes = 128 << 20
const MaxAnswerFiles = 1000

type AnswerInput struct {
	Name string
	Data []byte
}

// SubmittedAnswer retains the immutable object reference and a bounded preview.
type SubmittedAnswer struct {
	Name      string `json:"name"`
	FileID    string `json:"fileId"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
	Preview   string `json:"preview"`
	Truncated bool   `json:"truncated"`
}

func validateAnswers(answers []AnswerInput, data problem.TestDataRevision) error {
	names, _ := problem.OutputFiles(data)
	if len(answers) == 0 || len(answers) > MaxAnswerFiles || len(answers) != len(names) {
		return fmt.Errorf("%w: required answer files: %s", ErrInvalidSubmission, strings.Join(names, ", "))
	}
	expected := map[string]bool{}
	for _, name := range names {
		expected[name] = true
	}
	total := 0
	for _, file := range answers {
		if !problem.ValidSubmissionFileName(file.Name) || !expected[file.Name] || len(file.Data) > MaxAnswerFileBytes {
			return fmt.Errorf("%w: invalid, duplicate or oversized answer file %q", ErrInvalidSubmission, file.Name)
		}
		delete(expected, file.Name)
		total += len(file.Data)
	}
	if total > MaxAnswerTotalBytes {
		return ErrInvalidSubmission
	}
	return nil
}

func answerDigest(answers []AnswerInput) string {
	files := append([]AnswerInput(nil), answers...)
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	hash := sha256.New()
	for _, file := range files {
		fmt.Fprintf(hash, "%d:%s:%d:", len(file.Name), file.Name, len(file.Data))
		hash.Write(file.Data)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func storeAnswers(ctx context.Context, objects ObjectStore, stored *StoredSubmission, answers []AnswerInput) error {
	for _, file := range answers {
		object, err := objects.Put(ctx, stored.UserID, stored.ProblemSlug, string(file.Data), "application/octet-stream")
		if err != nil {
			return err
		}
		prefix := file.Data
		if len(prefix) > artifactPreviewLimit+utf8.UTFMax {
			prefix = prefix[:artifactPreviewLimit+utf8.UTFMax]
		}
		preview, truncated := previewOf(strings.ToValidUTF8(string(prefix), "�"))
		stored.answers = append(stored.answers, SubmittedAnswer{
			Name: file.Name, FileID: object.ID, Bytes: object.Bytes, SHA256: object.SHA256,
			Preview: preview, Truncated: truncated || len(file.Data) > artifactPreviewLimit,
		})
	}
	return nil
}
