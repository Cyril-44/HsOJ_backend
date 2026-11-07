package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"hsoj/internal/platform/httpx"
	"hsoj/internal/problem"
	"hsoj/internal/storage"
)

// External temp-host imports: the user uploads a file to a free host, hands
// the backend the link, and the server pulls the bytes and re-stores them
// through the normal registry path (same records, policies and MinIO bucket
// as a direct upload).  Only https links to the vetted hosts below are ever
// fetched — the allowlist is the SSRF boundary, and redirects must stay
// inside it.

// importHostAllowlist lists registrable domains; any subdomain is allowed.
// Extend here (plus docs + tests) when a provider grows a new CDN host.
var importHostAllowlist = []string{
	"0x0.st",
	"pixeldrain.com",
	"file.io",
	"s.ee",
	"tmpfile.link",
	"tempfilestorage.link", // tmpfile archive CDN (zip*.tempfilestorage.link)
	"tfdl.net",             // d1..d10.tfdl.net — tmpfile.link's per-filetype CDN
}

const (
	importUserAgent    = "Mozilla/5.0 (compatible; HsOJ-importer/1.0)"
	importMaxBytes     = 200 << 20 // 200 MiB
	importMaxRedirects = 4
	importTimeout      = 5 * time.Minute
)

func hostAllowed(host string) bool {
	host = strings.ToLower(host)
	for _, allowed := range importHostAllowlist {
		if host == allowed || strings.HasSuffix(host, "."+allowed) {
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
func importClientWith(transport http.RoundTripper) *http.Client {
	return &http.Client{
		Timeout:   importTimeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= importMaxRedirects {
				return fmt.Errorf("more than %d redirects", importMaxRedirects)
			}
			if req.URL.Scheme != "https" || req.URL.User != nil || (req.URL.Port() != "" && req.URL.Port() != "443") || !hostAllowed(req.URL.Hostname()) {
				return &importError{400, "import_invalid_url",
					fmt.Sprintf("provider redirects to host %q which is not on the import allowlist", req.URL.Hostname()),
					map[string]any{"field": "url", "host": req.URL.Hostname(), "reason": "redirect"}}
			}
			return nil
		},
	}
}

func (s *Server) importHTTPClient() *http.Client {
	return importClientWith(s.importTransport)
}

type importFetch struct {
	Content     string
	ContentType string
	Name        string
	Bytes       int64
}

// fetchImport downloads one allowlisted link, translating every failure
// mode (bad URL, network, provider status, size, HTML page) into an
// importError with a code the frontend can localize.
func (s *Server) fetchImport(ctx context.Context, rawURL, nameHint string) (*importFetch, error) {
	return s.fetchImportObserved(ctx, rawURL, nameHint, nil)
}

func (s *Server) fetchImportObserved(ctx context.Context, rawURL, nameHint string, observe func(bytes, total int64)) (*importFetch, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, &importError{400, "import_invalid_url", "url does not parse", map[string]any{"field": "url", "reason": "format"}}
	}
	if parsed.Scheme != "https" || parsed.User != nil || (parsed.Port() != "" && parsed.Port() != "443") || !hostAllowed(parsed.Hostname()) {
		return nil, &importError{400, "import_invalid_url",
			"url must be an https link to one of the supported temp-file hosts: " + strings.Join(importHostAllowlist, ", "),
			map[string]any{"field": "url", "reason": "host", "host": parsed.Hostname()}}
	}
	target := resolveImportURL(parsed)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, &importError{400, "import_invalid_url", "url does not build", map[string]any{"field": "url", "reason": "format"}}
	}
	req.Header.Set("User-Agent", importUserAgent)
	resp, err := s.importHTTPClient().Do(req)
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
			return nil, &importError{502, "import_unreachable", "provider unreachable: " + uerr.Err.Error(), map[string]any{"field": "url", "host": target.Hostname()}}
		}
		return nil, &importError{502, "import_unreachable", "provider unreachable: " + err.Error(), map[string]any{"field": "url"}}
	}
	defer resp.Body.Close()
	if resp.Request != nil && resp.Request.URL != nil {
		target = resp.Request.URL
	}
	host := target.Hostname()
	upstream := map[string]any{"field": "url", "host": host, "status": resp.StatusCode}
	switch {
	case resp.StatusCode == 404 || resp.StatusCode == 410:
		return nil, &importError{404, "import_not_found", "provider link expired or does not exist (HTTP " + fmt.Sprint(resp.StatusCode) + ")", upstream}
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return nil, &importError{403, "import_forbidden", "provider refused the download (HTTP " + fmt.Sprint(resp.StatusCode) + ")", upstream}
	case resp.StatusCode == 429:
		return nil, &importError{429, "import_rate_limited", "provider rate-limited the download, retry later", upstream}
	case resp.StatusCode >= 500:
		return nil, &importError{502, "import_upstream_error", "provider failed (HTTP " + fmt.Sprint(resp.StatusCode) + ")", upstream}
	case resp.StatusCode != 200:
		return nil, &importError{502, "import_upstream_error", "unexpected provider response (HTTP " + fmt.Sprint(resp.StatusCode) + ")", upstream}
	}
	if resp.ContentLength > importMaxBytes {
		return nil, &importError{413, "import_too_large", "file exceeds the import limit", map[string]any{"field": "url", "limit": importMaxBytes, "size": resp.ContentLength}}
	}
	total := resp.ContentLength
	if total <= 0 {
		total = 0
	}
	if observe != nil {
		observe(0, total)
	}
	reader := io.Reader(io.LimitReader(resp.Body, importMaxBytes+1))
	if observe != nil {
		reader = &importProgressReader{reader: reader, total: total, observe: observe}
	}
	content, err := io.ReadAll(reader)
	if err != nil {
		return nil, &importError{502, "import_unreachable", "download interrupted: " + err.Error(), map[string]any{"field": "url", "host": host}}
	}
	if int64(len(content)) > importMaxBytes {
		return nil, &importError{413, "import_too_large", "file exceeds the import limit", map[string]any{"field": "url", "limit": importMaxBytes}}
	}
	if observe != nil {
		observe(int64(len(content)), total)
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
		return nil, &importError{400, "import_html_page",
			"the link returned a web page, not a file — paste the provider's direct download link",
			map[string]any{"field": "url", "contentType": contentType}}
	}
	return &importFetch{Content: string(content), ContentType: contentType, Name: importFileName(resp, target, nameHint), Bytes: int64(len(content))}, nil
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
func (s *Server) importFile(w http.ResponseWriter, r *http.Request) {
	actor, _ := s.auth.ContextUser(r.Context())
	var input struct {
		Category    storage.Category `json:"category"`
		ProblemSlug string           `json:"problemSlug"`
		URL         string           `json:"url"`
		Name        string           `json:"name"`
		ContentType string           `json:"contentType"`
	}
	if decode(r, &input) != nil || strings.TrimSpace(input.URL) == "" ||
		(input.Category != storage.Assets && input.Category != storage.TestData) {
		httpx.Fail(w, r, 400, "invalid_input", "category must be assets or testdata; url is required", nil)
		return
	}
	if input.Category == storage.TestData && (input.ProblemSlug == "" || !s.problemService.Can(actor.ID, input.ProblemSlug, problem.PermissionEdit)) {
		s.writeStorageError(w, r, storage.ErrForbidden)
		return
	}
	if input.Category == storage.TestData {
		verified := false
		s.requireRecaptcha("file_write", true)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { verified = true })).ServeHTTP(w, r)
		if !verified {
			return
		}
	}
	fetched, err := s.fetchImport(r.Context(), input.URL, input.Name)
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
	record, err := s.storageService.Put(r.Context(), input.Category, actor.ID, input.ProblemSlug, fetched.Content, contentType)
	if err != nil {
		s.writeStorageError(w, r, err)
		return
	}
	httpx.Write(w, r, http.StatusCreated, record)
}
