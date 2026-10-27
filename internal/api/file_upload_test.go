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
	r := httptest.NewRequest("POST", "/files/upload", &buf)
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

	// Assets: captcha-exempt, content type sniffed from the name extension.
	w := multipartUpload(t, s, token, "", "assets", "", "logo.png", "", "png-bytes")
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

	// Unknown category or missing file part → invalid_input.
	w = multipartUpload(t, s, token, "", "userdata", "", "x.txt", "text/plain", "x")
	if w.Code != 400 {
		t.Fatalf("userdata category rejected: %d", w.Code)
	}
}

func TestDriveUploadFromExternalLink(t *testing.T) {
	stub := &importStub{responses: map[string]stubResponse{
		"https://0x0.st/drive.txt": {status: 200, headers: map[string]string{"Content-Type": "text/plain"}, body: "drive-bytes"},
	}}
	s, token := importFixture(t, stub, true)

	// url + content in the same request is rejected before any fetch.
	w := importRequest(t, s, token, "captcha", `{"name":"a.txt","url":"https://0x0.st/drive.txt","content":"x"}`)
	if w.Code != 400 {
		t.Fatalf("mutual exclusion: %d — %s", w.Code, w.Body.String())
	}

	// Import by link: bytes land in the caller's drive as a new node, with
	// the sniffed content type and the provider filename as fallback name.
	r := httptest.NewRequest("POST", "/drives/me/nodes", strings.NewReader(`{"url":"https://0x0.st/drive.txt"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-Recaptcha-Token", "file_write")
	rec := httptest.NewRecorder()

	withTestEditorVersion(s, r)
	s.Router().ServeHTTP(rec, r)
	if rec.Code != 201 {
		t.Fatalf("drive import: %d — %s", rec.Code, rec.Body.String())
	}
	node := importEnvelope(t, rec)
	if node["name"] != "drive.txt" {
		t.Fatalf("name from provider disposition: %v", node["name"])
	}
	if node["size"] != float64(len("drive-bytes")) {
		t.Fatalf("size mismatch: %v", node["size"])
	}

	// Provider 404 surfaces as import_not_found verbatim.
	stub.responses["https://0x0.st/gone"] = stubResponse{status: 404}
	r = httptest.NewRequest("POST", "/drives/me/nodes", strings.NewReader(`{"name":"g.txt","url":"https://0x0.st/gone"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-Recaptcha-Token", "file_write")
	rec = httptest.NewRecorder()

	withTestEditorVersion(s, r)
	s.Router().ServeHTTP(rec, r)
	if rec.Code != 404 || !strings.Contains(rec.Body.String(), "import_not_found") {
		t.Fatalf("provider failure mapping: %d — %s", rec.Code, rec.Body.String())
	}
}
