package api

import "net/http"

// Resource directories return one bounded server page, never a client-side catalog.
func resourcePage[T any](r *http.Request, items []T, defaultSize int) map[string]any {
	page, size := parsePageParams(r, defaultSize, 100)
	total := len(items)
	start := total
	if page-1 <= total/size {
		start = (page - 1) * size
	}
	end := start + min(size, total-start)
	return map[string]any{"items": items[start:end], "total": total, "page": page, "pageSize": size}
}
