package api

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hsoj/internal/judge"
	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

func answerRequest(t *testing.T, path, token, metadata string, files []judge.AnswerInput) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("metadata", metadata); err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		part, err := writer.CreateFormFile("answers", file.Name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(file.Data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

func TestAnswerSubmissionMultipartAndPublicFileNames(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "answer-upload@example.com")
	created, err := s.problemService.CreateProblem(owner, problem.ProblemInput{
		Slug: "answer-upload", TypeCode: "output_only", Grants: []problem.GrantInput{{Subject: problem.SubjectSitewide, Permission: problem.PermissionView, Effect: problem.EffectAllow}},
		Branches:  []problem.LocalizedContent{{Branch: "Default", Language: "en-US", Title: "Output files"}},
		Languages: []problem.ProblemLanguage{}, TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, owner, created.Slug, created.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	publishTestdataFixture(t, s, owner, created.Slug, "output_only", []problem.DraftGroup{{
		Name: "answers", ScoringType: "sum", Score: 100, Cases: []problem.DraftCase{
			{Type: "output_only", ExpectedOutput: problem.Asset{Text: "PRIVATE_EXPECTED_ONE"}, Config: map[string]any{"submissionFile": "first.out"}},
			{Type: "output_only", ExpectedOutput: problem.Asset{Text: "PRIVATE_EXPECTED_TWO"}},
		},
	}})
	detail := doJSON(t, s, http.MethodGet, "/problems/answer-upload", token, "")
	if detail.Code != http.StatusOK || !strings.Contains(detail.Body.String(), `"submissionFiles":["first.out","answer2.out"]`) || strings.Contains(detail.Body.String(), "PRIVATE_EXPECTED") {
		t.Fatalf("public names: %s", detail.Body.String())
	}
	content := []byte(strings.Repeat("x", 1500) + "TAIL")
	files := []judge.AnswerInput{{Name: "first.out", Data: content}, {Name: "answer2.out", Data: []byte{}}}
	record := httptest.NewRecorder()
	s.Router().ServeHTTP(record, answerRequest(t, "/submissions", token, `{"problemSlug":"answer-upload"}`, files))
	if record.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", record.Code, record.Body.String())
	}
	var response struct {
		Data judge.SubmissionView `json:"data"`
	}
	if err := json.Unmarshal(record.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Data.Answers) != 2 || len(response.Data.Answers[0].Preview) != 1024 || response.Data.Answers[0].Bytes != int64(len(content)) || !response.Data.Answers[0].Truncated {
		t.Fatal("preview replaced full content")
	}
	stored, err := s.storageService.Get(t.Context(), response.Data.Answers[0].FileID)
	if err != nil || stored != string(content) {
		t.Fatalf("stored answer: %v", err)
	}
	for _, invalid := range []struct {
		metadata string
		files    []judge.AnswerInput
	}{
		{`{"problemSlug":"answer-upload"}`, files[:1]},
		{`{"problemSlug":"answer-upload"}`, []judge.AnswerInput{{Name: "first.out"}, {Name: "first.out"}}},
		{`{"problemSlug":"answer-upload"}`, []judge.AnswerInput{{Name: "../first.out"}, {Name: "answer2.out"}}},
		{`{"problemSlug":"answer-upload","language":"cpp/17"}`, files},
		{`{"problemSlug":"answer-upload","source":"42"}`, files},
		{`{"problemSlug":"answer-upload","unknown":true}`, files},
	} {
		record := httptest.NewRecorder()
		s.Router().ServeHTTP(record, answerRequest(t, "/submissions", token, invalid.metadata, invalid.files))
		if record.Code != http.StatusBadRequest {
			t.Fatalf("invalid batch accepted: %d %s", record.Code, record.Body.String())
		}
	}
	team, err := s.teamService.CreateTeam(owner, teamModel.TeamInput{Name: "Answer team", IsPublic: true, JoinType: teamModel.JoinOpen})
	if err != nil {
		t.Fatal(err)
	}
	contest, err := s.teamService.CreateContest(owner, teamModel.ContestInput{
		TeamID: team.ID, Name: "Answer contest", StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Format: teamModel.FormatFullyOpen,
		Problems: []teamModel.ContestProblem{{Label: "A", ProblemSlug: created.Slug, Points: 100}},
	})
	if err != nil {
		t.Fatal(err)
	}
	participant, participantToken := fixUser(t, s, "answer-contest@example.com")
	if _, err := s.teamService.JoinByUUID(participant, team.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.teamService.Register(participant, contest.ID); err != nil {
		t.Fatal(err)
	}
	contestDetail := doJSON(t, s, http.MethodGet, "/contests/"+contest.ID.String()+"/problems/A", participantToken, "")
	if contestDetail.Code != http.StatusOK || !strings.Contains(contestDetail.Body.String(), `"submissionFiles":["first.out","answer2.out"]`) || strings.Contains(contestDetail.Body.String(), "PRIVATE_EXPECTED") {
		t.Fatalf("contest names: %s", contestDetail.Body.String())
	}
	record = httptest.NewRecorder()
	s.Router().ServeHTTP(record, answerRequest(t, "/contests/"+contest.ID.String()+"/submit", participantToken, `{"problemLabel":"A"}`, files))
	if record.Code != http.StatusAccepted {
		t.Fatalf("contest file submission: %d %s", record.Code, record.Body.String())
	}
}
