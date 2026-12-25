package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"hsoj/internal/platform/config"
	"hsoj/internal/social"
	teamModel "hsoj/internal/team"
)

func TestSQLSocialModules(t *testing.T) {
	dsn := os.Getenv("LIVE_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	s := New(config.Config{DatabaseURL: dsn, AccessTokenTTL: time.Minute, RefreshTokenTTL: time.Hour, JWTAccessSecret: "social-fixture-a", JWTRefreshSecret: "social-fixture-r"})
	closeFixture(t, s)
	owner, token := fixUser(t, s, uuid.NewString()+"@example.test")
	viewer, viewToken := fixUser(t, s, uuid.NewString()+"@example.test")
	third, thirdToken := fixUser(t, s, uuid.NewString()+"@example.test")
	req := func(method, path, credential string, body any, status int) json.RawMessage {
		t.Helper()
		raw := ""
		if body != nil {
			b, _ := json.Marshal(body)
			raw = string(b)
		}
		r := doJSON(t, s, method, path, credential, raw)
		if r.Code != status {
			t.Fatalf("%s %s: got %d wanted %d: %s", method, path, r.Code, status, r.Body.String())
		}
		var result struct{ Data json.RawMessage }
		if json.Unmarshal(r.Body.Bytes(), &result) != nil {
			t.Fatal("invalid JSON")
		}
		return result.Data
	}
	t.Run("chat presence is scoped and tracks distinct connections", func(t *testing.T) {
		ctx := t.Context()
		first, second := uuid.New(), uuid.New()
		check := func(selected uuid.UUID, expected ...uuid.UUID) {
			t.Helper()
			got, err := s.socialService.OnlinePeers(ctx, viewer, selected)
			if err != nil || !slices.Equal(got, expected) {
				t.Fatalf("online peers %v, want %v: %v", got, expected, err)
			}
		}
		for _, tab := range []uuid.UUID{first, second, first} {
			if err := s.socialService.RenewChatConnection(ctx, tab, owner); err != nil {
				t.Fatal(err)
			}
		}
		check(uuid.Nil)
		check(third)
		check(owner, owner)
		if err := s.socialService.CloseChatConnection(ctx, first); err != nil {
			t.Fatal(err)
		}
		check(owner, owner)
		if _, err := s.stateStore.DB.Exec("UPDATE community.chat_connections SET expires_at=now() WHERE id=$1", second); err != nil {
			t.Fatal(err)
		}
		check(owner)
		if err := s.socialService.CloseChatConnection(ctx, second); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("paste ownership publication history conflict and restore", func(t *testing.T) {
		req("POST", "/pastes", token, social.PasteInput{Body: "\x00"}, 400)
		var p social.Paste
		json.Unmarshal(req("POST", "/pastes", token, social.PasteInput{Body: "# Private\noriginal", ExpectedVersion: 0}, 200), &p)
		path := "/pastes/" + p.ID.String()
		var history social.Page[social.Paste]
		json.Unmarshal(req("GET", path+"/history", token, nil, 200), &history)
		if history.Total != 1 || len(history.Items) != 1 || history.Items[0].Version != 1 {
			t.Fatal("new private paste must expose its initial history revision", history)
		}
		json.Unmarshal(req("PATCH", path, token, social.PasteInput{ExpectedVersion: 1, Body: "# Private\noriginal"}, 200), &p)
		if p.Version != 1 {
			t.Fatal("no-op save appended a revision", p)
		}
		json.Unmarshal(req("GET", path+"/history", token, nil, 200), &history)
		if history.Total != 1 || len(history.Items) != 1 || history.Items[0].Version != 1 {
			t.Fatal("no-op save changed initial paste history", history)
		}
		req("GET", path, viewToken, nil, 404)
		req("GET", path+"/history/1", viewToken, nil, 404)
		json.Unmarshal(req("PATCH", path, token, social.PasteInput{ExpectedVersion: 1, IsPublic: true}, 200), &p)
		if p.Version != 1 || !p.IsPublic {
			t.Fatal("ACL-only change must update current state without creating a body revision", p)
		}
		json.Unmarshal(req("GET", path+"/history", token, nil, 200), &history)
		if history.Total != 1 {
			t.Fatal("ACL-only change entered paste content history", history)
		}
		req("GET", path, viewToken, nil, 200)
		req("PATCH", path, viewToken, social.PasteInput{ExpectedVersion: 1, Body: "foreign"}, 403)
		var freshPublic social.Paste
		json.Unmarshal(req("POST", "/pastes", token, social.PasteInput{Body: "Public from creation", IsPublic: true, ExpectedVersion: 0}, 200), &freshPublic)
		req("GET", "/pastes/"+freshPublic.ID.String()+"/history", viewToken, nil, 404)
		req("GET", "/pastes/"+freshPublic.ID.String(), viewToken, nil, 200)
		json.Unmarshal(req("PATCH", path, token, social.PasteInput{ExpectedVersion: 1, Body: "# Shared", IsPublic: true}, 200), &p)
		req("GET", path, viewToken, nil, 200)
		req("GET", path+"/history/1", viewToken, nil, 404)
		req("GET", path+"/history/2", viewToken, nil, 404)
		req("PATCH", path, token, social.PasteInput{ExpectedVersion: 1, Body: "stale"}, 409)
		json.Unmarshal(req("PATCH", path, token, social.PasteInput{ExpectedVersion: 2, Body: "# Shared", IsPublic: true}, 200), &p)
		if p.Version != 2 {
			t.Fatal("unchanged content wrote history")
		}
		json.Unmarshal(req("PATCH", path, token, social.PasteInput{ExpectedVersion: 2, Body: "private again", IsPublic: true}, 200), &p)
		req("GET", path+"/history/2", viewToken, nil, 404)
		json.Unmarshal(req("PATCH", path, token, social.PasteInput{ExpectedVersion: 3, RestoreVersion: 1}, 200), &p)
		if p.Version != 4 || p.Body != "# Private\noriginal" || !p.IsPublic {
			t.Fatal("restore overwrote history or privacy", p)
		}
		json.Unmarshal(req("GET", path+"/history?pageSize=2&page=1", token, nil, 200), &history)
		if history.Total != 4 || len(history.Items) != 2 {
			t.Fatal("history not paged", history)
		}
		req("GET", "/pastes?scope=mine&q=Private&pageSize=1", token, nil, 200)
		_, err := s.stateStore.DB.Exec(`UPDATE content.pastes SET owner_id=$2 WHERE id=$1`, p.ID, viewer)
		if err == nil {
			t.Fatal("database allowed author change")
		}
		_, err = s.stateStore.DB.Exec(`DELETE FROM content.paste_revisions WHERE paste_id=$1`, p.ID)
		if err == nil {
			t.Fatal("database allowed history deletion")
		}
	})
	t.Run("team decisions blacklisting and invitation revocation", func(t *testing.T) {
		team, err := s.teamService.CreateTeam(owner, teamModel.TeamInput{Name: "Application fixture", IsPublic: true, JoinType: teamModel.JoinInvite})
		if err != nil {
			t.Fatal(err)
		}
		base := "/teams/" + team.ID.String()
		apply := func() {
			req("POST", "/teams/join-by-uuid", viewToken, map[string]any{"uuid": team.ID, "message": "join please"}, 200)
		}
		requestID := func() uuid.UUID {
			var page social.Page[social.Request]
			json.Unmarshal(req("GET", base+"/join-requests", token, nil, 200), &page)
			if page.Total != 1 || len(page.Items) != 1 {
				t.Fatal("missing request", page)
			}
			return page.Items[0].ID
		}
		decide := func(id uuid.UUID, decision string, status int) {
			req("POST", base+"/join-requests/"+id.String()+"/decision", token, map[string]string{"decision": decision}, status)
		}
		apply()
		first := requestID()
		req("GET", base+"/join-requests", thirdToken, nil, 403)
		decide(first, "rejected", 200)
		apply()
		second := requestID()
		if first == second {
			t.Fatal("reapplication reused old request")
		}
		decide(first, "approved", 404)
		decide(second, "approved", 200)
		if !s.teamService.IsMember(team.ID, viewer) {
			t.Fatal("approval did not add membership")
		}
		req("GET", base+"/join-requests", viewToken, nil, 200)
		req("POST", "/teams/join-by-uuid", thirdToken, map[string]any{"uuid": team.ID}, 200)
		blocked := requestID()
		decide(blocked, "blocked", 200)
		req("POST", "/teams/join-by-uuid", thirdToken, map[string]any{"uuid": team.ID}, 403)
		var invitation social.Invitation
		expires := time.Now().UTC().Add(time.Hour)
		json.Unmarshal(req("POST", base+"/invitations", token, map[string]any{"enabled": true, "maxUses": 1, "expiresAt": expires}, 200), &invitation)
		link := "/teams/invitations/" + invitation.ID.String()
		req("GET", link, thirdToken, nil, 200)
		req("POST", link+"/accept", thirdToken, map[string]any{}, 403)
		if err = s.teamService.Unblacklist(owner, team.ID, third, "lift fixture ban"); err != nil {
			t.Fatal(err)
		}
		req("POST", link+"/accept", thirdToken, map[string]any{}, 200)
		req("POST", link+"/accept", thirdToken, map[string]any{}, 200)
		var persisted social.Invitation
		json.Unmarshal(req("GET", link, token, nil, 200), &persisted)
		if persisted.Uses != 1 {
			t.Fatal("accept retry consumed invitation twice")
		}
		req("PATCH", base+"/invitations/"+invitation.ID.String(), token, map[string]any{"expectedVersion": 1, "enabled": false, "maxUses": 1, "expiresAt": expires}, 200)
		req("POST", link+"/accept", viewToken, map[string]any{}, 403)
		req("PATCH", base+"/invitations/"+invitation.ID.String(), token, map[string]any{"expectedVersion": 1, "enabled": true, "maxUses": 2, "expiresAt": expires}, 409)
	})
	t.Run("chat offline history idempotency privacy and parallel order", func(t *testing.T) {
		req("POST", "/chat/messages", token, map[string]any{"recipientId": viewer, "clientId": uuid.New(), "body": "\x00"}, 400)
		req("POST", "/chat/messages", token, map[string]any{"recipientId": owner, "clientId": uuid.New(), "body": "self"}, 400)
		key := uuid.New()
		body := map[string]any{"recipientId": viewer, "clientId": key, "body": "**Offline Markdown**"}
		var sent social.Message
		json.Unmarshal(req("POST", "/chat/messages", token, body, 200), &sent)
		var retry social.Message
		json.Unmarshal(req("POST", "/chat/messages", token, body, 200), &retry)
		if sent.ID != retry.ID {
			t.Fatal("duplicate message on retry")
		}
		req("POST", "/chat/messages", token, map[string]any{"recipientId": viewer, "clientId": key, "body": "different"}, 409)
		path := "/chat/conversations/" + sent.ConversationID.String() + "/messages"
		req("GET", path, thirdToken, nil, 404)
		req("GET", path, "", nil, 401)
		req("GET", "/chat/conversations/with/"+owner.String(), viewToken, nil, 200)
		var wg sync.WaitGroup
		failures := make(chan error, 6)
		for n := range 6 {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				_, err := s.socialService.Send(t.Context(), owner, viewer, uuid.New(), fmt.Sprintf("parallel %d", n))
				failures <- err
			}(n)
		}
		wg.Wait()
		close(failures)
		for err := range failures {
			if err != nil {
				t.Fatal(err)
			}
		}
		var page struct {
			Items      []social.Message
			NextBefore int64
		}
		json.Unmarshal(req("GET", path+"?pageSize=2", viewToken, nil, 200), &page)
		if len(page.Items) != 2 || page.Items[0].Sequence != 7 || page.NextBefore != 6 {
			t.Fatal("message sequence/page", page)
		}
		req("GET", path+"?before=6&pageSize=2&q=parallel", viewToken, nil, 200)
		racedKey := uuid.New()
		results := make(chan error, 2)
		for _, recipient := range []uuid.UUID{viewer, third} {
			go func(recipient uuid.UUID) {
				_, err := s.socialService.Send(t.Context(), owner, recipient, racedKey, "one recipient per message key")
				results <- err
			}(recipient)
		}
		wins, conflicts := 0, 0
		for range 2 {
			err := <-results
			if err == nil {
				wins++
			} else if err == social.ErrConflict {
				conflicts++
			} else {
				t.Fatal(err)
			}
		}
		if wins != 1 || conflicts != 1 {
			t.Fatal("cross-conversation key race", wins, conflicts)
		}
		var search struct{ Items []social.Message }
		json.Unmarshal(req("GET", path+"?q=Offline", viewToken, nil, 200), &search)
		if len(search.Items) != 1 {
			t.Fatal("offline history unavailable")
		}
		if _, err := s.stateStore.DB.Exec(`DELETE FROM community.chat_messages WHERE id=$1`, sent.ID); err == nil {
			t.Fatal("message deletion was allowed")
		}
		liveChatTest(t, s, owner, viewer, token, viewToken, sent.ConversationID)
	})
}

func liveChatTest(t *testing.T, s *Server, owner, peer uuid.UUID, token, peerToken string, conversation uuid.UUID) {
	t.Helper()
	binary, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server required for live transport test")
	}
	root, err := os.MkdirTemp("", "hsoj-chat-redis-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	socket := filepath.Join(root, "redis.sock")
	command := exec.Command(binary, "--port", "0", "--unixsocket", socket, "--save", "", "--appendonly", "no")
	if err = command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = command.Process.Kill(); _ = command.Wait() }()
	for n := 0; n < 100; n++ {
		if _, err = os.Stat(socket); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	admin := redis.NewClient(&redis.Options{Network: "unix", Addr: socket})
	defer admin.Close()
	password := uuid.NewString()
	if err = admin.Do(t.Context(), "ACL", "SETUSER", "social-api", "reset", "on", ">"+password, "+ping", "+hello", "+client|setname", "+client|setinfo", "(&"+s.socialService.Prefix+"* +publish +subscribe +unsubscribe)").Err(); err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(&redis.Options{Network: "unix", Addr: socket, Username: "social-api", Password: password})
	if err = client.Publish(t.Context(), "outside:chat", "must remain denied").Err(); err == nil {
		t.Fatal("chat Redis account can publish outside its namespace")
	}
	defer client.Close()
	s.redis = client
	s.socialService.Redis = client
	server := httptest.NewServer(s.Router())
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	for _, invalid := range []string{"invalid", peer.String()} {
		req, _ := http.NewRequestWithContext(ctx, "GET", server.URL+"/chat/events?peerId="+invalid, nil)
		req.Header.Set("Authorization", "Bearer "+peerToken)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("invalid peer accepted: %d", res.StatusCode)
		}
	}
	ownerCtx, disconnect := context.WithCancel(ctx)
	defer disconnect()
	ownerReq, _ := http.NewRequestWithContext(ownerCtx, "GET", server.URL+"/chat/events", nil)
	ownerReq.Header.Set("Authorization", "Bearer "+token)
	ownerRes, err := http.DefaultClient.Do(ownerReq)
	if err != nil {
		t.Fatal(err)
	}
	defer ownerRes.Body.Close()
	if ownerRes.StatusCode != http.StatusOK {
		t.Fatal("owner SSE unavailable", ownerRes.StatusCode)
	}
	request, _ := http.NewRequestWithContext(ctx, "GET", server.URL+"/chat/events", nil)
	request.Header.Set("Authorization", "Bearer "+peerToken)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), `"sync":true`) {
			break
		}
	}
	if response.StatusCode != 200 {
		t.Fatal("SSE unavailable", response.StatusCode)
	}
	expectPresence := func(scanner *bufio.Scanner, want string) {
		t.Helper()
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), "onlinePeerIds") {
				if !strings.Contains(scanner.Text(), want) {
					t.Fatalf("unexpected presence %s, want %s", scanner.Text(), want)
				}
				return
			}
		}
		t.Fatal("no presence snapshot", scanner.Err())
	}
	expectPresence(scanner, owner.String())
	disconnect()
	expectPresence(scanner, `"onlinePeerIds":[]`)
	if _, err = s.socialService.Send(ctx, owner, peer, uuid.New(), "**live**"); err != nil {
		t.Fatal(err)
	}
	if err = s.socialService.Dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	found := false
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), conversation.String()) {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("missing scoped live notification", scanner.Err())
	}
	var pending int
	if err = s.stateStore.DB.QueryRow(`SELECT count(*) FROM community.chat_outbox WHERE published_at IS NULL`).Scan(&pending); err != nil || pending != 0 {
		t.Fatal("notification outbox did not drain", err, pending)
	}
	cancel()

	// Verify SQL SSE fallback when Redis user lacks &hsoj:chat:* channel permission.
	restrictedPassword := uuid.NewString()
	if err = admin.Do(t.Context(), "ACL", "SETUSER", "social-no-chat", "reset", "on", ">"+restrictedPassword, "+ping", "+hello", "+client|setname", "+client|setinfo").Err(); err != nil {
		t.Fatal(err)
	}
	restricted := redis.NewClient(&redis.Options{Network: "unix", Addr: socket, Username: "social-no-chat", Password: restrictedPassword})
	defer restricted.Close()
	s.redis = restricted
	s.socialService.Redis = restricted

	fallbackCtx, fallbackCancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer fallbackCancel()
	fallbackReq, _ := http.NewRequestWithContext(fallbackCtx, "GET", server.URL+"/chat/events", nil)
	fallbackReq.Header.Set("Authorization", "Bearer "+peerToken)
	fallbackRes, err := http.DefaultClient.Do(fallbackReq)
	if err != nil {
		t.Fatal(err)
	}
	defer fallbackRes.Body.Close()
	if fallbackRes.StatusCode != 200 {
		t.Fatalf("expected SQL fallback 200 on NOPERM, got %d", fallbackRes.StatusCode)
	}
	fallbackScan := bufio.NewScanner(fallbackRes.Body)
	for fallbackScan.Scan() {
		if strings.Contains(fallbackScan.Text(), `"sync":true`) {
			break
		}
	}
	expectPresence(fallbackScan, `"onlinePeerIds":[]`)
	if _, err = s.socialService.Send(fallbackCtx, owner, peer, uuid.New(), "**fallback live**"); err != nil {
		t.Fatal(err)
	}
	fallbackFound := false
	for fallbackScan.Scan() {
		if strings.Contains(fallbackScan.Text(), conversation.String()) {
			fallbackFound = true
			break
		}
	}
	if !fallbackFound {
		t.Fatal("missing SQL fallback live notification", fallbackScan.Err())
	}
}
