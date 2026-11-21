package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func driveMultipartRequest(t *testing.T, token string, expectedRevision string, build func(*multipart.Writer)) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if expectedRevision != "" {
		if err := form.WriteField("expectedRevision", expectedRevision); err != nil {
			t.Fatal(err)
		}
	}
	build(form)
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/personal/drive/entries", bytes.NewReader(body.Bytes()))
	r.Header.Set("Content-Type", form.FormDataContentType())
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-Recaptcha-Token", "file_write")
	return r
}

func writeDriveMultipartFile(t *testing.T, form *multipart.Writer, relativePath, content string) {
	t.Helper()
	if err := form.WriteField("relativePath", relativePath); err != nil {
		t.Fatal(err)
	}
	part, err := form.CreateFormFile("files", path.Base(relativePath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, content); err != nil {
		t.Fatal(err)
	}
}

func TestDriveMultipartBinaryBatchAndSingleHistoryOperation(t *testing.T) {
	s, token, calls := captchaBatchServer(t)
	owner, _ := s.auth.ParseAccess(token)
	content := strings.Repeat("\x00\xff\r\n", 600000)
	r := driveMultipartRequest(t, token, "0", func(form *multipart.Writer) {
		writeDriveMultipartFile(t, form, "folder/nested/fixture.bin", content)
		writeDriveMultipartFile(t, form, "folder/second.txt", "second file\n")
	})
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, r)
	if w.Code != http.StatusCreated || calls.Load() != 1 {
		t.Fatalf("upload: %d, checks=%d: %s", w.Code, calls.Load(), w.Body.String())
	}
	data := driveEnvelopeData(t, w)
	if data["revision"] != float64(1) {
		t.Fatalf("one batch must create one revision: %+v", data)
	}
	page := requestDriveAPI(t, s, http.MethodGet, "/personal/drive/entries?path=folder/nested", token, "")
	if page.Code != http.StatusOK {
		t.Fatalf("nested page: %d %s", page.Code, page.Body.String())
	}
	items := driveEnvelopeData(t, page)["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("unexpected nested files: %+v", items)
	}
	entry := items[0].(map[string]any)
	if entry["name"] != "fixture.bin" || entry["size"] != float64(len(content)) {
		t.Fatalf("invalid file metadata: %+v", entry)
	}
	fileID := entry["fileId"].(string)
	got, err := s.storageService.Get(t.Context(), fileID)
	if err != nil || got != content {
		t.Fatalf("binary bytes changed: %v", err)
	}
	history := requestDriveAPI(t, s, http.MethodGet, "/personal/drive/history", token, "")
	if history.Code != http.StatusOK || !strings.Contains(history.Body.String(), `"total":1`) {
		t.Fatalf("batch upload should have one immutable operation: %d %s", history.Code, history.Body.String())
	}
	if got, err := s.storageService.AuthorizeDownload(owner, fileID); err != nil || got.Size != int64(len(content)) {
		t.Fatalf("owner file registry authorization: %+v %v", got, err)
	}
}

type driveReadCounter struct{ reads int }

func (r *driveReadCounter) Read([]byte) (int, error) { r.reads++; return 0, io.EOF }

func TestDriveMultipartAuthCaptchaAndSizeChecksBeforeReadingBody(t *testing.T) {
	s, token, _ := captchaBatchServer(t)
	for _, mode := range []string{"anonymous", "missing-captcha", "too-large"} {
		t.Run(mode, func(t *testing.T) {
			body := &driveReadCounter{}
			r := httptest.NewRequest("POST", "/personal/drive/entries", body)
			r.Header.Set("Content-Type", "multipart/form-data; boundary=fixture")
			want := http.StatusUnauthorized
			if mode != "anonymous" {
				r.Header.Set("Authorization", "Bearer "+token)
				want = http.StatusForbidden
			}
			if mode == "too-large" {
				r.Header.Set("X-Recaptcha-Token", "file_write")
				r.ContentLength = maxMultipartBytes + 1
				want = http.StatusRequestEntityTooLarge
			}
			w := httptest.NewRecorder()
			s.Router().ServeHTTP(w, r)
			if w.Code != want || body.reads != 0 {
				t.Fatalf("status=%d, reads=%d: %s", w.Code, body.reads, w.Body.String())
			}
		})
	}
}

