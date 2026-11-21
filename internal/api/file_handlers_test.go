package api

import (
	"context"
	"encoding/json"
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
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "hostname": "example.com", "score": 0.9, "action": r.Form.Get("response")})
	}))
	defer verifier.Close()
	s := New(config.Config{JWTAccessSecret: "a", JWTRefreshSecret: "r", AccessTokenTTL: time.Hour, RefreshTokenTTL: time.Hour, RecaptchaEnabled: true, RecaptchaV3SecretKey: "v3-secret", RecaptchaVerifyURL: verifier.URL, RecaptchaV3MinScore: 0.5})
	_, adminToken := fixUser(t, s, "file-admin@example.com")
	owner, ownerToken := fixUser(t, s, "file-owner@example.com")
	_, otherToken := fixUser(t, s, "file-other@example.com")
	data := contestProblemFixture(t, s, owner.String(), "file-task", true)
	testID := data.Groups[0].Cases[0].Input.FileID.String()
	asset, err := s.storageService.Put(context.Background(), storage.Assets, owner, "", "image", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	node := createDriveFileForTest(t, s, owner, "private.txt", "private")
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
			w := request("GET", "/personal/files/"+id+"/"+suffix, "", "file_read", "")
			if w.Code != 401 {
				t.Fatalf("anonymous %s/%s: %d", id, suffix, w.Code)
			}
		}
	}
	for _, suffix := range []string{"raw", "download-url"} {
		path := "/personal/files/" + node.FileID + "/" + suffix
		for _, token := range []string{otherToken, adminToken} {
			if w := request("GET", path, token, "file_read", ""); w.Code != 403 {
				t.Fatalf("non-owner %s: %d", suffix, w.Code)
			}
		}
		if w := request("GET", path, ownerToken, "", ""); suffix == "raw" && (w.Code != 403 || !strings.Contains(w.Body.String(), "recaptcha_required")) {
			t.Fatalf("missing captcha: %d %s", w.Code, w.Body.String())
		}
		if w := request("GET", path, ownerToken, "wrong_action", ""); suffix == "raw" && w.Code != 403 {
			t.Fatalf("wrong captcha action: %d", w.Code)
		}
		if w := request("GET", path, ownerToken, "file_read", ""); w.Code != 200 {
			t.Fatalf("owner download: %d %s", w.Code, w.Body.String())
		}
		// Route-level policy applies uniformly to assets on /raw (reusable file_read),
		// while download-url defaults to disabled.
		if suffix == "raw" {
			if w := request("GET", "/personal/files/"+asset.ID+"/"+suffix, otherToken, "", ""); w.Code != 403 || !strings.Contains(w.Body.String(), "recaptcha_required") {
				t.Fatalf("asset raw must follow route captcha policy: %d %s", w.Code, w.Body.String())
			}
			if w := request("GET", "/personal/files/"+asset.ID+"/"+suffix, otherToken, "file_read", ""); w.Code != 200 {
				t.Fatalf("asset raw with file_read token: %d %s", w.Code, w.Body.String())
			}
		} else if w := request("GET", "/personal/files/"+asset.ID+"/"+suffix, otherToken, "", ""); w.Code != 200 {
			t.Fatalf("download-url default disabled: %d %s", w.Code, w.Body.String())
		}
	}
	// Reusable file_read proof works across multiple /personal/files/{id}/raw downloads.
	proofReq := httptest.NewRequest("POST", "/auth/recaptcha/file_read", nil)
	proofReq.Header.Set("Authorization", "Bearer "+otherToken)
	proofReq.Header.Set("X-Recaptcha-Token", "file_read")
	proofRec := httptest.NewRecorder()
	router.ServeHTTP(proofRec, proofReq)
	if proofRec.Code != 200 {
		t.Fatalf("file_read proof exchange: %d %s", proofRec.Code, proofRec.Body.String())
	}
	var proofResp struct {
		Data struct {
			Proof string `json:"proof"`
		} `json:"data"`
	}
	if err := json.Unmarshal(proofRec.Body.Bytes(), &proofResp); err != nil || proofResp.Data.Proof == "" {
		t.Fatalf("file_read proof decode: %v %s", err, proofRec.Body.String())
	}
	for i := 0; i < 3; i++ {
		r := httptest.NewRequest("GET", "/personal/files/"+asset.ID+"/raw", nil)
		r.Header.Set("Authorization", "Bearer "+otherToken)
		r.Header.Set("X-Recaptcha-Proof", proofResp.Data.Proof)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("asset raw with reusable file_read proof #%d: %d %s", i, w.Code, w.Body.String())
		}
	}
	// POST /personal/files follows route-level file_write policy uniformly.
	if w := request("POST", "/personal/files", ownerToken, "", `{"category":"assets","contentBase64":"AAECA/8=","contentType":"image/png"}`); w.Code != 403 || !strings.Contains(w.Body.String(), "recaptcha_required") {
		t.Fatalf("asset upload without captcha: %d %s", w.Code, w.Body.String())
	}
	if w := request("POST", "/personal/files", ownerToken, "file_write", `{"category":"assets","contentBase64":"AAECA/8=","contentType":"image/png"}`); w.Code != 201 {
		t.Fatalf("asset upload with file_write captcha: %d %s", w.Code, w.Body.String())
	}
	uploadBody := `{"expectedRevision":1,"files":[{"name":"binary.bin","contentBase64":"AAECA/8="}]}`
	if w := request("POST", "/personal/drive/entries", ownerToken, "", uploadBody); w.Code != 403 || !strings.Contains(w.Body.String(), "recaptcha_required") {
		t.Fatalf("upload captcha required: %d %s", w.Code, w.Body.String())
	}
	if w := request("POST", "/personal/drive/entries", ownerToken, "file_write", uploadBody); w.Code != 201 {
		t.Fatalf("upload captcha action: %d %s", w.Code, w.Body.String())
	}

	// Testdata downloads default-allow problem managers (owner, grants,
	// platform admins); ordinary readers are denied outright — the per-file
	// download-policy API is gone and readers use problem-scoped previews.
	path := "/personal/files/" + testID
	if w := request("GET", path+"/raw", ownerToken, "file_read", ""); w.Code != 200 {
		t.Fatalf("manager default download: %d", w.Code)
	}
	if w := request("GET", path+"/raw", otherToken, "file_read", ""); w.Code != 403 {
		t.Fatalf("reader default deny: %d", w.Code)
	}
	if w := request("GET", path+"/raw", adminToken, "file_read", ""); w.Code != 200 {
		t.Fatalf("platform admin default download: %d", w.Code)
	}
	// The old drive-specific download alias was removed; generic downloads
	// continue to derive authorization from the file registry category.
	if w := request("GET", "/personal/drive/files/"+asset.ID+"/download-url", otherToken, "file_read", ""); w.Code != http.StatusNotFound {
		t.Fatalf("legacy drive download alias should be gone: %d", w.Code)
	}
	// Testdata of a private problem stays closed to non-managers.
	private := contestProblemFixture(t, s, owner.String(), "private-file-task", false)
	privateID := private.Groups[0].Cases[0].Input.FileID.String()
	if w := request("GET", "/personal/files/"+privateID+"/raw", otherToken, "file_read", ""); w.Code != 403 {
		t.Fatalf("private problem testdata: %d", w.Code)
	}
}

