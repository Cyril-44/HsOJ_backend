package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
)

// importStub is a canned provider: it answers only the URLs it was told
// about and records every request so tests can assert the exact fetch
// target (e.g. the pixeldrain page→direct rewrite).
type importStub struct {
	responses map[string]stubResponse
	calls     []*url.URL
}

type stubResponse struct {
	status  int
	headers map[string]string
	body    string
}

func (t *importStub) RoundTrip(req *http.Request) (*http.Response, error) {
	t.calls = append(t.calls, req.URL)
	resp, ok := t.responses[req.URL.String()]
	if !ok {
		return nil, fmt.Errorf("unexpected request: %s", req.URL)
	}
	header := http.Header{}
	for k, v := range resp.headers {
		header.Set(k, v)
	}
	return &http.Response{
		Status:     fmt.Sprintf("%d %s", resp.status, http.StatusText(resp.status)),
		StatusCode: resp.status,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(resp.body)),
		ContentLength: func() int64 {
			if cl, ok := resp.headers["Content-Length"]; ok {
				var n int64
				fmt.Sscanf(cl, "%d", &n)
				return n
			}
			return int64(len(resp.body))
		}(),
		Request: req,
	}, nil
}

func importFixture(t *testing.T, stub *importStub, captcha bool) (*Server, string) {
	t.Helper()
	cfg := config.Config{JWTAccessSecret: "a", JWTRefreshSecret: "r", AccessTokenTTL: time.Hour, RefreshTokenTTL: time.Hour}
	if captcha {
		verifier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "hostname": "example.com", "score": 0.9, "action": r.Form.Get("response")})
		}))
		t.Cleanup(verifier.Close)
		cfg.RecaptchaEnabled = true
		cfg.RecaptchaV3SecretKey = "v3-secret"
		cfg.RecaptchaVerifyURL = verifier.URL
		cfg.RecaptchaV3MinScore = 0.5
	}
	s := New(cfg)
	s.importDomainSource = func(context.Context) ([]string, error) {
		return []string{"0x0.st", "pixeldrain.com", "file.io", "s.ee", "tmpfile.link", "tempfilestorage.link", "tfdl.net"}, nil
	}
	if stub != nil {
		s.importTransport = stub
	}
	_, token := fixUser(t, s, "importer@example.com")
	return s, token
}

