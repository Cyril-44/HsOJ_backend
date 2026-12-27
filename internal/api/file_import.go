package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"

	"github.com/google/uuid"
)

// External imports are authorized by a PostgreSQL-backed, versioned domain
// catalog. Each fetch takes one snapshot and applies it to all redirects.

const (
	importUserAgent            = "Mozilla/5.0 (compatible; HsOJ-importer/1.0)"
	importMaxBytes             = 200 << 20 // 200 MiB
	importMaxRedirects         = 4
	uploadTimeout              = 24 * time.Hour
	maxImportRetryAfterSeconds = 24 * 60 * 60
)

// parseImportRetryAfter accepts the two HTTP-defined forms and bounds the
// value exposed to clients so an untrusted header cannot create huge metadata.
func parseImportRetryAfter(value string, now time.Time) (int, bool) {
	value = strings.TrimSpace(value)
	if value != "" && isImportRetryAfterDigits(value) {
		seconds, err := strconv.ParseInt(value, 10, 64)
		if err != nil || seconds > maxImportRetryAfterSeconds {
			return maxImportRetryAfterSeconds, true
		}
		return int(seconds), true
	}
	date, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	delta := date.Sub(now)
	seconds := int64(0)
	if delta > 0 {
		seconds = int64((delta + time.Second - 1) / time.Second)
	}
	if seconds > maxImportRetryAfterSeconds {
		seconds = maxImportRetryAfterSeconds
	}
	return int(seconds), true
}

func isImportRetryAfterDigits(value string) bool {
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func hostAllowed(host string, allowedDomains []string) bool {
	normalized, err := normalizeImportDomain(host)
	if err != nil {
		return false
	}
	for _, allowed := range allowedDomains {
		allowed, err := normalizeImportDomain(allowed)
		if err == nil && (normalized == allowed || strings.HasSuffix(normalized, "."+allowed)) {
			return true
		}
	}
	return false
}

// resolveImportURL maps page-style links onto their direct-download form
// (pixeldrain /u/{id} viewer pages serve HTML; /api/file/{id} serves bytes).
func resolveImportURL(u *url.URL) *url.URL {
	host := strings.ToLower(u.Hostname())
	if host == "pixeldrain.com" || host == "www.pixeldrain.com" {
		if strings.HasPrefix(u.Path, "/u/") || strings.HasPrefix(u.Path, "/l/") {
			if id := path.Base(u.Path); id != "" && id != "/" && id != "." {
				clone := *u
				clone.Host = "pixeldrain.com"
				clone.Path = "/api/file/" + id
				clone.RawQuery = ""
				return &clone
			}
		}
	}
	return u
}

// importError is a parse-aware download failure: status/code/message go to
// the frontend verbatim through the standard error envelope.
type importError struct {
	status  int
	code    string
	message string
	details map[string]any
}

func (e *importError) Error() string { return e.message }

// importClientWith builds the fetcher.  The allowlist-enforcing redirect
// policy is part of the client itself — callers may only swap the underlying
// transport (tests), never the redirect rules.
func importClientWith(transport http.RoundTripper, allowedDomains []string) *http.Client {
	if transport == nil {
		transport = rejectImportTransport{}
	}
	return &http.Client{
		Timeout:   uploadTimeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			req.Header.Del("Referer")
			if len(via) >= importMaxRedirects {
				return fmt.Errorf("more than %d redirects", importMaxRedirects)
			}
			if req.URL.Scheme != "https" || req.URL.User != nil || (req.URL.Port() != "" && req.URL.Port() != "443") || !hostAllowed(req.URL.Hostname(), allowedDomains) {
				return &importError{400, "import_invalid_url",
					"provider redirect is not allowed",
					map[string]any{"field": "url", "reason": "redirect"}}
			}
			return nil
		},
	}
}

type rejectImportTransport struct{}

func (rejectImportTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("guarded import transport is unavailable")
}

type importRequestContextKey struct{}
type importContextTransport struct{ next http.RoundTripper }

func (t importContextTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := context.WithValue(req.Context(), importRequestContextKey{}, req.Context())
	return t.next.RoundTrip(req.Clone(ctx))
}

type importFetch struct {
	Content     string
	ContentType string
	Name        string
	Bytes       int64
}

