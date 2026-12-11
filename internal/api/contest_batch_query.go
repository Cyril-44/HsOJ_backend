package api

import (
	"net/http"
	"strconv"
	"strings"

	"hsoj/internal/judge"
	"hsoj/internal/platform/httpx"
)

func batchReadOptions(w http.ResponseWriter, r *http.Request, defaultView string) (judge.BatchReadOptions, bool) {
	q := r.URL.Query()
	opts := judge.BatchReadOptions{View: q.Get("view"), Sort: q.Get("sort"), Page: 1, Desc: q.Get("order") == "desc"}
	if opts.View == "" {
		opts.View = defaultView
	}
	if raw := q.Get("page"); raw != "" {
		page, err := strconv.Atoi(raw)
		if err != nil || page < 1 {
			httpx.Fail(w, r, 400, "invalid_input", "invalid batch page", nil)
			return opts, false
		}
		opts.Page = page
	}
	switch opts.View {
	case "logs":
		opts.PageSize = judge.DefaultBatchLogPageSize
		if q.Has("pageSize") {
			size, e := strconv.Atoi(q.Get("pageSize"))
			if e != nil || (size != 20 && size != 50 && size != 100 && size != 200) {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "pageSize must be 20, 50, 100 or 200", nil)
				return opts, false
			}
			opts.PageSize = size
		}
		if q.Has("snapshot") {
			n, e := strconv.ParseInt(q.Get("snapshot"), 10, 64)
			if e != nil || n < 0 {
				httpx.Fail(w, r, http.StatusBadRequest, "invalid_input", "invalid log snapshot", nil)
				return opts, false
			}
			opts.Snapshot = &n
		}
	case "standings", "summary":
	default:
		httpx.Fail(w, r, 400, "invalid_input", "invalid batch view", nil)
		return opts, false
	}
	sortOK := opts.Sort == "" || opts.Sort == "rank" || opts.Sort == "total" || opts.Sort == "contestant" || (strings.HasPrefix(opts.Sort, "problem:") && len(opts.Sort) > len("problem:") && len(opts.Sort) <= 128)
	if !sortOK || (q.Get("order") != "" && q.Get("order") != "asc" && q.Get("order") != "desc") {
		httpx.Fail(w, r, 400, "invalid_input", "invalid batch ordering", nil)
		return opts, false
	}
	return opts, true
}