func importRequest(t *testing.T, s *Server, token, captcha, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("POST", "/personal/files/import", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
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

func importEnvelope(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out struct {
		Data  map[string]any `json:"data"`
		Error *struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.NewDecoder(w.Body).Decode(&out); err != nil {
		t.Fatalf("decode response %d: %v — body: %s", w.Code, err, w.Body.String())
	}
	if out.Error != nil {
		t.Fatalf("unexpected error response %d: %s (%s) %v", w.Code, out.Error.Code, out.Error.Message, out.Error.Details)
	}
	return out.Data
}

func TestImportFromTempHostHappyPaths(t *testing.T) {
	stub := &importStub{responses: map[string]stubResponse{
		"https://0x0.st/abcXYZ":                              {status: 200, headers: map[string]string{"Content-Type": "text/plain", "Content-Disposition": `attachment; filename="data.txt"`}, body: "hello world"},
		"https://pixeldrain.com/api/file/9d8kLq2":            {status: 200, headers: map[string]string{"Content-Type": "application/octet-stream"}, body: "raw-bytes"},
		"https://tmpfile.link/a":                             {status: 302, headers: map[string]string{"Location": "https://d.tmpfile.link/public/2026/x-uuid/notes.md"}},
		"https://d.tmpfile.link/public/2026/x-uuid/notes.md": {status: 200, headers: map[string]string{"Content-Type": "text/markdown"}, body: "# notes"},
	}}
	s, token := importFixture(t, stub, false)

	// Direct 0x0.st link: name comes from Content-Disposition, bytes land in
	// the assets category (captcha-exempt like POST /files).
	w := importRequest(t, s, token, "", `{"category":"assets","url":"https://0x0.st/abcXYZ"}`)
	if w.Code != 201 {
		t.Fatalf("import 0x0.st: %d %s", w.Code, w.Body.String())
	}
	record := importEnvelope(t, w)
	if record["contentType"] != "text/plain" || record["category"] != "assets" {
		t.Fatalf("0x0.st record: %#v", record)
	}
	content, err := s.storageService.Get(context.Background(), record["id"].(string))
	if err != nil || content != "hello world" {
		t.Fatalf("stored content: %q %v", content, err)
	}

	// Pixeldrain viewer page link is rewritten to the direct API URL.
	w = importRequest(t, s, token, "", `{"category":"assets","url":"https://pixeldrain.com/u/9d8kLq2"}`)
	if w.Code != 201 {
		t.Fatalf("import pixeldrain: %d %s", w.Code, w.Body.String())
	}
	if len(stub.calls) == 0 || stub.calls[len(stub.calls)-1].Path != "/api/file/9d8kLq2" {
		t.Fatalf("pixeldrain link was not resolved: %#v", stub.calls)
	}

	// Same-host redirect chains are followed (tmpfile.link → its CDN).
	w = importRequest(t, s, token, "", `{"category":"assets","url":"https://tmpfile.link/a"}`)
	if w.Code != 201 {
		t.Fatalf("import redirect: %d %s", w.Code, w.Body.String())
	}
	if record := importEnvelope(t, w); record["contentType"] != "text/markdown" {
		t.Fatalf("redirect record: %#v", record)
	}

	// Caller-supplied name wins for content-type sniffing.
	w = importRequest(t, s, token, "", `{"category":"assets","url":"https://pixeldrain.com/api/file/9d8kLq2","name":"logo.png"}`)
	if w.Code != 201 {
		t.Fatalf("import with name: %d %s", w.Code, w.Body.String())
	}
	if record := importEnvelope(t, w); record["contentType"] != "image/png" {
		t.Fatalf("name-sniffed content type: %#v", record)
	}
}

func TestImportFromTempHostErrors(t *testing.T) {
	responses := map[string]stubResponse{
		"https://0x0.st/gone":     {status: 404, body: "not found"},
		"https://0x0.st/private":  {status: 403, body: "forbidden"},
		"https://0x0.st/busy":     {status: 429, body: "slow down"},
		"https://0x0.st/broken":   {status: 503, body: "maintenance"},
		"https://0x0.st/page":     {status: 200, headers: map[string]string{"Content-Type": "text/html; charset=utf-8"}, body: "<html><body>viewer page</body></html>"},
		"https://0x0.st/huge":     {status: 200, headers: map[string]string{"Content-Type": "application/octet-stream", "Content-Length": fmt.Sprint(importMaxBytes + 1)}, body: "truncated-body-not-used"},
		"https://file.io/escape":  {status: 302, headers: map[string]string{"Location": "https://evil.example.com/bytes"}},
		"https://s.ee/direct.bin": {status: 200, headers: map[string]string{"Content-Type": "application/octet-stream"}, body: "ok"},
	}
	stub := &importStub{responses: responses}
	s, token := importFixture(t, stub, true)

	cases := []struct {
		name, url, code string
		status          int
	}{
		{"expired", "https://0x0.st/gone", "import_not_found", 404},
		{"refused", "https://0x0.st/private", "import_forbidden", 403},
		{"rate limited", "https://0x0.st/busy", "import_rate_limited", 429},
		{"upstream down", "https://0x0.st/broken", "import_upstream_error", 502},
		{"html page", "https://0x0.st/page", "import_html_page", 400},
		{"too large", "https://0x0.st/huge", "import_too_large", 413},
		{"redirect escape", "https://file.io/escape", "import_invalid_url", 400},
		{"non-allowlisted host", "https://example.com/file.bin", "import_invalid_url", 400},
		{"plain http", "http://0x0.st/direct.bin", "import_invalid_url", 400},
	}
	for _, tc := range cases {
		if tc.url == "" {
			continue
		}
		w := importRequest(t, s, token, "file_write", fmt.Sprintf(`{"category":"assets","url":%q}`, tc.url))
		if w.Code != tc.status {
			t.Fatalf("%s: status %d, want %d — %s", tc.name, w.Code, tc.status, w.Body.String())
		}
		var out struct {
			Error struct {
				Code    string         `json:"code"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		if err := json.NewDecoder(w.Body).Decode(&out); err != nil || out.Error.Code == "" {
			t.Fatalf("%s: no error envelope: %v %s", tc.name, err, w.Body.String())
		}
		if out.Error.Code != tc.code {
			t.Fatalf("%s: code %q, want %q", tc.name, out.Error.Code, tc.code)
		}
		if tc.name == "redirect escape" && out.Error.Details["reason"] != "redirect" {
			t.Fatalf("redirect escape details: %#v", out.Error.Details)
		}
	}

	// Route-level CAPTCHA applies uniformly to assets imports as well.
	if w := importRequest(t, s, token, "", `{"category":"assets","url":"https://s.ee/direct.bin"}`); w.Code != 403 || !strings.Contains(w.Body.String(), "recaptcha_required") {
		t.Fatalf("asset import without captcha: %d %s", w.Code, w.Body.String())
	}
	// The allowlisted direct link still succeeds after all the failures.
	if w := importRequest(t, s, token, "file_write", `{"category":"assets","url":"https://s.ee/direct.bin"}`); w.Code != 201 {
		t.Fatalf("s.ee direct import: %d %s", w.Code, w.Body.String())
	}

	// testdata 类别的链接导入随统一上传组件恢复：管理者可把链接转存为
	// 本题的测试数据文件。
	owner, ownerToken := fixUser(t, s, "import-owner@example.com")
	contestProblemFixture(t, s, owner.String(), "import-task", true)
	w := importRequest(t, s, ownerToken, "file_write", `{"category":"testdata","problemSlug":"import-task","url":"https://s.ee/direct.bin"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("testdata import must succeed: %d %s", w.Code, w.Body.String())
	}
	if record := importEnvelope(t, w); record["category"] != "testdata" || record["problemSlug"] != "import-task" {
		t.Fatalf("testdata record: %#v", record)
	}

	// Problem-file tree imports accept the queued operationId and keep a
	// root-level name in the canonical file tree.
	operationID := uuid.New()
	problemImport := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/problems/import-task/files/import", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+ownerToken)
		r.Header.Set("X-Recaptcha-Token", "problem_write")
		rec := httptest.NewRecorder()
		withTestEditorVersion(s, r)
		s.Router().ServeHTTP(rec, r)
		return rec
	}
	beforeCalls := len(stub.calls)
	invalid := problemImport(`{"url":"https://s.ee/direct.bin","name":"root.in","operationId":"not-a-uuid"}`)
	if invalid.Code != http.StatusBadRequest || len(stub.calls) != beforeCalls {
		t.Fatalf("invalid operationId should fail before fetching: %d calls=%d body=%s", invalid.Code, len(stub.calls)-beforeCalls, invalid.Body.String())
	}
	imported := problemImport(fmt.Sprintf(`{"url":"https://s.ee/direct.bin","name":"root.in","operationId":%q}`, operationID.String()))
	if imported.Code != http.StatusCreated {
		t.Fatalf("problem root import: %d %s", imported.Code, imported.Body.String())
	}
	var result struct {
		Data struct {
			Items []map[string]any `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(imported.Body.Bytes(), &result); err != nil || len(result.Data.Items) != 1 || result.Data.Items[0]["path"] != "root.in" {
		t.Fatalf("problem root import response: err=%v body=%s", err, imported.Body.String())
	}

	// Anonymous callers are rejected by the auth middleware like every other
	// file write.
	if w := importRequest(t, s, "", "", `{"category":"assets","url":"https://s.ee/direct.bin"}`); w.Code != 401 {
		t.Fatalf("anonymous import: %d", w.Code)
	}
}

func TestImportHostAllowlist(t *testing.T) {
	allowed := []string{"0x0.st", "pixeldrain.com", "file.io", "s.ee", "tmpfile.link", "tfdl.net"}
	for _, host := range []string{
		"0x0.st", "pixeldrain.com", "www.pixeldrain.com", "file.io", "www.file.io",
		"s.ee", "www.s.ee", "tmpfile.link", "d.tmpfile.link", "d1.tfdl.net", "d10.tfdl.net",
	} {
		if !hostAllowed(host, allowed) {
			t.Fatalf("host %q must be allowed", host)
		}
	}
	for _, host := range []string{"example.com", "evil-0x0.st", "0x0.st.evil.com", "pixeldrain.com.evil.com", "tfdl.net.evil.com", "localhost", "127.0.0.1"} {
		if hostAllowed(host, allowed) {
			t.Fatalf("host %q must be rejected", host)
		}
	}
}

func TestImportSanitizeAndResolve(t *testing.T) {
	if got := importSanitizeName(`..\..\/weird *name*.txt`); got != `....weird *name*.txt` {
		t.Fatalf("sanitize windows path: %q", got)
	}
	if got := importSanitizeName(strings.Repeat("x", 260)); len(got) != 200 {
		t.Fatalf("sanitize length: %d", len(got))
	}
	parsed, _ := url.Parse("https://www.pixeldrain.com/l/abc123?referrer=x")
	got := resolveImportURL(parsed)
	if got.Host != "pixeldrain.com" || got.Path != "/api/file/abc123" || got.RawQuery != "" {
		t.Fatalf("resolve pixeldrain /l/: %v", got)
	}
	parsed, _ = url.Parse("https://0x0.st/plain")
	if resolveImportURL(parsed) != parsed {
		t.Fatal("non-pixeldrain links must pass through unchanged")
	}
}

func TestImportFileNameDecodesPercentEncoding(t *testing.T) {
	target := &url.URL{Scheme: "https", Host: "d.tmpfile.link", Path: "/public/2026/uuid/SCP2026%20S1%20%E5%85%A8%E5%8D%B7.pdf"}
	name := importFileName(&http.Response{}, target, "")
	if name != "SCP2026 S1 全卷.pdf" {
		t.Fatalf("percent-decoded name: %q", name)
	}
}

func TestImportTmpfileArchiveCDN(t *testing.T) {
	const direct = "https://zip4.tempfilestorage.link/public/2026-10-20/540beb4b-a4ba-49a8-b45e-3a97a7c4bc94/space_schemes_organizer_draft_v1.zip"
	stub := &importStub{responses: map[string]stubResponse{
		direct:                          {status: 200, headers: map[string]string{"Content-Type": "application/zip"}, body: "zip-fixture"},
		"https://tmpfile.link/archive":  {status: 302, headers: map[string]string{"Location": direct}},
		"https://tmpfile.link/bad-port": {status: 302, headers: map[string]string{"Location": "https://zip4.tempfilestorage.link:444/file.zip"}},
		"https://tmpfile.link/bad-user": {status: 302, headers: map[string]string{"Location": "https://user:secret@zip4.tempfilestorage.link/file.zip"}},
	}}
	s, token := importFixture(t, stub, false)
	for _, link := range []string{direct, "https://tmpfile.link/archive"} {
		w := importRequest(t, s, token, "", `{"category":"assets","url":"`+link+`"}`)
		if w.Code != 201 {
			t.Fatalf("CDN import: %d %s", w.Code, w.Body.String())
		}
		record := importEnvelope(t, w)
		if record["contentType"] != "application/zip" {
			t.Fatal(record)
		}
		content, err := s.storageService.Get(context.Background(), record["id"].(string))
		if err != nil || content != "zip-fixture" {
			t.Fatalf("CDN content lost: %q %v", content, err)
		}
	}
	for _, link := range []string{"https://tmpfile.link/bad-port", "https://tmpfile.link/bad-user", "https://zip4.tempfilestorage.link.example/file.zip"} {
		w := importRequest(t, s, token, "", `{"category":"assets","url":"`+link+`"}`)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "import_invalid_url") {
			t.Fatalf("invalid link accepted: %d %s", w.Code, w.Body.String())
		}
	}
	fetched, err := s.fetchImport(context.Background(), "https://tmpfile.link/archive", "")
	if err != nil || fetched.Name != "space_schemes_organizer_draft_v1.zip" {
		t.Fatalf("redirect filename lost: %+v %v", fetched, err)
	}
}

func TestImportVerifiesBeforeConsumingProviderLink(t *testing.T) {
	stub := &importStub{responses: map[string]stubResponse{
		"https://file.io/once": {status: 200, body: "fixture"},
	}}
	s, token := importFixture(t, stub, true)
	owner, err := s.auth.ParseAccess(token)
	if err != nil {
		t.Fatal(err)
	}
	mustCreateProblem(t, s, owner, "import-once", uuid.Nil, false, false)
	body := `{"category":"testdata","problemSlug":"import-once","url":"https://file.io/once"}`
	w := importRequest(t, s, token, "", body)
	if w.Code != 403 || len(stub.calls) != 0 {
		t.Fatalf("unverified request consumed provider link: %d calls=%d", w.Code, len(stub.calls))
	}
	w = importRequest(t, s, token, "file_write", body)
	if w.Code != 201 || len(stub.calls) != 1 {
		t.Fatalf("verified import: %d calls=%d: %s", w.Code, len(stub.calls), w.Body.String())
	}
}

func TestStatementAttachmentLinkImport(t *testing.T) {
	stub := &importStub{responses: map[string]stubResponse{
		"https://pixeldrain.com/api/file/img": {status: 200, headers: map[string]string{"Content-Type": "image/png", "Content-Disposition": "attachment; filename=diagram.png"}, body: "image data"},
		"https://file.io/page":                {status: 200, headers: map[string]string{"Content-Type": "text/html"}, body: "<html>expired</html>"},
		"https://file.io/big":                 {status: 200, headers: map[string]string{"Content-Length": "20971521"}},
	}}
	s, _ := importFixture(t, stub, false)
	_, viewer := fixUser(t, s, "attachment-viewer@example.com")
	owner, editor := fixUser(t, s, "attachment-editor@example.com")
	contestProblemFixture(t, s, owner.String(), "diagram", true)
	post := func(token, payload string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("POST", "/problems/diagram/attachments", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", uuid.NewString())
		w := httptest.NewRecorder()
		s.Router().ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("attachment import returned %d, want %d: %s", w.Code, status, w.Body.String())
		}
		return w
	}
	const payload = `{"url":"https://pixeldrain.com/u/img","name":"","contentType":""}`
	post(viewer, payload, http.StatusForbidden)
	post(editor, `{"url":"https://example.invalid/file"}`, http.StatusBadRequest)
	post(editor, `{"url":""}`, http.StatusBadRequest)
	if len(stub.calls) != 0 {
		t.Fatal("invalid or unauthorized import reached provider")
	}
	post(editor, `{"url":"https://file.io/page"}`, http.StatusBadRequest)
	post(editor, `{"url":"https://file.io/big"}`, http.StatusRequestEntityTooLarge)
	result := importEnvelope(t, post(editor, payload, http.StatusCreated))
	id, ok := result["fileId"].(string)
	if !ok || result["reference"] != "/assets/"+id || !s.storageService.IsStatementAttachment(t.Context(), "diagram", id) {
		t.Fatalf("missing scoped attachment: %v", result)
	}
	file, err := s.storageService.Record(id)
	if err != nil || file.Name != "diagram.png" || file.ContentType != "image/png" {
		t.Fatalf("unexpected attachment metadata: %+v, %v", file, err)
	}
}
