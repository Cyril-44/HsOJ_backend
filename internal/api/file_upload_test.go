package api

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"
)

// multipartUpload posts category/problemSlug + a file part at /files/upload.
func multipartUpload(t *testing.T, s *Server, token, captcha, category, problemSlug, filename, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	_ = form.WriteField("category", category)
	if problemSlug != "" {
		_ = form.WriteField("problemSlug", problemSlug)
	}
	part, err := form.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, body); err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		_ = form.WriteField("contentType", contentType)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/personal/files/upload", &buf)
	r.Header.Set("Content-Type", form.FormDataContentType())
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if captcha != "" {
		r.Header.Set("X-Recaptcha-Token", captcha)
	}
	w := httptest.NewRecorder()

	withTestEditorVersion(s, r)
	s.Router().ServeHTTP(w, r)
	return w
}

func TestUploadMultipartAssetsAndTestdata(t *testing.T) {
	s, token := importFixture(t, nil, true)

	// Route-level file_write policy applies uniformly to assets and testdata.
	w := multipartUpload(t, s, token, "", "assets", "", "logo.png", "", "png-bytes")
	if w.Code != 403 || !strings.Contains(w.Body.String(), "recaptcha_required") {
		t.Fatalf("assets upload without captcha: %d — %s", w.Code, w.Body.String())
	}
	w = multipartUpload(t, s, token, "file_write", "assets", "", "logo.png", "", "png-bytes")
	if w.Code != 201 {
		t.Fatalf("assets upload: %d — %s", w.Code, w.Body.String())
	}
	data := importEnvelope(t, w)
	if data["contentType"] != "image/png" {
		t.Fatalf("contentType sniffed from filename: got %v — body: %s", data["contentType"], w.Body.String())
	}

	// Testdata without a CAPTCHA token is rejected before anything is stored.
	w = multipartUpload(t, s, token, "", "testdata", "sum", "a.in", "text/plain", "1 2\n")
	if w.Code != 403 {
		t.Fatalf("testdata without captcha: %d — %s", w.Code, w.Body.String())
	}

	// Personal userdata uploads preserve filename and are private to the owner.
	w = multipartUpload(t, s, token, "file_write", "userdata", "", "x.txt", "text/plain", "x")
	if w.Code != 201 {
		t.Fatalf("userdata category accepted: %d — %s", w.Code, w.Body.String())
	}
	if u := importEnvelope(t, w); u["name"] != "x.txt" || u["category"] != "userdata" {
		t.Fatalf("userdata record: %v", u)
	}

	// A present file part with no bytes is still a real stored file, and can
	// be retrieved as an empty response. The multipart parser distinguishes it
	// from a request with no file part at all.
	w = multipartUpload(t, s, token, "file_write", "userdata", "", "empty.txt", "text/plain", "")
	if w.Code != 201 {
		t.Fatalf("zero-byte userdata upload: %d — %s", w.Code, w.Body.String())
	}
	emptyFile := importEnvelope(t, w)
	if emptyFile["name"] != "empty.txt" || emptyFile["size"] != float64(0) {
		t.Fatalf("zero-byte userdata metadata: %v", emptyFile)
	}
	fileID, _ := emptyFile["id"].(string)
	r := httptest.NewRequest("GET", "/personal/files/"+fileID+"/raw", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-Recaptcha-Token", "file_read")
	got := httptest.NewRecorder()
	s.Router().ServeHTTP(got, r)
	if got.Code != 200 || got.Body.Len() != 0 {
		t.Fatalf("zero-byte userdata download: %d — %q", got.Code, got.Body.String())
	}

	// Unknown category or missing file part → invalid_input.
	w = multipartUpload(t, s, token, "file_write", "unknown", "", "x.txt", "text/plain", "x")
	if w.Code != 400 {
		t.Fatalf("unknown category rejected: %d", w.Code)
	}
}

func TestDriveUploadFromExternalLink(t *testing.T) {
	stub := &importStub{responses: map[string]stubResponse{
		"https://0x0.st/drive.txt": {status: 200, headers: map[string]string{"Content-Type": "text/plain"}, body: "drive-bytes"},
	}}
	s, token := importFixture(t, stub, true)

	// url + content in the same request is rejected before any fetch.
	w := importRequest(t, s, token, "file_write", `{"name":"a.txt","url":"https://0x0.st/drive.txt","content":"x"}`)
	if w.Code != 400 {
		t.Fatalf("mutual exclusion: %d — %s", w.Code, w.Body.String())
	}

	// Import by link: bytes land in the caller's drive as a new node, with
	// the sniffed content type and the provider filename as fallback name.
	driveImport := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", "/personal/drive/entries", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Recaptcha-Token", "file_write")
		rec := httptest.NewRecorder()
		s.Router().ServeHTTP(rec, r)
		return rec
	}
	rec := driveImport(`{"expectedRevision":0,"urls":[{"url":"https://0x0.st/drive.txt"}]}`)
	if rec.Code != 201 {
		t.Fatalf("drive import: %d — %s", rec.Code, rec.Body.String())
	}
	data := driveEnvelopeData(t, rec)
	items := data["items"].([]any)
	entry := items[0].(map[string]any)
	if entry["name"] != "drive.txt" {
		t.Fatalf("name from provider disposition: %v", entry["name"])
	}
	if entry["size"] != float64(len("drive-bytes")) {
		t.Fatalf("size mismatch: %v", entry["size"])
	}

	// Provider 404 surfaces as import_not_found verbatim.
	stub.responses["https://0x0.st/gone"] = stubResponse{status: 404}
	rec = driveImport(`{"expectedRevision":1,"urls":[{"name":"g.txt","url":"https://0x0.st/gone"}]}`)
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "import_not_found") {
		t.Fatalf("provider failure mapping: %d — %s", rec.Code, rec.Body.String())
	}
}