type importStream struct {
	io.Reader
	io.Closer
	total       int64
	contentType string
	name        string
}

type tempImportFile struct {
	File  *os.File
	Bytes int64
}

func (f *tempImportFile) Close() error {
	if f == nil || f.File == nil {
		return nil
	}
	name := f.File.Name()
	err := f.File.Close()
	if rmErr := os.Remove(name); err == nil && rmErr != nil && !os.IsNotExist(rmErr) {
		err = rmErr
	}
	f.File = nil
	return err
}

// fetchImport downloads one allowlisted link, translating every failure
// mode (bad URL, network, provider status, size, HTML page) into an
// importError with a code the frontend can localize.
func (s *Server) fetchImport(ctx context.Context, rawURL, nameHint string) (*importFetch, error) {
	return s.fetchImportObserved(ctx, rawURL, nameHint, nil)
}

func (s *Server) openImportResponse(ctx context.Context, rawURL, nameHint string, observe func(bytes, total int64), maxBytes int64) (*importStream, error) {
	domains, err := s.currentImportDomains(ctx)
	if err != nil {
		return nil, &importError{503, "database_error", "unable to load import policy", nil}
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, &importError{400, "import_invalid_url", "url does not parse", map[string]any{"field": "url", "reason": "format"}}
	}
	if parsed.Scheme != "https" || parsed.User != nil || (parsed.Port() != "" && parsed.Port() != "443") || !hostAllowed(parsed.Hostname(), domains) {
		return nil, &importError{400, "import_invalid_url",
			"url must be an https link to an enabled download host",
			map[string]any{"field": "url", "reason": "host"}}
	}
	target := resolveImportURL(parsed)
	if target.Scheme != "https" || target.User != nil || (target.Port() != "" && target.Port() != "443") || !hostAllowed(target.Hostname(), domains) {
		return nil, &importError{400, "import_invalid_url", "rewritten download destination is not allowed", map[string]any{"field": "url", "reason": "host"}}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, &importError{400, "import_invalid_url", "url does not build", map[string]any{"field": "url", "reason": "format"}}
	}
	req.Header.Set("User-Agent", importUserAgent)
	transport := s.importTransport
	if transport == nil {
		transport, err = newImportTransport(s.cfg)
		if err != nil {
			return nil, &importError{502, "import_unreachable", "download transport is unavailable", map[string]any{"field": "url"}}
		}
	}
	resp, err := importClientWith(importContextTransport{next: transport}, domains).Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			var rerr *importError
			if errors.As(uerr.Err, &rerr) {
				return nil, rerr // redirect-block errors keep their precise message
			}
			if errors.Is(uerr.Err, context.DeadlineExceeded) || errors.Is(uerr.Err, context.Canceled) {
				return nil, &importError{502, "import_unreachable", "provider download timed out", map[string]any{"field": "url", "host": target.Hostname()}}
			}
			return nil, &importError{502, "import_unreachable", "provider unreachable", map[string]any{"field": "url"}}
		}
		return nil, &importError{502, "import_unreachable", "provider unreachable", map[string]any{"field": "url"}}
	}
	if resp.Request != nil && resp.Request.URL != nil {
		target = resp.Request.URL
	}
	host := target.Hostname()
	upstream := map[string]any{"field": "url", "host": host, "status": resp.StatusCode}
	switch {
	case resp.StatusCode == 404 || resp.StatusCode == 410:
		_ = resp.Body.Close()
		return nil, &importError{404, "import_not_found", "provider link expired or does not exist (HTTP " + fmt.Sprint(resp.StatusCode) + ")", upstream}
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		_ = resp.Body.Close()
		return nil, &importError{403, "import_forbidden", "provider refused the download (HTTP " + fmt.Sprint(resp.StatusCode) + ")", upstream}
	case resp.StatusCode == 429:
		if wait, ok := parseImportRetryAfter(resp.Header.Get("Retry-After"), time.Now()); ok {
			upstream["retryAfterSeconds"] = wait
		}
		_ = resp.Body.Close()
		return nil, &importError{429, "import_rate_limited", "provider rate-limited the download, retry later", upstream}
	case resp.StatusCode >= 500:
		_ = resp.Body.Close()
		return nil, &importError{502, "import_upstream_error", "provider failed (HTTP " + fmt.Sprint(resp.StatusCode) + ")", upstream}
	case resp.StatusCode != 200:
		_ = resp.Body.Close()
		return nil, &importError{502, "import_upstream_error", "unexpected provider response (HTTP " + fmt.Sprint(resp.StatusCode) + ")", upstream}
	}
	if resp.ContentLength > maxBytes {
		_ = resp.Body.Close()
		return nil, &importError{413, "import_too_large", "file exceeds the import limit", map[string]any{"field": "url", "limit": maxBytes, "size": resp.ContentLength}}
	}
	contentType := strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	name := importFileName(resp, target, nameHint)
	if contentType == "" || contentType == "application/octet-stream" {
		if guessed := mime.TypeByExtension(strings.ToLower(path.Ext(name))); guessed != "" {
			contentType = strings.Split(guessed, ";")[0]
		}
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if strings.ToLower(contentType) == "text/html" || strings.ToLower(contentType) == "application/xhtml+xml" {
		_ = resp.Body.Close()
		return nil, &importError{400, "import_html_page",
			"the link returned a web page, not a file — paste the provider's direct download link",
			map[string]any{"field": "url", "contentType": contentType}}
	}
	total := resp.ContentLength
	if total <= 0 {
		total = 0
	}
	if observe != nil {
		observe(0, total)
	}
	reader := io.Reader(io.LimitReader(resp.Body, maxBytes+1))
	if observe != nil {
		reader = &importProgressReader{reader: reader, total: total, observe: observe}
	}
	return &importStream{Reader: reader, Closer: resp.Body, total: total, contentType: contentType, name: name}, nil
}