func TestProblemBoundStatementAssetIsNotGenericDownloadable(t *testing.T) {
	s := New(config.Config{JWTAccessSecret: "a", JWTRefreshSecret: "r", AccessTokenTTL: time.Hour, RefreshTokenTTL: time.Hour})
	owner, _ := fixUser(t, s, "statement-attachment-owner@example.com")
	contestProblemFixture(t, s, owner.String(), "bound-attachment", true)
	bound, err := s.storageService.PutStatementAttachment(context.Background(), owner, "bound-attachment", "x.png", "image", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.downloadableFile(owner, bound.ID); err != storage.ErrForbidden {
		t.Fatalf("generic download accepted problem-bound attachment: %v", err)
	}
	standalone, err := s.storageService.Put(context.Background(), storage.Assets, owner, "", "image", "image/png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.downloadableFile(owner, standalone.ID); err != nil {
		t.Fatalf("standalone asset download rejected: %v", err)
	}
}

func TestFileUploadCategoriesAndReferences(t *testing.T) {
	s := fixServer(t)
	owner, token := fixUser(t, s, "upload-owner@example.com")
	data := contestProblemFixture(t, s, owner.String(), "upload-task", true)
	assetRef := data.Groups[0].Cases[0].Input
	if assetRef.FileID == uuid.Nil || assetRef.Text != "" {
		t.Fatal("test data must persist as a file reference")
	}
	stored, err := s.storageService.Record(assetRef.FileID.String())
	if err != nil {
		t.Fatal(err)
	}
	if stored.ObjectKey != stored.ID {
		t.Fatalf("unexpected testdata key: %s", stored.ObjectKey)
	}
	w := doJSON(t, s, "POST", "/personal/files", token, `{"category":"assets","contentType":"image/png","contentBase64":"AAECA/8="}`)
	if w.Code != 201 {
		t.Fatalf("asset upload: %d %s", w.Code, w.Body.String())
	}
	var response struct {
		Data storage.FileRecord `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Data.ObjectKey != response.Data.ID {
		t.Fatal("incorrect asset key")
	}
	raw := doJSON(t, s, "GET", "/personal/files/"+response.Data.ID+"/raw", token, "")
	if raw.Code != 200 || raw.Body.String() != string([]byte{0, 1, 2, 3, 255}) {
		t.Fatalf("binary roundtrip: %d %q", raw.Code, raw.Body.String())
	}
	// A different category cannot be attached as test input to exfiltrate bytes.
	_, err = publishDataset(s.problemService, owner, "upload-task", datasetInput{
		TypeCode: "traditional",
		Groups: []problem.DraftGroup{{Name: "bad", ScoringType: "sum", Cases: []problem.DraftCase{{
			Type: "traditional", Input: problem.Asset{FileID: uuid.MustParse(response.Data.ID)}, ExpectedOutput: problem.Asset{Text: "answer"},
		}}}},
		Reason: "attempt exfiltration",
	})
	if err == nil {
		t.Fatal("asset accepted as testdata")
	}
	for _, body := range []string{`{"category":"userdata","content":"x"}`, `{"category":"../assets","content":"x"}`, `{"category":"assets","contentBase64":"bad"}`, `{"category":"assets","content":"x","contentBase64":"eA=="}`} {
		if w := doJSON(t, s, "POST", "/personal/files", token, body); w.Code != 400 {
			t.Fatalf("bad upload accepted: %s (%d)", body, w.Code)
		}
	}
}
