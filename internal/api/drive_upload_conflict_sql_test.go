package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"hsoj/internal/platform/config"
)

// driveConflictS3Fixture is a small in-memory S3 endpoint for the real MinIO
// client. API and SQL behavior remain real; only object bytes are isolated here.
func driveConflictS3Fixture(t *testing.T) string {
	t.Helper()
	var mu sync.Mutex
	objects := map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == "GET" && r.URL.Query().Has("location") {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
			return
		}
		if strings.Count(strings.Trim(r.URL.Path, "/"), "/") == 0 {
			if r.Method == "GET" {
				_, _ = io.WriteString(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
			}
			return
		}
		switch r.Method {
		case http.MethodPut:
			var reader io.Reader = r.Body
			if strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
				reader = httputil.NewChunkedReader(reader)
			}
			raw, err := io.ReadAll(reader)
			if err != nil {
				t.Errorf("read fake S3 upload: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			objects[r.URL.Path] = raw
			w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
		case http.MethodGet, http.MethodHead:
			raw, ok := objects[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("ETag", `"d41d8cd98f00b204e9800998ecf8427e"`)
			w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
			w.Header().Set("Content-Type", "text/plain")
			if r.Method == http.MethodGet {
				_, _ = io.Copy(w, bytes.NewReader(raw))
			}
		case http.MethodDelete:
			delete(objects, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unsupported fake S3 request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

// TestSQLDriveUploadConflictResolution crosses API instances to prove that a
// staged collision is durable, owner-scoped, and committed as one history
// revision only after an explicit resolution. PostgreSQL is gated by LIVE_DATABASE_URL;
// object storage uses an in-test S3 fixture to avoid external MinIO dependencies.
func TestSQLDriveUploadConflictResolution(t *testing.T) {
	databaseURL := os.Getenv("LIVE_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("isolated LIVE_DATABASE_URL required")
	}
	endpoint := driveConflictS3Fixture(t)
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		t.Fatalf("parse LIVE_DATABASE_URL: %v", err)
	}
	databaseName := strings.TrimPrefix(parsed.Path, "/")
	if (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") || !(databaseName == "hsoj_drive_api" || databaseName == "hsoj_drive_problem" || databaseName == "hsoj_drive_review" || strings.HasPrefix(databaseName, "hsoj_ci_")) {
		t.Fatalf("refusing drive conflict test against non-isolated database %q", databaseName)
	}

	bucket := "drive-conflict-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	cfg := config.Config{
		AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour,
		JWTAccessSecret: "drive-conflict-access", JWTRefreshSecret: "drive-conflict-refresh",
		DatabaseURL: databaseURL, MinIOEndpoint: endpoint,
		MinIOAccessKey: "fixture-access", MinIOSecretKey: "fixture-secret",
		MinIOBucket: bucket,
	}
	first, err := NewWithError(cfg)
	if err != nil {
		t.Fatalf("open first API instance: %v", err)
	}
	t.Cleanup(first.Close)
	second, err := NewWithError(cfg)
	if err != nil {
		t.Fatalf("open second API instance: %v", err)
	}
	t.Cleanup(second.Close)

	ownerID, ownerToken := fixUser(t, first, "drive-conflict-"+uuid.NewString()+"@hsoj.local")
	_, otherToken := fixUser(t, first, "drive-conflict-other-"+uuid.NewString()+"@hsoj.local")
	seed := doJSON(t, first, http.MethodPost, "/personal/drive/entries", ownerToken,
		`{"expectedRevision":0,"files":[{"name":"old.txt","content":"original"}]}`)
	if seed.Code != http.StatusCreated {
		t.Fatalf("seed existing file: %d %s", seed.Code, seed.Body.String())
	}

	opID := uuid.NewString()
	staged := doJSON(t, first, http.MethodPost, "/personal/drive/entries", ownerToken,
		fmt.Sprintf(`{"expectedRevision":1,"operationId":%q,"files":[{"name":"plain.txt","content":"plain"},{"name":"old.txt","content":"replacement"},{"name":"tail.txt","content":"tail"}]}`, opID))
	if staged.Code != http.StatusConflict || !strings.Contains(staged.Body.String(), `"code":"drive_upload_conflict"`) {
		t.Fatalf("expected resolvable conflict: %d %s", staged.Code, staged.Body.String())
	}
	changedPending := doJSON(t, second, http.MethodPost, "/personal/drive/entries", ownerToken,
		fmt.Sprintf(`{"expectedRevision":1,"operationId":%q,"files":[{"name":"different.txt","content":"different"}]}`, opID))
	if changedPending.Code != http.StatusConflict || !strings.Contains(changedPending.Body.String(), `"code":"operation_id_conflict"`) {
		t.Fatalf("reused pending operation ID with different payload: %d %s", changedPending.Code, changedPending.Body.String())
	}
	var conflictEnvelope struct {
		Error struct {
			Details struct {
				OperationID string `json:"operationId"`
				ChoiceIndex int    `json:"choiceIndex"`
				Conflict    struct {
					Index    int                             `json:"index"`
					Existing struct{ ID, Path, Name string } `json:"existing"`
				} `json:"conflict"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(staged.Body.Bytes(), &conflictEnvelope); err != nil {
		t.Fatal(err)
	}
	c := conflictEnvelope.Error.Details
	if c.OperationID != opID || c.ChoiceIndex != 0 || c.Conflict.Index != 1 || c.Conflict.Existing.ID == "" || c.Conflict.Existing.Path != "old.txt" {
		t.Fatalf("unexpected conflict identity: %+v", c)
	}

	// The pending request is owner-scoped and has not published the plain prefix.
	foreign := doJSON(t, second, http.MethodPost, "/personal/drive/uploads/"+opID+"/resolve", otherToken,
		`{"choices":[]}`)
	if foreign.Code != http.StatusNotFound {
		t.Fatalf("other owner resolved staged upload: %d %s", foreign.Code, foreign.Body.String())
	}
	page := doJSON(t, second, http.MethodGet, "/personal/drive/entries?pageSize=100", ownerToken, "")
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `"revision":1`) || strings.Contains(page.Body.String(), `"plain.txt"`) || strings.Contains(page.Body.String(), `"tail.txt"`) {
		t.Fatalf("conflicted batch published a prefix: %d %s", page.Code, page.Body.String())
	}

	resolveBody := fmt.Sprintf(`{"choices":[{"index":1,"path":"old.txt","existingId":%q,"action":"rename","existingName":"old-before.txt","incomingName":"new.txt"}]}`, c.Conflict.Existing.ID)
	resolved := doJSON(t, second, http.MethodPost, "/personal/drive/uploads/"+opID+"/resolve", ownerToken, resolveBody)
	if resolved.Code != http.StatusCreated || !strings.Contains(resolved.Body.String(), `"revision":2`) {
		t.Fatalf("resolve staged upload: %d %s", resolved.Code, resolved.Body.String())
	}
	for _, name := range []string{"plain.txt", "old-before.txt", "new.txt", "tail.txt"} {
		if !strings.Contains(resolved.Body.String(), `"name":"`+name+`"`) {
			t.Fatalf("rename resolution omitted %q: %s", name, resolved.Body.String())
		}
	}
	replayed := doJSON(t, first, http.MethodPost, "/personal/drive/uploads/"+opID+"/resolve", ownerToken, resolveBody)
	var firstReplay, secondReplay struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(resolved.Body.Bytes(), &firstReplay); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(replayed.Body.Bytes(), &secondReplay); err != nil {
		t.Fatal(err)
	}
	if replayed.Code != http.StatusCreated || !bytes.Equal(firstReplay.Data, secondReplay.Data) {
		t.Fatalf("identical resolution did not replay result: %d %s (first %s)", replayed.Code, replayed.Body.String(), resolved.Body.String())
	}
	history := doJSON(t, first, http.MethodGet, "/personal/drive/history", ownerToken, "")
	if history.Code != http.StatusOK || !strings.Contains(history.Body.String(), `"total":2`) {
		t.Fatalf("resolution should append exactly one revision: %d %s", history.Code, history.Body.String())
	}

	// All-discard is a terminal no-op and cannot be replayed with a different choice.
	secondConflict := doJSON(t, first, http.MethodPost, "/personal/drive/entries", ownerToken,
		`{"expectedRevision":2,"operationId":"`+uuid.NewString()+`","files":[{"name":"tail.txt","content":"ignored"}]}`)
	if secondConflict.Code != http.StatusConflict {
		t.Fatalf("expected second conflict: %d %s", secondConflict.Code, secondConflict.Body.String())
	}
	var secondEnvelope struct {
		Error struct {
			Details struct {
				OperationID string `json:"operationId"`
				Conflict    struct {
					Index    int                       `json:"index"`
					Existing struct{ ID, Path string } `json:"existing"`
				} `json:"conflict"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(secondConflict.Body.Bytes(), &secondEnvelope); err != nil {
		t.Fatal(err)
	}
	secondChoice := fmt.Sprintf(`{"choices":[{"index":0,"path":"tail.txt","existingId":%q,"action":"discard"}]}`, secondEnvelope.Error.Details.Conflict.Existing.ID)
	noop := doJSON(t, second, http.MethodPost, "/personal/drive/uploads/"+secondEnvelope.Error.Details.OperationID+"/resolve", ownerToken, secondChoice)
	if noop.Code != http.StatusCreated || !strings.Contains(noop.Body.String(), `"revision":2`) {
		t.Fatalf("discard should be a no-op at current revision: %d %s", noop.Code, noop.Body.String())
	}
	changedChoice := strings.Replace(secondChoice, `"action":"discard"`, `"action":"replace"`, 1)
	changed := doJSON(t, first, http.MethodPost, "/personal/drive/uploads/"+secondEnvelope.Error.Details.OperationID+"/resolve", ownerToken, changedChoice)
	if changed.Code != http.StatusConflict {
		t.Fatalf("terminal discard decision was changed: %d %s", changed.Code, changed.Body.String())
	}
	history = doJSON(t, first, http.MethodGet, "/personal/drive/history", ownerToken, "")
	if history.Code != http.StatusOK || !strings.Contains(history.Body.String(), `"total":2`) {
		t.Fatalf("discard appended a history revision: %d %s", history.Code, history.Body.String())
	}
	var audited struct {
		Data struct {
			Items []struct {
				Revision int64 `json:"revision"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(history.Body.Bytes(), &audited); err != nil || len(audited.Data.Items) != 2 || audited.Data.Items[0].Revision != 2 || audited.Data.Items[1].Revision != 1 {
		t.Fatalf("history should contain distinct revisions 2 and 1: %+v err=%v body=%s", audited, err, history.Body.String())
	}
	if ownerID == uuid.Nil {
		t.Fatal("registered owner has nil ID")
	}
}