func (s *Server) fetchImportObserved(ctx context.Context, rawURL, nameHint string, observe func(bytes, total int64)) (*importFetch, error) {
	return s.fetchImportLimited(ctx, rawURL, nameHint, observe, importMaxBytes)
}

func (s *Server) fetchImportLimited(ctx context.Context, rawURL, nameHint string, observe func(bytes, total int64), maxBytes int64) (*importFetch, error) {
	stream, err := s.openImportResponse(ctx, rawURL, nameHint, observe, maxBytes)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	content, err := io.ReadAll(stream)
	if err != nil {
		return nil, &importError{502, "import_unreachable", "download interrupted", map[string]any{"field": "url"}}
	}
	if int64(len(content)) > maxBytes {
		return nil, &importError{413, "import_too_large", "file exceeds the import limit", map[string]any{"field": "url", "limit": maxBytes}}
	}
	if observe != nil {
		observe(int64(len(content)), stream.total)
	}
	return &importFetch{Content: string(content), ContentType: stream.contentType, Name: stream.name, Bytes: int64(len(content))}, nil
}

type importProgressReader struct {
	reader  io.Reader
	total   int64
	observe func(int64, int64)
	read    int64
	last    time.Time
}

func (r *importProgressReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.read += int64(n)
	now := time.Now()
	if n > 0 && (r.last.IsZero() || now.Sub(r.last) >= 250*time.Millisecond) {
		r.observe(r.read, r.total)
		r.last = now
	}
	return n, err
}

func importFileName(resp *http.Response, target *url.URL, nameHint string) string {
	if nameHint = strings.TrimSpace(nameHint); nameHint != "" {
		return importSanitizeName(nameHint)
	}
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			// filename* arrives RFC 5987/2231-decoded from mime.ParseMediaType.
			if name := strings.TrimSpace(params["filename*"]); name != "" {
				return importSanitizeName(name)
			}
			if name := strings.TrimSpace(params["filename"]); name != "" {
				return importSanitizeName(name)
			}
		}
	}
	base := path.Base(target.Path)
	if base == "" || base == "." || base == "/" {
		return "imported"
	}
	// Provider paths arrive percent-encoded (spaces, CJK filenames);
	// decode for a human-readable node/filename.
	if decoded, err := url.PathUnescape(base); err == nil {
		base = decoded
	}
	return importSanitizeName(base)
}