func TestDriveMultipartInvalidBatchDoesNotCommitPrefix(t *testing.T) {
	s, token := importFixture(t, nil, true)
	r := driveMultipartRequest(t, token, "0", func(form *multipart.Writer) {
		writeDriveMultipartFile(t, form, "valid.txt", "staged but not committed")
		writeDriveMultipartFile(t, form, "../escape.txt", "invalid second file")
	})
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid path: %d %s", w.Code, w.Body.String())
	}
	page := requestDriveAPI(t, s, http.MethodGet, "/personal/drive/entries", token, "")
	history := requestDriveAPI(t, s, http.MethodGet, "/personal/drive/history", token, "")
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `"total":0`) || history.Code != http.StatusOK || !strings.Contains(history.Body.String(), `"total":0`) {
		t.Fatalf("invalid batch committed a prefix: entries=%s history=%s", page.Body.String(), history.Body.String())
	}
}

func TestDriveJSONIdempotencyReplaysWholeBatch(t *testing.T) {
	s, token, _ := captchaBatchServer(t)
	body := `{"expectedRevision":0,"files":[{"name":"notes.txt","content":"fixture"}]}`
	key := uuid.NewString()
	var first string
	for attempt := 0; attempt < 2; attempt++ {
		r := httptest.NewRequest(http.MethodPost, "/personal/drive/entries", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Recaptcha-Token", "file_write")
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		s.Router().ServeHTTP(w, r)
		if w.Code != http.StatusCreated {
			t.Fatalf("JSON upload %d: %d %s", attempt, w.Code, w.Body.String())
		}
		if attempt == 0 {
			first = w.Body.String()
		} else if first != w.Body.String() || w.Header().Get("X-Idempotent-Replay") != "true" {
			t.Fatal("JSON upload did not replay the original operation")
		}
	}
	var history struct {
		Data struct {
			Total int `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(requestDriveAPI(t, s, http.MethodGet, "/personal/drive/history", token, "").Body.String()), &history); err != nil || history.Data.Total != 1 {
		t.Fatalf("idempotent request appended multiple operations: total=%d err=%v", history.Data.Total, err)
	}
}

func TestDriveJSONUploadBodyLimitWithoutIdempotencyKey(t *testing.T) {
	s, token, _ := captchaBatchServer(t)
	body := strings.Repeat(" ", maxIdempotentRequestBody+1)
	r := httptest.NewRequest(http.MethodPost, "/personal/drive/entries", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-Recaptcha-Token", "file_write")
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, r)
	if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), `"code":"request_too_large"`) {
		t.Fatalf("oversized JSON upload must be rejected without a replay key: %d %s", w.Code, w.Body.String())
	}
}

func TestDriveMultipartDuplicatePathsReturnResolvableConflict(t *testing.T) {
	s, token := importFixture(t, nil, true)
	r := driveMultipartRequest(t, token, "0", func(form *multipart.Writer) {
		writeDriveMultipartFile(t, form, "same.txt", "one")
		writeDriveMultipartFile(t, form, "same.txt", "two")
	})
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, r)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"drive_upload_conflict"`) || !strings.Contains(w.Body.String(), `"choiceIndex":0`) {
		t.Fatalf("duplicate destination: %d %s", w.Code, w.Body.String())
	}
}

func TestDriveExpectedRevisionIsRequired(t *testing.T) {
	s := fixServer(t)
	_, token := fixUser(t, s, "missing-revision@hsoj.local")
	w := requestDriveAPI(t, s, http.MethodPost, "/personal/drive/entries", token,
		fmt.Sprintf(`{"files":[{"name":"%s","content":"x"}]}`, "no-revision.txt"))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("upload without expectedRevision: %d %s", w.Code, w.Body.String())
	}
}
