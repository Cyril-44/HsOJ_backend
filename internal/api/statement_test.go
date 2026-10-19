package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func TestProblemBranchTitlesRequiredAPI(t *testing.T) {
	s := fixServer(t)
	_, token := fixUser(t, s, "branch-titles@example.com")
	for i, blank := range []string{`{"branch":"English"}`, `{"branch":"English","title":""}`, `{"branch":"English","title":" \t\n"}`} {
		body := fmt.Sprintf(`{"slug":"blank-title-%d","typeCode":"traditional","branches":[{"branch":"Default","title":"Valid"},%s]}`, i, blank)
		if response := doJSON(t, s, "POST", "/problems", token, body); response.Code != http.StatusBadRequest {
			t.Fatalf("invalid create: %d %s", response.Code, response.Body.String())
		}
	}
	created := doJSON(t, s, "POST", "/problems", token, `{"slug":"required-titles","typeCode":"traditional","branches":[{"branch":"Default","title":"Valid"},{"branch":"English","title":"English","statement":"Preserved"}]}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	for _, request := range []struct{ method, path, body string }{
		{"PATCH", "/problems/required-titles", `{"branches":[{"branch":"Default","title":"Valid"},{"branch":"English","title":""}]}`},
		{"POST", "/problems/required-titles/branches", `{"branch":"English","title":" \n\t"}`},
		{"PATCH", "/problems/required-titles/branches/English", `{"branch":"English","title":""}`},
		{"POST", "/problems/required-titles/branches", `{"branch":"New"}`},
	} {
		response := doJSON(t, s, request.method, request.path, token, request.body)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("blank title accepted by %s %s: %d %s", request.method, request.path, response.Code, response.Body.String())
		}
	}
	response := doJSON(t, s, "GET", "/problems/required-titles", token, "")
	var detail struct {
		Data problem.ProblemDetail `json:"data"`
	}
	if response.Code != http.StatusOK {
		t.Fatalf("read: %d %s", response.Code, response.Body.String())
	}
	if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.Data.Revisions) != 1 || len(detail.Data.CurrentRevision.Branches) != 2 || detail.Data.CurrentRevision.Branches[1].Statement != "Preserved" {
		t.Fatalf("invalid titles changed content/history: %+v", detail.Data)
	}
}

func TestProblemStatementAPI(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "statements@example.com")
	upload := doJSON(t, s, "POST", "/files", token, `{"category":"assets","contentType":"application/pdf","contentBase64":"JVBERi0xLjcK"}`)
	if upload.Code != 201 {
		t.Fatalf("PDF upload: %d %s", upload.Code, upload.Body.String())
	}
	var file struct {
		Data storage.FileRecord `json:"data"`
	}
	if err := json.Unmarshal(upload.Body.Bytes(), &file); err != nil {
		t.Fatal(err)
	}
	create := doJSON(t, s, "POST", "/problems", token, `{"slug":"statement-api","typeCode":"traditional","branches":[{"branch":"zh-CN","title":"PDF 题面","statementMode":"pdf","pdfFileId":"`+file.Data.ID+`"},{"branch":"en-US","title":"English"}]}`)
	if create.Code != 201 {
		t.Fatalf("create: %d %s", create.Code, create.Body.String())
	}
	var detail struct {
		Data problem.ProblemDetail `json:"data"`
	}
	if err := json.Unmarshal(create.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	initial := detail.Data.CurrentRevision.ID
	if len(detail.Data.CurrentRevision.Branches) != 2 {
		t.Fatal("titled branch lost")
	}
	pdf := doJSON(t, s, "GET", "/files/"+file.Data.ID+"/raw", token, "")
	if pdf.Code != 200 || pdf.Header().Get("Content-Type") != "application/pdf" || !strings.HasPrefix(pdf.Body.String(), "%PDF-") {
		t.Fatalf("PDF raw: %d %s", pdf.Code, pdf.Body.String())
	}
	if anon := doJSON(t, s, "GET", "/files/"+file.Data.ID+"/raw", "", ""); anon.Code != 401 {
		t.Fatalf("anonymous PDF: %d", anon.Code)
	}
	body := `{"branch":"zh-CN","title":"自定义","statementMode":"custom","sections":[{"type":"markdown","title":"背景","markdown":"before"},{"type":"pdf","pdfFileId":"` + file.Data.ID + `"},{"type":"sample","sample":{"input":"1\n","output":"2\n","explanation":"说明"}},{"type":"markdown","title":"提示","markdown":"after"}]}`
	patch := doJSON(t, s, "PATCH", "/problems/statement-api/branches/zh-CN", token, body)
	if patch.Code != 200 {
		t.Fatalf("custom sections: %d %s", patch.Code, patch.Body.String())
	}
	languages := doJSON(t, s, "GET", "/problems/statement-api/branches", token, "")
	if languages.Code != 200 || !strings.Contains(languages.Body.String(), `"sections"`) {
		t.Fatalf("localized read: %d %s", languages.Code, languages.Body.String())
	}
	restore := doJSON(t, s, "POST", "/problems/statement-api/revisions/"+initial.String()+"/restore", token, `{"reason":"restore PDF"}`)
	if restore.Code != 200 || !strings.Contains(restore.Body.String(), `"statementMode":"pdf"`) {
		t.Fatalf("restore PDF: %d %s", restore.Code, restore.Body.String())
	}
	// Existing single-language create payloads still work, with new fields added.
	standard := doJSON(t, s, "POST", "/problems", token, `{"slug":"standard-api","typeCode":"traditional","branches":[{"branch":"en-US","title":"Standard","statement":"Text"}],"samples":[{"input":"","output":""},{"input":"a\n","output":"b\n","explanation":"**why**"}],"constraints":"n <= 10"}`)
	if standard.Code != 201 || !strings.Contains(standard.Body.String(), `"statementMode":"standard"`) {
		t.Fatalf("standard: %d %s", standard.Code, standard.Body.String())
	}
	for _, category := range []storage.Category{storage.UserData, storage.TestData, storage.Assets} {
		contentType := "application/pdf"
		if category == storage.Assets {
			contentType = "image/png"
		}
		f, err := s.storageService.Put(context.Background(), category, owner, "statement-api", "not a statement PDF", contentType)
		if err != nil {
			t.Fatal(err)
		}
		invalid := doJSON(t, s, "PATCH", "/problems/statement-api/branches/zh-CN", token, `{"branch":"zh-CN","title":"Wrong file","statementMode":"pdf","pdfFileId":"`+f.ID+`"}`)
		if invalid.Code != 400 {
			t.Fatalf("wrong PDF category/content-type accepted: %s %d", category, invalid.Code)
		}
	}
	for _, id := range []string{uuid.NewString(), file.Data.ID} {
		if id == file.Data.ID {
			if err := s.storageService.SoftDelete(context.Background(), id); err != nil {
				t.Fatal(err)
			}
		}
		invalid := doJSON(t, s, "PATCH", "/problems/statement-api/branches/zh-CN", token, `{"branch":"zh-CN","title":"Missing","statementMode":"pdf","pdfFileId":"`+id+`"}`)
		if invalid.Code != http.StatusBadRequest {
			t.Fatalf("missing/deleted PDF: %d", invalid.Code)
		}
	}
}
