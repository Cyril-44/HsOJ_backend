// Package api exposes the server-owned HTTP operation catalog parsed from the
// OpenAPI document. Route matching always uses chi's canonical route template.
package api

import (
	_ "embed"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

//go:embed openapi.yaml
var openAPISpec []byte

// CaptchaMetadata describes policy applied when the operation is enabled.
type CaptchaMetadata struct {
	Version        int    `json:"version" yaml:"version"`
	Action         string `json:"action" yaml:"action"`
	DefaultEnabled bool   `json:"defaultEnabled" yaml:"defaultEnabled"`
}

// Operation is one HTTP method and canonical route template in the API.
type Operation struct {
	OperationID     string           `json:"operationId" yaml:"operationId"`
	Method          string           `json:"method" yaml:"method"`
	Path            string           `json:"path" yaml:"path"`
	Family          string           `json:"family" yaml:"family"`
	Captcha         *CaptchaMetadata `json:"captcha" yaml:"captcha,omitempty"`
	LegacyCaptchaID string           `json:"-" yaml:"-"`
}

// systemRecaptchaExempt lists the only operations permanently excluded from
// configurable reCAPTCHA toggling: health probe, policy bootstrap, proof
// exchange itself (which always verifies V3 directly), and session refresh/logout.
var systemRecaptchaExempt = map[string]bool{
	operationKey(http.MethodGet, "/healthz"):                  true,
	operationKey(http.MethodGet, "/auth/recaptcha-policy"):    true,
	operationKey(http.MethodPost, "/auth/recaptcha/{action}"): true,
	operationKey(http.MethodPost, "/auth/refresh"):            true,
	operationKey(http.MethodPost, "/auth/logout"):             true,
}

// IsSystemRecaptchaExempt reports whether a route is permanently exempt from
// configurable reCAPTCHA toggling.
func IsSystemRecaptchaExempt(method, path string) bool {
	return systemRecaptchaExempt[operationKey(method, path)]
}

type document struct {
	Paths map[string]map[string]yaml.Node `yaml:"paths"`
}

type captchaDocument struct {
	Version        any    `yaml:"version"`
	Action         string `yaml:"action"`
	DefaultEnabled bool   `yaml:"defaultEnabled"`
	Availability   string `yaml:"availability"`
	LegacyID       string `yaml:"legacyOperation"`
}

type operationExtension struct {
	Captcha *captchaDocument `yaml:"captcha"`
}

type operationDocument struct {
	OperationID string              `yaml:"operationId"`
	Family      string              `yaml:"x-hsoj-family"`
	Captcha     *operationExtension `yaml:"x-hsoj-operation"`
}

var (
	catalogOnce  sync.Once
	catalog      []Operation
	catalogErr   error
	catalogByKey map[string]Operation
)

// Catalog returns a stable operation inventory sorted by method and path.
// The returned slice is a copy and can be safely modified by callers.
func Catalog() []Operation {
	loadCatalog()
	out := append([]Operation(nil), catalog...)
	for i := range out {
		if out[i].Captcha != nil {
			meta := *out[i].Captcha
			out[i].Captcha = &meta
		}
	}
	return out
}

// Match finds an operation by method and chi's canonical route template.
func Match(method, canonicalTemplate string) (Operation, bool) {
	loadCatalog()
	if catalogErr != nil {
		return Operation{}, false
	}
	op, ok := catalogByKey[operationKey(method, canonicalTemplate)]
	if ok && op.Captcha != nil {
		meta := *op.Captcha
		op.Captcha = &meta
	}
	return op, ok
}

// Validate checks that the embedded OpenAPI document produced a complete
// catalog. Startup calls this so malformed or incomplete contracts fail closed.
func Validate() error {
	loadCatalog()
	return catalogErr
}

func loadCatalog() {
	catalogOnce.Do(func() {
		var doc document
		if err := yaml.Unmarshal(openAPISpec, &doc); err != nil {
			catalogErr = fmt.Errorf("parse embedded OpenAPI: %w", err)
			return
		}
		catalogByKey = make(map[string]Operation)
		operationIDs := make(map[string]string)
		for path, pathItem := range doc.Paths {
			for method, node := range pathItem {
				method = strings.ToUpper(method)
				if !isHTTPMethod(method) {
					continue
				}
				var opDoc operationDocument
				if err := node.Decode(&opDoc); err != nil {
					catalogErr = fmt.Errorf("parse OpenAPI operation %s %s: %w", method, path, err)
					return
				}
				if opDoc.OperationID == "" || opDoc.Family == "" {
					catalogErr = fmt.Errorf("OpenAPI operation %s %s needs operationId and x-hsoj-family", method, path)
					return
				}
				captcha, legacyID, err := captchaMetadata(method, path, opDoc)
				if err != nil {
					catalogErr = fmt.Errorf("OpenAPI operation %s %s: %w", method, path, err)
					return
				}
				op := Operation{OperationID: opDoc.OperationID, Method: method, Path: path, Family: opDoc.Family, Captcha: captcha, LegacyCaptchaID: legacyID}
				key := operationKey(method, path)
				if prior, duplicate := operationIDs[op.OperationID]; duplicate {
					catalogErr = fmt.Errorf("duplicate operationId %q at %s and %s", op.OperationID, prior, key)
					return
				}
				operationIDs[op.OperationID] = key
				if _, duplicate := catalogByKey[key]; duplicate {
					catalogErr = fmt.Errorf("duplicate OpenAPI operation %s", key)
					return
				}
				catalogByKey[key] = op
				catalog = append(catalog, op)
			}
		}
		sort.Slice(catalog, func(i, j int) bool {
			if catalog[i].Method != catalog[j].Method {
				return catalog[i].Method < catalog[j].Method
			}
			return catalog[i].Path < catalog[j].Path
		})
	})
}

func captchaMetadata(method, path string, op operationDocument) (*CaptchaMetadata, string, error) {
	if IsSystemRecaptchaExempt(method, path) {
		if op.Captcha != nil && op.Captcha.Captcha != nil {
			return nil, "", fmt.Errorf("system-exempt operation must not declare captcha metadata")
		}
		return nil, "", nil
	}
	if op.Captcha == nil || op.Captcha.Captcha == nil {
		return &CaptchaMetadata{
			Version:        3,
			Action:         defaultCaptchaAction(method, op.Family),
			DefaultEnabled: false,
		}, "", nil
	}
	raw := op.Captcha.Captcha
	if raw.Availability == "conditional" {
		return nil, "", fmt.Errorf("conditional captcha availability is unsupported; enforce policy at the router layer")
	}
	version, err := parseVersion(raw.Version)
	if err != nil {
		return nil, "", err
	}
	if raw.Action == "" {
		return nil, "", fmt.Errorf("captcha action is required")
	}
	return &CaptchaMetadata{Version: version, Action: raw.Action, DefaultEnabled: raw.DefaultEnabled}, raw.LegacyID, nil
}

func defaultCaptchaAction(method, family string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return "read"
	}
	switch family {
	case "auth":
		return "auth"
	case "admin":
		return "admin"
	case "problems":
		return "problem_write"
	case "files", "personal":
		return "file_write"
	case "teams":
		return "team_write"
	case "submissions":
		return "submission"
	case "contests":
		return "contest_submission"
	case "blogs":
		return "content_publish"
	case "discussions":
		return "discussion_publish"
	default:
		return "write"
	}
}

func parseVersion(v any) (int, error) {
	switch value := v.(type) {
	case int:
		return value, nil
	case uint64:
		return int(value), nil
	case string:
		if strings.Contains(strings.ToLower(value), "v2") {
			return 2, nil
		}
		if strings.Contains(strings.ToLower(value), "v3") {
			return 3, nil
		}
	}
	return 0, fmt.Errorf("captcha version must be 2 or 3")
}

func operationKey(method, path string) string { return strings.ToUpper(method) + " " + path }

func isHTTPMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions, http.MethodHead, "TRACE", "CONNECT":
		return true
	default:
		return false
	}
}
