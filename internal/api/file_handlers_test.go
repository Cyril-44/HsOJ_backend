package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

func TestFileDownloadAuthorizationAndCaptcha(t *testing.T) {
	verifier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if r.Form.Get("secret") != "v3-secret" {
			t.Error("download did not select v3 secret")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "score": 0.9, "action": r.Form.Get("response")})
	}))
	defer verifier.Close()
	s := New(config.Config{JWTAccessSecret: "a", JWTRefreshSecret: "r", AccessTokenTTL: time.Hour, RefreshTokenTTL: time.Hour, RecaptchaEnabled: true, RecaptchaV3SecretKey: "v3-secret", RecaptchaVerifyURL: verifier.URL, RecaptchaV3MinScore: 0.5})
	_, adminToken := fixUser(t, s, "file-admin@example.com")
	owner, ownerToken := fixUser(t, s, "file-owner@example.com")
	_, otherToken := fixUser(t, s, "file-other@example.com")
	data := contestProblemFixture(t, s, owner.String(), "file-task", problem.VisibilityPublic)
	testID := data.Groups[0].Cases[0].Input.FileID.String()
	asset, err := s.storageService.Put(context.Background(), storage.Assets, owner, "", "image", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	node, err := s.storageService.Upload(context.Background(), owner, "private.txt", "text/plain", "private")
	if err != nil {
		t.Fatal(err)
	}
	router := s.Router()
	request := func(method, path, token, captcha, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if captcha != "" {
			r.Header.Set("X-Recaptcha-Token", captcha)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	for _, id := range []string{testID, asset.ID, node.FileID} {
		for _, suffix := range []string{"raw", "download-url"} {
			w := request("GET", "/files/"+id+"/"+suffix, "", "file_download", "")
			if w.Code != 401 {
				t.Fatalf("anonymous %s/%s: %d", id, suffix, w.Code)
			}
		}
	}
	for _, suffix := range []string{"raw", "download-url"} {
		path := "/files/" + node.FileID + "/" + suffix
		for _, token := range []string{otherToken, adminToken} {
			if w := request("GET", path, token, "file_download", ""); w.Code != 403 {
				t.Fatalf("non-owner %s: %d", suffix, w.Code)
			}
		}
		if w := request("GET", path, ownerToken, "", ""); w.Code != 403 || !strings.Contains(w.Body.String(), "recaptcha_required") {
			t.Fatalf("missing captcha: %d %s", w.Code, w.Body.String())
		}
		if w := request("GET", path, ownerToken, "wrong_action", ""); w.Code != 403 {
			t.Fatalf("wrong captcha action: %d", w.Code)
		}
		if w := request("GET", path, ownerToken, "file_download", ""); w.Code != 200 {
			t.Fatalf("owner download: %d %s", w.Code, w.Body.String())
		}
		if w := request("GET", "/files/"+asset.ID+"/"+suffix, otherToken, "", ""); w.Code != 200 {
			t.Fatalf("asset must not require captcha: %d", w.Code)
		}
	}
	// Upload exemptions and action selection must match the category, too.
	if w := request("POST", "/files", ownerToken, "", `{"category":"assets","contentBase64":"AAECA/8=","contentType":"image/png"}`); w.Code != 201 {
		t.Fatalf("asset upload captcha exemption: %d %s", w.Code, w.Body.String())
	}
	for _, upload := range []struct{ path, body string }{
		{"/files", `{"category":"testdata","problemSlug":"file-task","content":"test"}`},
		{"/drives/me/nodes", `{"name":"binary.bin","contentBase64":"AAECA/8="}`},
	} {
		if w := request("POST", upload.path, ownerToken, "", upload.body); w.Code != 403 || !strings.Contains(w.Body.String(), "recaptcha_required") {
			t.Fatalf("upload captcha required: %d %s", w.Code, w.Body.String())
		}
		if w := request("POST", upload.path, ownerToken, "file_write", upload.body); w.Code != 201 {
			t.Fatalf("upload captcha action: %d %s", w.Code, w.Body.String())
		}
	}

	// Testdata downloads default-allow problem managers (owner, grants,
	// platform admins); ordinary readers stay denied until a manager
	// explicitly enables the per-file policy.
	path := "/files/" + testID
	if w := request("GET", path+"/raw", ownerToken, "file_download", ""); w.Code != 200 {
		t.Fatalf("manager default download: %d %s", w.Code, w.Body.String())
	}
	if w := request("GET", path+"/raw", otherToken, "file_download", ""); w.Code != 403 {
		t.Fatalf("reader default deny: %d", w.Code)
	}
	if w := request("GET", path+"/raw", adminToken, "file_download", ""); w.Code != 200 {
		t.Fatalf("platform admin default download: %d", w.Code)
	}
	if w := request("PATCH", path+"/download-policy", otherToken, "file_write", `{"allowed":true,"reason":"steal"}`); w.Code != 403 {
		t.Fatalf("non-manager policy: %d", w.Code)
	}
	if w := request("PATCH", path+"/download-policy", ownerToken, "file_write", `{"allowed":true,"reason":"release"}`); w.Code != 200 {
		t.Fatalf("enable: %d %s", w.Code, w.Body.String())
	}
	if w := request("GET", path+"/raw", otherToken, "file_download", ""); w.Code != 200 {
		t.Fatalf("allowed testdata: %d %s", w.Code, w.Body.String())
	}
	if w := request("PATCH", path+"/download-policy", ownerToken, "file_write", `{"allowed":false,"reason":"withdraw"}`); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w := request("GET", path+"/raw", otherToken, "file_download", ""); w.Code != 403 {
		t.Fatalf("revoked download: %d", w.Code)
	}
	w := request("GET", path+"/download-policy", ownerToken, "file_read", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"revisionNo":2`) {
		t.Fatalf("policy history: %d %s", w.Code, w.Body.String())
	}
	// Assets cannot be relabelled as userdata through the drive alias.
	if w := request("GET", "/drives/me/files/"+asset.ID+"/download-url", otherToken, "file_download", ""); w.Code != 403 {
		t.Fatalf("drive category bypass: %d", w.Code)
	}
	// An enabled flag alone does not grant access to a private problem.
	private := contestProblemFixture(t, s, owner.String(), "private-file-task", problem.VisibilityPrivate)
	privateID := private.Groups[0].Cases[0].Input.FileID.String()
	if _, err := s.storageService.SetDownloadPolicy(context.Background(), owner, privateID, true, "release"); err != nil {
		t.Fatal(err)
	}
	if w := request("GET", "/files/"+privateID+"/raw", otherToken, "file_download", ""); w.Code != 403 {
		t.Fatalf("private problem testdata: %d", w.Code)
	}
}

func TestFileUploadCategoriesAndReferences(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "upload-owner@example.com")
	data := contestProblemFixture(t, s, owner.String(), "upload-task", problem.VisibilityPublic)
	assetRef := data.Groups[0].Cases[0].Input
	if assetRef.FileID == uuid.Nil || assetRef.Text != "" {
		t.Fatal("test data must persist as a file reference")
	}
	stored, err := s.storageService.Record(assetRef.FileID.String())
	if err != nil {
		t.Fatal(err)
	}
	if stored.ObjectKey != "testdata/"+stored.ID {
		t.Fatalf("unexpected testdata key: %s", stored.ObjectKey)
	}
	w := doJSON(t, s, "POST", "/files", token, `{"category":"assets","contentType":"image/png","contentBase64":"AAECA/8="}`)
	if w.Code != 201 {
		t.Fatalf("asset upload: %d %s", w.Code, w.Body.String())
	}
	var response struct {
		Data storage.FileRecord `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Data.ObjectKey != "assets/"+response.Data.ID {
		t.Fatal("incorrect asset key")
	}
	raw := doJSON(t, s, "GET", "/files/"+response.Data.ID+"/raw", token, "")
	if raw.Code != 200 || raw.Body.String() != string([]byte{0, 1, 2, 3, 255}) {
		t.Fatalf("binary roundtrip: %d %q", raw.Code, raw.Body.String())
	}
	// A different category cannot be attached as test input to exfiltrate bytes.
	_, err = s.problemService.PublishTestdataDraft(owner, "upload-task", problem.DraftInput{
		TypeCode: "traditional",
		Groups: []problem.DraftGroup{{Name: "bad", ScoringType: "sum", ScoreWeight: 100, Cases: []problem.DraftCase{{
			Type: "traditional", Weight: 1, Input: problem.Asset{FileID: uuid.MustParse(response.Data.ID)}, ExpectedOutput: problem.Asset{Text: "answer"},
		}}}},
		Reason: "attempt exfiltration",
	})
	if err == nil {
		t.Fatal("asset accepted as testdata")
	}
	for _, body := range []string{`{"category":"userdata","content":"x"}`, `{"category":"../assets","content":"x"}`, `{"category":"assets","contentBase64":"bad"}`, `{"category":"assets","content":"x","contentBase64":"eA=="}`} {
		if w := doJSON(t, s, "POST", "/files", token, body); w.Code != 400 {
			t.Fatalf("bad upload accepted: %s (%d)", body, w.Code)
		}
	}
	// Historical versions remain tied to their actual owner.
	node, err := s.storageService.Upload(context.Background(), owner, "file", "text/plain", "old")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.storageService.NewVersion(context.Background(), owner, node.ID, "text/plain", "new"); err != nil {
		t.Fatal(err)
	}
	if w := doJSON(t, s, "GET", fmt.Sprintf("/files/%s/raw", node.FileID), token, ""); w.Code != 200 || w.Body.String() != "old" {
		t.Fatalf("historical download: %d %s", w.Code, w.Body.String())
	}
}