func importSanitizeName(name string) string {
	name = strings.TrimSpace(strings.NewReplacer("/", "", "\\", "", "\x00", "").Replace(name))
	if len(name) > 200 {
		name = name[len(name)-200:]
	}
	if name == "" {
		name = "imported"
	}
	return name
}

// SanitizeRelPath normalizes a problem-file-space path: slash-separated,
// each segment cleaned like a filename (≤200 bytes), empty segments folded,
// "." and ".." rejected so the tree stays inside the problem's space.
func SanitizeRelPath(raw string) (string, error) {
	segments := strings.FieldsFunc(strings.ReplaceAll(raw, "\\", "/"), func(r rune) bool { return r == '/' })
	out := make([]string, 0, len(segments))
	for _, segment := range segments {
		segment = strings.TrimSpace(segment)
		if segment == "" || segment == "." {
			continue
		}
		if segment == ".." {
			return "", fmt.Errorf("path must not contain '..'")
		}
		cleaned := strings.NewReplacer("\x00", "").Replace(segment)
		if len(cleaned) > 200 {
			cleaned = cleaned[len(cleaned)-200:]
		}
		if cleaned == "" {
			continue
		}
		out = append(out, cleaned)
	}
	if len(out) == 0 {
		return "", fmt.Errorf("path is empty")
	}
	return strings.Join(out, "/"), nil
}

// importFile pulls a temp-host link server-side and stores it exactly like
// POST /files would have: same categories, permissions, captcha rules,
// registry record and MinIO bucket.  Auth/profile errors from the download
// are surfaced verbatim to the frontend (see docs/error-codes.md).
func isSupportedPersonalFileCategory(category storage.Category) bool {
	return category == storage.Assets || category == storage.TestData || category == storage.UserData
}

func (s *Server) putPersonalFile(ctx context.Context, category storage.Category, ownerID uuid.UUID, problemSlug, name, content, contentType string) (*storage.FileRecord, error) {
	if category == storage.UserData && strings.TrimSpace(name) != "" {
		return s.storageService.PutNamed(ctx, category, ownerID, "", strings.TrimSpace(name), content, contentType)
	}
	if category == storage.UserData {
		problemSlug = ""
	}
	return s.storageService.Put(ctx, category, ownerID, problemSlug, content, contentType)
}

func (s *Server) importFile(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	uploadID, progress := uploadProgressID(w, r)
	if r.URL.Query().Has("uploadId") && !progress {
		return
	}
	var input struct {
		Category    storage.Category `json:"category"`
		ProblemSlug string           `json:"problemSlug"`
		URL         string           `json:"url"`
		Name        string           `json:"name"`
		ContentType string           `json:"contentType"`
	}
	if decode(r, &input) != nil || strings.TrimSpace(input.URL) == "" || !isSupportedPersonalFileCategory(input.Category) {
		httpx.Fail(w, r, 400, "invalid_input", "category must be assets, testdata, or userdata; url is required", nil)
		return
	}
	if input.Category == storage.TestData && (input.ProblemSlug == "" || !s.problemService.Can(actor.ID, input.ProblemSlug, problem.PermissionEdit)) {
		s.writeStorageError(w, r, storage.ErrForbidden)
		return
	}
	fetched, err := s.fetchImportObserved(r.Context(), input.URL, input.Name, s.importDownloadObserver(r, actor.ID, uploadID, progress, 1, 1))
	if err != nil {
		var imp *importError
		if errors.As(err, &imp) {
			httpx.Fail(w, r, imp.status, imp.code, imp.message, imp.details)
			return
		}
		s.writeStorageError(w, r, err)
		return
	}
	contentType := input.ContentType
	if contentType == "" {
		contentType = fetched.ContentType
	}
	s.publishUploadPhase(r, actor.ID, uploadID, progress, "saving", 1, 1, fetched.Bytes, fetched.Bytes)
	name := strings.TrimSpace(input.Name)
	if name == "" {
		name = fetched.Name
	}
	record, err := s.putPersonalFile(r.Context(), input.Category, actor.ID, input.ProblemSlug, name, fetched.Content, contentType)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	s.publishUploadPhase(r, actor.ID, uploadID, progress, "committing", 1, 1, fetched.Bytes, fetched.Bytes)
	httpx.Write(w, r, http.StatusCreated, record)
}
