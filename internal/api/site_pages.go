package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"hsoj/internal/content"
	"hsoj/internal/platform/httpx"
)

func (s *Server) sitePage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	base := ""
	switch chi.URLParam(r, "page") {
	case "about":
		base = "about"
	case "terms-of-service":
		base = "terms-of-service"
	case "privacy-policy":
		base = "privacy-policy"
	case "disclaimer":
		base = "disclaimer"
	default:
		httpx.Fail(w, r, http.StatusNotFound, "not_found", "site page not found", nil)
		return
	}

	suffix := ""
	switch r.URL.Query().Get("locale") {
	case "zh-CN":
		suffix = "-cn"
	case "en-US":
		suffix = "-en"
	default:
		httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "locale must be zh-CN or en-US", nil)
		return
	}

	result, err := s.contentService.PublicSitePage(base + suffix)
	if err != nil {
		if err == content.ErrNotFound || err == content.ErrInvalidSitePage {
			httpx.Fail(w, r, http.StatusNotFound, "not_found", "site page not found", nil)
			return
		}
		httpx.Fail(w, r, http.StatusInternalServerError, "internal_error", "site page read failed", nil)
		return
	}
	httpx.Write(w, r, http.StatusOK, result)
}
