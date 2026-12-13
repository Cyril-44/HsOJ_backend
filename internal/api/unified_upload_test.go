package api

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/judge"
	"hsoj/internal/problem"
	teamModel "hsoj/internal/team"
)

func makeFlatZIP(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func postJSON(t *testing.T, s *Server, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	return rec
}

func TestPersonalUserDataImportIsolationAndFilename(t *testing.T) {
	stub := &importStub{responses: map[string]stubResponse{
		"https://0x0.st/answer.zip": {
			status:  200,
			headers: map[string]string{"Content-Type": "application/zip"},
			body:    "PK\x03\x04dummy",
		},
	}}
	s, ownerToken := importFixture(t, stub, false)
	_, otherToken := fixUser(t, s, "other-importer@example.com")

	res := importRequest(t, s, ownerToken, "", `{"category":"userdata","url":"https://0x0.st/answer.zip","name":"solution.zip"}`)
	if res.Code != http.StatusCreated {
		t.Fatalf("userdata link import: %d %s", res.Code, res.Body.String())
	}
	record := importEnvelope(t, res)
	if record["category"] != "userdata" || record["name"] != "solution.zip" {
		t.Fatalf("unexpected userdata record: %+v", record)
	}
	id := record["id"].(string)

	ownRaw := doJSON(t, s, http.MethodGet, "/personal/files/"+id+"/raw", ownerToken, "")
	if ownRaw.Code != http.StatusOK || ownRaw.Body.String() != "PK\x03\x04dummy" {
		t.Fatalf("owner raw fetch: %d %q", ownRaw.Code, ownRaw.Body.String())
	}
	otherRaw := doJSON(t, s, http.MethodGet, "/personal/files/"+id+"/raw", otherToken, "")
	if otherRaw.Code != http.StatusForbidden {
		t.Fatalf("other user raw fetch should be forbidden: %d", otherRaw.Code)
	}

	badID := doJSON(t, s, http.MethodPost, "/personal/files/import?uploadId=bad-id", ownerToken, `{"category":"userdata","url":"https://0x0.st/answer.zip"}`)
	if badID.Code != http.StatusBadRequest {
		t.Fatalf("invalid uploadId on import: %d", badID.Code)
	}
}

func TestTemporaryFilesJSONImportAndZIPExpansion(t *testing.T) {
	nestedZip := contestBatchZIP(t, map[string]string{
		"alice/A.cpp": "int main(){return 0;}",
	})
	flatZip := makeFlatZIP(t, map[string]string{
		"main.cpp": "int main(){return 0;}",
		"1.in":     "1\n",
		"1.out":    "1\n",
	})
	stub := &importStub{responses: map[string]stubResponse{
		"https://0x0.st/nested.zip": {
			status:  200,
			headers: map[string]string{"Content-Type": "application/zip"},
			body:    string(nestedZip),
		},
		"https://0x0.st/flat.zip": {
			status:  200,
			headers: map[string]string{"Content-Type": "application/zip"},
			body:    string(flatZip),
		},
		"https://0x0.st/helper.h": {
			status:  200,
			headers: map[string]string{"Content-Type": "text/plain"},
			body:    "#define OK 1\n",
		},
	}}
	s, token := importFixture(t, stub, false)

	res := postJSON(t, s, "/submissions/temporary/files", token, `{"url":"https://0x0.st/helper.h","name":"helper.h"}`)
	if res.Code != http.StatusCreated {
		t.Fatalf("temporary single url json import: %d %s", res.Code, res.Body.String())
	}
	var single struct {
		Data struct {
			Items []temporaryUploadedFile `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &single); err != nil {
		t.Fatal(err)
	}
	if len(single.Data.Items) != 1 || single.Data.Items[0].Name != "helper.h" {
		t.Fatalf("unexpected single temporary item: %+v", single.Data.Items)
	}

	resNested := postJSON(t, s, "/submissions/temporary/files", token, `{"urls":[{"url":"https://0x0.st/nested.zip","name":"nested.zip"}]}`)
	if resNested.Code != http.StatusBadRequest {
		t.Fatalf("nested zip should be rejected: %d", resNested.Code)
	}

	resFlat := postJSON(t, s, "/submissions/temporary/files", token, `{"urls":[{"url":"https://0x0.st/flat.zip","name":"flat.zip"}]}`)
	if resFlat.Code != http.StatusCreated {
		t.Fatalf("temporary flat zip json import: %d %s", resFlat.Code, resFlat.Body.String())
	}
	if err := json.Unmarshal(resFlat.Body.Bytes(), &single); err != nil {
		t.Fatal(err)
	}
	if len(single.Data.Items) != 3 {
		t.Fatalf("expected 3 expanded items, got %+v", single.Data.Items)
	}

	bad := postJSON(t, s, "/submissions/temporary/files?uploadId=not-uuid", token, `{"url":"https://0x0.st/helper.h"}`)
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid uploadId rejected: %d", bad.Code)
	}
}

func TestContestBatchJSONURLAndFileIDImport(t *testing.T) {
	zipPayload := contestBatchZIP(t, map[string]string{
		"alice/A.cpp": "#include <iostream>\nint main(){std::cout<<3;}\n",
	})
	stub := &importStub{responses: map[string]stubResponse{
		"https://0x0.st/batch.zip": {
			status:  200,
			headers: map[string]string{"Content-Type": "application/zip"},
			body:    string(zipPayload),
		},
	}}
	s, _ := importFixture(t, stub, false)
	ownerID, ownerToken := fixUser(t, s, "batch-owner@example.com")
	slug := "batch-json-" + uuid.NewString()[:8]
	created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug:        slug,
		Branches:    []problem.LocalizedContent{{Branch: "en-US", Language: "en-US", Title: "Batch JSON"}},
		TypeCode:    "traditional",
		Languages:   []problem.ProblemLanguage{{Language: "cpp", Version: "17"}},
		Grants:      testProblemGrants(false, uuid.Nil),
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, ownerID, slug, created.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	publishTestdataFixture(t, s, ownerID, slug, "traditional", []problem.DraftGroup{{
		Name: "Default", ScoringType: "sum", Score: 100,
		Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1 2\n"}, ExpectedOutput: problem.Asset{Text: "3\n"}}},
	}})

	now := time.Now().UTC()
	contest, err := s.teamService.CreateContest(ownerID, teamModel.ContestInput{
		Name:                 "Batch JSON Contest",
		Format:               teamModel.FormatFullyOpen,
		StartsAt:             now.Add(-time.Hour),
		EndsAt:               now.Add(time.Hour),
		Problems:             []teamModel.ContestProblem{{Label: "A", ProblemSlug: slug, Points: 100}},
		AuthorizedProblemIDs: map[string]uuid.UUID{slug: created.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := "/contests/" + contest.ID.String() + "/batches"

	resBadUploadID := postJSON(t, s, base+"?uploadId=bad", ownerToken, `{"url":"https://0x0.st/batch.zip"}`)
	if resBadUploadID.Code != http.StatusBadRequest {
		t.Fatalf("invalid uploadId on batch: %d %s", resBadUploadID.Code, resBadUploadID.Body.String())
	}

	reqURL := httptest.NewRequest(http.MethodPost, base, bytes.NewBufferString(`{"url":"https://0x0.st/batch.zip","name":"batch.zip"}`))
	reqURL.Header.Set("Content-Type", "application/json")
	archiveURL, ok := s.readContestBatchArchiveFile(httptest.NewRecorder(), reqURL, ownerID, uuid.Nil, false)
	if !ok {
		t.Fatal("missing archiveURL")
	}
	defer archiveURL.Close()
	archiveURLBytes, err := io.ReadAll(archiveURL.File)
	if err != nil || !bytes.Equal(archiveURLBytes, zipPayload) {
		t.Fatalf("readContestBatchArchive(url) mismatch: ok=%v len=%d", ok, len(archiveURLBytes))
	}

	staged := importRequest(t, s, ownerToken, "", `{"category":"userdata","url":"https://0x0.st/batch.zip","name":"batch.zip"}`)
	if staged.Code != http.StatusCreated {
		t.Fatalf("stage batch zip: %d %s", staged.Code, staged.Body.String())
	}
	stagedID := importEnvelope(t, staged)["id"].(string)
	reqFile := httptest.NewRequest(http.MethodPost, base, bytes.NewBufferString(`{"fileId":"`+stagedID+`"}`))
	reqFile.Header.Set("Content-Type", "application/json")
	archiveFile, ok := s.readContestBatchArchiveFile(httptest.NewRecorder(), reqFile, ownerID, uuid.Nil, false)
	if !ok {
		t.Fatal("missing archiveFile")
	}
	defer archiveFile.Close()
	archiveFileBytes, err := io.ReadAll(archiveFile.File)
	if err != nil || !bytes.Equal(archiveFileBytes, zipPayload) {
		t.Fatalf("readContestBatchArchive(fileId) mismatch: ok=%v len=%d", ok, len(archiveFileBytes))
	}

	outsiderID, _ := fixUser(t, s, "batch-outsider@example.com")
	reqForbidden := httptest.NewRequest(http.MethodPost, base, bytes.NewBufferString(`{"fileId":"`+stagedID+`"}`))
	reqForbidden.Header.Set("Content-Type", "application/json")
	recForbidden := httptest.NewRecorder()
	if _, ok := s.readContestBatchArchiveFile(recForbidden, reqForbidden, outsiderID, uuid.Nil, false); ok || recForbidden.Code != http.StatusForbidden {
		t.Fatalf("foreign userdata fileId should be forbidden: ok=%v code=%d", ok, recForbidden.Code)
	}

	bad := httptest.NewRequest(http.MethodPost, base, bytes.NewBufferString(`{"url":"https://0x0.st/batch.zip","fileId":"`+stagedID+`"}`))
	bad.Header.Set("Content-Type", "application/json")
	badResponse := httptest.NewRecorder()
	if _, ok := s.readContestBatchArchiveFile(badResponse, bad, ownerID, uuid.Nil, false); ok || badResponse.Code != http.StatusBadRequest {
		t.Fatalf("url + fileId should fail: ok=%v status=%d body=%s", ok, badResponse.Code, badResponse.Body.String())
	}

	missing := httptest.NewRequest(http.MethodPost, base, bytes.NewBufferString(`{}`))
	missing.Header.Set("Content-Type", "application/json")
	missingResponse := httptest.NewRecorder()
	if _, ok := s.readContestBatchArchiveFile(missingResponse, missing, ownerID, uuid.Nil, false); ok || missingResponse.Code != http.StatusBadRequest {
		t.Fatalf("missing url/fileId should fail: ok=%v status=%d", ok, missingResponse.Code)
	}
}

func TestSubmissionMultipartWithUploadIDDoesNotRecurse(t *testing.T) {
	s := fixServer(t)
	ownerID, token := fixUser(t, s, "sub-uploadid@example.com")
	slug := "ans-" + uuid.NewString()[:8]
	created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug:        slug,
		Branches:    []problem.LocalizedContent{{Branch: "Default", Language: "en-US", Title: "Output Only"}},
		TypeCode:    "output_only",
		Languages:   []problem.ProblemLanguage{},
		Grants:      testProblemGrants(false, uuid.Nil),
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, ownerID, slug, created.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	publishTestdataFixture(t, s, ownerID, slug, "output_only", []problem.DraftGroup{{
		Name: "answers", ScoringType: "sum", Score: 100,
		Cases: []problem.DraftCase{{Type: "output_only", ExpectedOutput: problem.Asset{Text: "1\n"}, Config: map[string]any{"submissionFile": "1.out"}}},
	}})

	files := []judge.AnswerInput{{Name: "1.out", Data: []byte("1\n")}}
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, answerRequest(t, "/submissions?uploadId="+uuid.NewString(), token, `{"problemSlug":"`+slug+`"}`, files))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("multipart submission with uploadId: %d %s", rec.Code, rec.Body.String())
	}
}

func postContestBatchWithUploadID(t *testing.T, s *Server, path, token string, archive []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "contest.zip")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(archive); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Idempotency-Key", uuid.NewString())
	rec := httptest.NewRecorder()
	s.Router().ServeHTTP(rec, req)
	return rec
}

func TestContestBatchMultipartArchiveErrorsAndFileIOAliases(t *testing.T) {
	s := fixServer(t)
	ownerID, ownerToken := fixUser(t, s, "batch-multipart@example.com")
	slug := "batch-fileio-" + uuid.NewString()[:8]
	created, err := s.problemService.CreateProblem(ownerID, problem.ProblemInput{
		Slug:        slug,
		Branches:    []problem.LocalizedContent{{Branch: "en-US", Language: "en-US", Title: "Color"}},
		TypeCode:    "traditional",
		TypeConfig:  map[string]any{"fileIO": map[string]any{"input": "color.in", "output": "color.out"}},
		Languages:   []problem.ProblemLanguage{{Language: "cpp", Version: "17"}},
		Grants:      testProblemGrants(false, uuid.Nil),
		TimeLimitMS: 1000, MemoryLimitKB: 262144,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishStatement(s.problemService, ownerID, slug, created.CurrentRevision.ID, "publish"); err != nil {
		t.Fatal(err)
	}
	publishTestdataFixture(t, s, ownerID, slug, "traditional", []problem.DraftGroup{{
		Name: "Default", ScoringType: "sum", Score: 100,
		Cases: []problem.DraftCase{{Type: "traditional", Input: problem.Asset{Text: "1\n"}, ExpectedOutput: problem.Asset{Text: "2\n"}}},
	}})
	now := time.Now().UTC()
	contest, err := s.teamService.CreateContest(ownerID, teamModel.ContestInput{
		Name:                 "Batch Multipart Contest",
		Format:               teamModel.FormatFullyOpen,
		StartsAt:             now.Add(-time.Hour),
		EndsAt:               now.Add(time.Hour),
		Problems:             []teamModel.ContestProblem{{Label: "A", ProblemSlug: slug, Points: 100}},
		AuthorizedProblemIDs: map[string]uuid.UUID{slug: created.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "/contests/" + contest.ID.String() + "/batches?uploadId=" + uuid.NewString()

	withUnknown := contestBatchZIP(t, map[string]string{
		"outer/Alice/wrong.cpp": "int main(){return 0;}\n",
		"outer/Alice/A.cpp":     "int main(){return 0;}\n",
		"outer/notes.txt":       "extra file",
	})
	resUnknown := postContestBatchWithUploadID(t, s, endpoint, ownerToken, withUnknown)
	var errPayload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(resUnknown.Body.Bytes(), &errPayload); err != nil {
		t.Fatal(err)
	}
	if errPayload.Error.Code == "invalid_contest_archive" {
		t.Fatalf("unknown source/file entries should be skipped, got archive rejection: %s", resUnknown.Body.String())
	}

	aliasArchive := contestBatchZIP(t, map[string]string{
		"NOIP/day1/Alice/color/color.cpp": "int main(){return 0;}\n",
	})
	resAlias := postContestBatchWithUploadID(t, s, "/contests/"+contest.ID.String()+"/batches?uploadId="+uuid.NewString(), ownerToken, aliasArchive)
	// Memory-only server fixture lacks SQL for judge.CreateContestBatch, so reaching
	// non-archive validation proves ParseProblems accepted the File IO + nested archive.
	if resAlias.Code == http.StatusBadRequest && json.Unmarshal(resAlias.Body.Bytes(), &errPayload) == nil && errPayload.Error.Code == "invalid_contest_archive" {
		t.Fatalf("valid File IO alias archive rejected as invalid_contest_archive: %s", resAlias.Body.String())
	}

	// Verify stitched manifest + archive + loose files upload is accepted by parseContestBatchRequest.
	var stitchedBody bytes.Buffer
	stitchedWriter := multipart.NewWriter(&stitchedBody)
	if err := stitchedWriter.WriteField("manifest", `{"groups":[{"kind":"zip"},{"kind":"loose","paths":["Bob/A.cpp"]}]}`); err != nil {
		t.Fatal(err)
	}
	archPart, err := stitchedWriter.CreateFormFile("archive", "room1.zip")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := archPart.Write(aliasArchive); err != nil {
		t.Fatal(err)
	}
	loosePart, err := stitchedWriter.CreateFormFile("loose", "A.cpp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loosePart.Write([]byte("int main(){return 0;}\n")); err != nil {
		t.Fatal(err)
	}
	if err := stitchedWriter.Close(); err != nil {
		t.Fatal(err)
	}
	stitchedReq := httptest.NewRequest(http.MethodPost, "/contests/"+contest.ID.String()+"/batches?uploadId="+uuid.NewString(), &stitchedBody)
	stitchedReq.Header.Set("Authorization", "Bearer "+ownerToken)
	stitchedReq.Header.Set("Content-Type", stitchedWriter.FormDataContentType())
	stitchedReq.Header.Set("Idempotency-Key", uuid.NewString())
	stitchedRec := httptest.NewRecorder()
	s.Router().ServeHTTP(stitchedRec, stitchedReq)
	if stitchedRec.Code == http.StatusBadRequest && json.Unmarshal(stitchedRec.Body.Bytes(), &errPayload) == nil && (errPayload.Error.Code == "invalid_contest_archive" || errPayload.Error.Code == "invalid_input") {
		if bytes.Contains(stitchedRec.Body.Bytes(), []byte("manifest")) || errPayload.Error.Code == "invalid_contest_archive" {
			t.Fatalf("valid stitched multipart upload rejected at archive/manifest layer: %s", stitchedRec.Body.String())
		}
	}
}
