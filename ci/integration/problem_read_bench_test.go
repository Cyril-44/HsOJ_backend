package integration

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"hsoj/internal/api"
	"hsoj/internal/auth"
	"hsoj/internal/platform/config"
	"hsoj/internal/store"
)

// Run after TestSQLWorkspaceDirectoryScale in the same isolated database.
// This measures the HTTP boundary, authentication and page statistics as well
// as the underlying queries. It never connects to production storage.
func TestSQLProblemReadHTTPBudget(t *testing.T) {
	if os.Getenv("UNIFIED_MODEL_HTTP_BENCH") != "1" {
		t.Skip("optional same-host HTTP budget on an isolated scale fixture")
	}
	dsn := os.Getenv("UNIFIED_MODEL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Fatal("isolated fixture database is required")
	}
	database, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer database.DB.Close()
	var bank, slug, ownerEmail, readerEmail string
	err = database.DB.QueryRow(`SELECT p.bank_id,p.slug,u.email FROM problem.problems p JOIN auth.users u ON u.id=p.owner_id JOIN problem.banks b ON b.id=p.bank_id WHERE b.data->>'displayName'='Scale' ORDER BY p.created_at DESC,p.slug LIMIT 1`).Scan(&bank, &slug, &ownerEmail)
	if err != nil {
		t.Fatal("run the scale fixture first", err)
	}
	if err := database.DB.QueryRow(`SELECT email FROM auth.users WHERE display_name='Scale Reader' ORDER BY created_at DESC LIMIT 1`).Scan(&readerEmail); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := database.DB.QueryRow(`SELECT count(*) FROM problem.problems WHERE bank_id=$1`, bank).Scan(&count); err != nil || count != 6000 {
		t.Fatal("benchmark requires the isolated 6000-problem fixture", err)
	}
	objects := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("location") {
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer objects.Close()
	cfg := config.Config{DatabaseURL: dsn, MinIOEndpoint: strings.TrimPrefix(objects.URL, "http://"), MinIOAccessKey: "fixture", MinIOSecretKey: "fixture", MinIOBucket: "fixture", JWTAccessSecret: "scale-http-access", JWTRefreshSecret: "scale-http-refresh", AccessTokenTTL: time.Hour, RefreshTokenTTL: 30 * 24 * time.Hour}
	server, err := api.NewWithError(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	endpoint := httptest.NewServer(server.Router())
	defer endpoint.Close()
	accounts := auth.New(cfg.JWTAccessSecret, cfg.JWTRefreshSecret, cfg.AccessTokenTTL, cfg.RefreshTokenTTL)
	if err := accounts.UseDatabase(database.DB); err != nil {
		t.Fatal(err)
	}
	_, ownerToken, err := accounts.Login(ownerEmail, "password1234")
	if err != nil {
		t.Fatal("scale fixture login failed")
	}
	_, readerToken, err := accounts.Login(readerEmail, "password1234")
	if err != nil {
		t.Fatal("scale reader login failed")
	}
	for _, route := range []struct {
		name, path, token string
		budget            time.Duration
	}{
		{"problem types", "/problem-types", readerToken, 20 * time.Millisecond},
		{"first page", "/problems?scope=public&page=1&pageSize=50&bankId=" + bank, readerToken, 100 * time.Millisecond},
		{"editor snapshot", "/problems/" + slug + "/editor", ownerToken, 100 * time.Millisecond},
	} {
		t.Run(route.name, func(t *testing.T) {
			measurements := []time.Duration{}
			for sample := 0; sample < 32; sample++ {
				request, err := http.NewRequest(http.MethodGet, endpoint.URL+route.path, nil)
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Authorization", "Bearer "+route.token)
				start := time.Now()
				response, err := endpoint.Client().Do(request)
				if err != nil {
					t.Fatal(err)
				}
				_, readError := io.Copy(io.Discard, response.Body)
				response.Body.Close()
				elapsed := time.Since(start)
				if response.StatusCode != http.StatusOK || readError != nil {
					t.Fatal("benchmark request failed", response.StatusCode, readError)
				}
				if sample >= 2 {
					measurements = append(measurements, elapsed)
				}
			}
			sort.Slice(measurements, func(i, j int) bool { return measurements[i] < measurements[j] })
			t.Logf("30 authenticated HTTP requests P95=%s", measurements[28])
			if measurements[28] > route.budget {
				t.Fatalf("P95 exceeded %s", route.budget)
			}
		})
	}
}
