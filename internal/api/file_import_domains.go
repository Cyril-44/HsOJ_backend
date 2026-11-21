package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/publicsuffix"
	"hsoj/internal/platform/httpx"
)

type importDomainRevision struct {
	RevisionNo int       `json:"revisionNo"`
	Domains    []string  `json:"domains"`
	ChangedBy  uuid.UUID `json:"changedBy"`
	Reason     string    `json:"reason"`
	CreatedAt  time.Time `json:"createdAt"`
}

var importDomainLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)

var defaultImportDomains = []string{"0x0.st", "file.io", "pixeldrain.com", "s.ee", "tempfilestorage.link", "tfdl.net", "tmpfile.link"}

func ensureDefaultImportDomains(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return errors.New("database unavailable")
	}
	_, err := db.ExecContext(ctx, `INSERT INTO storage.file_import_domain_revisions(revision_no,domains,changed_by,reason) VALUES(1,ARRAY(SELECT jsonb_array_elements_text($1::jsonb)),$2,'initial configuration') ON CONFLICT(singleton) DO NOTHING`, importDomainsJSON(defaultImportDomains), uuid.Nil)
	return err
}

func normalizeImportDomain(raw string) (string, error) {
	domain := strings.TrimSpace(raw)
	if strings.HasSuffix(domain, ".") {
		domain = strings.TrimSuffix(domain, ".")
	}
	if domain == "" || len(domain) > 253 || strings.ContainsAny(domain, ":/@?#*[]\\%") || !isASCII(domain) {
		return "", fmt.Errorf("invalid hostname")
	}
	domain = strings.ToLower(domain)
	if net.ParseIP(domain) != nil {
		return "", fmt.Errorf("IP addresses are not allowed")
	}
	labels := strings.Split(domain, ".")
	for _, label := range labels {
		if len(label) < 1 || len(label) > 63 || !importDomainLabel.MatchString(label) {
			return "", fmt.Errorf("invalid DNS label")
		}
	}
	last := labels[len(labels)-1]
	if allDigits(last) {
		return "", fmt.Errorf("numeric top-level labels are not allowed")
	}
	if domain == "localhost" || strings.HasSuffix(domain, ".localhost") || strings.HasSuffix(domain, ".local") {
		return "", fmt.Errorf("local hostnames are not allowed")
	}
	if _, err := publicsuffix.EffectiveTLDPlusOne(domain); err != nil {
		return "", fmt.Errorf("registrable domain required")
	}
	return domain, nil
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func normalizeImportDomains(input []string) ([]string, error) {
	if len(input) > 128 {
		return nil, fmt.Errorf("at most 128 domains are allowed")
	}
	set := make(map[string]struct{}, len(input))
	for i, raw := range input {
		d, err := normalizeImportDomain(raw)
		if err != nil {
			return nil, fmt.Errorf("domains[%d]: %w", i, err)
		}
		set[d] = struct{}{}
	}
	result := make([]string, 0, len(set))
	for d := range set {
		result = append(result, d)
	}
	sort.Strings(result)
	return result, nil
}

func (s *Server) currentImportDomains(ctx context.Context) ([]string, error) {
	if s.importDomainSource != nil {
		return s.importDomainSource(ctx)
	}
	if s.stateStore == nil || s.stateStore.DB == nil {
		return nil, errors.New("database unavailable")
	}
	var encoded string
	err := s.stateStore.DB.QueryRowContext(ctx, `SELECT to_json(domains)::text FROM storage.file_import_domain_revisions LIMIT 1`).Scan(&encoded)
	if err != nil {
		return nil, err
	}
	var domains []string
	if err = json.Unmarshal([]byte(encoded), &domains); err != nil {
		return nil, err
	}
	if domains == nil {
		domains = []string{}
	}
	return domains, nil
}

func scanImportDomainRevision(row interface{ Scan(...any) error }) (importDomainRevision, error) {
	var rev importDomainRevision
	var encoded string
	err := row.Scan(&rev.RevisionNo, &encoded, &rev.ChangedBy, &rev.Reason, &rev.CreatedAt)
	if err == nil {
		err = json.Unmarshal([]byte(encoded), &rev.Domains)
	}
	if rev.Domains == nil {
		rev.Domains = []string{}
	}
	return rev, err
}

func (s *Server) latestImportDomainRevision(ctx context.Context) (importDomainRevision, error) {
	if s.stateStore == nil || s.stateStore.DB == nil {
		return importDomainRevision{}, errors.New("database unavailable")
	}
	return scanImportDomainRevision(s.stateStore.DB.QueryRowContext(ctx, `SELECT revision_no,to_json(domains)::text,changed_by,reason,created_at FROM storage.file_import_domain_revisions LIMIT 1`))
}

func (s *Server) fileImportDomainsPublic(w http.ResponseWriter, r *http.Request) {
	domains, err := s.currentImportDomains(r.Context())
	if err != nil {
		httpx.Fail(w, r, 503, "database_error", "cannot read file import domains", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.Write(w, r, 200, map[string]any{"domains": domains})
}

func (s *Server) adminFileImportDomains(w http.ResponseWriter, r *http.Request) {
	rev, err := s.latestImportDomainRevision(r.Context())
	if err != nil {
		httpx.Fail(w, r, 503, "database_error", "cannot read file import domains", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.Write(w, r, 200, rev)
}

func (s *Server) updateFileImportDomains(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Domains        *[]string `json:"domains"`
		BaseRevisionNo *int      `json:"baseRevisionNo"`
		Reason         string    `json:"reason"`
	}
	if decode(r, &input) != nil {
		httpx.Fail(w, r, 400, "invalid_input", "invalid domain list", nil)
		return
	}
	if input.BaseRevisionNo == nil || *input.BaseRevisionNo < 1 || strings.TrimSpace(input.Reason) == "" || input.Domains == nil {
		httpx.Fail(w, r, 400, "invalid_input", "domains, baseRevisionNo and reason are required", nil)
		return
	}
	domains, err := normalizeImportDomains(*input.Domains)
	if err != nil {
		httpx.Fail(w, r, 400, "invalid_input", err.Error(), nil)
		return
	}
	if s.stateStore == nil || s.stateStore.DB == nil {
		httpx.Fail(w, r, 503, "database_error", "cannot write file import domains", nil)
		return
	}
	actor, _ := s.auth.ContextUser(r.Context())
	tx, err := s.stateStore.DB.BeginTx(r.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		httpx.Fail(w, r, 503, "database_error", "cannot write file import domains", nil)
		return
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(r.Context(), `SELECT pg_advisory_xact_lock(hashtext('storage.file_import_domain_revisions'))`); err != nil {
		httpx.Fail(w, r, 503, "database_error", "cannot write file import domains", nil)
		return
	}
	current, err := scanImportDomainRevision(tx.QueryRowContext(r.Context(), `SELECT revision_no,to_json(domains)::text,changed_by,reason,created_at FROM storage.file_import_domain_revisions LIMIT 1 FOR UPDATE`))
	if err != nil {
		httpx.Fail(w, r, 503, "database_error", "cannot read file import domains", nil)
		return
	}
	if current.RevisionNo != *input.BaseRevisionNo {
		httpx.Fail(w, r, 409, "revision_conflict", "file import domains changed", nil)
		return
	}
	if equalStrings(current.Domains, domains) {
		_ = tx.Rollback()
		w.Header().Set("Cache-Control", "no-store")
		httpx.Write(w, r, 200, current)
		return
	}
	reason := strings.TrimSpace(input.Reason)
	revisionNo := current.RevisionNo + 1
	revision, err := scanImportDomainRevision(tx.QueryRowContext(r.Context(), `UPDATE storage.file_import_domain_revisions SET revision_no=$1,domains=ARRAY(SELECT jsonb_array_elements_text($2::jsonb)),changed_by=$3,reason=$4,created_at=now() RETURNING revision_no,to_json(domains)::text,changed_by,reason,created_at`, revisionNo, importDomainsJSON(domains), actor.ID, reason))
	if err != nil {
		httpx.Fail(w, r, 503, "database_error", "cannot write file import domains", nil)
		return
	}
	if err = tx.Commit(); err != nil {
		httpx.Fail(w, r, 503, "database_error", "cannot write file import domains", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	httpx.Write(w, r, 200, revision)
}

func importDomainsJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
