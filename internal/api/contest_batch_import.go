package api

import (
	"context"
	"errors"
	"time"
)

const contestBatchImportRetryLimit = 15 * time.Second

// fetchContestBatchImport retries one upstream 429 only when the provider
// supplies a short, usable Retry-After value. The caller's context bounds both
// the wait and the retried request.
func (s *Server) fetchContestBatchImport(ctx context.Context, rawURL, nameHint string, remaining int64, observe func(int64, int64)) (*tempImportFile, error) {
	if remaining <= 0 {
		return nil, &importError{413, "import_too_large", "combined contest archives exceed the batch upload limit", nil}
	}
	fetch := func() (*tempImportFile, error) {
		stream, err := s.openImportResponse(ctx, rawURL, nameHint, observe, remaining)
		if err != nil {
			return nil, err
		}
		defer stream.Close()
		file, overflow, err := spoolContestBatchTempFile(stream, remaining)
		if err != nil {
			return nil, &importError{502, "import_unreachable", "could not stage download", map[string]any{"field": "url"}}
		}
		if overflow {
			return nil, &importError{413, "import_too_large", "combined contest archives exceed the batch upload limit", map[string]any{"field": "url", "limit": remaining}}
		}
		if observe != nil {
			observe(file.Bytes, stream.total)
		}
		return file, nil
	}
	fetched, err := fetch()
	if err == nil {
		return fetched, nil
	}

	var importErr *importError
	if !errors.As(err, &importErr) || importErr.code != "import_rate_limited" {
		return nil, err
	}
	seconds, ok := importErr.details["retryAfterSeconds"].(int)
	if !ok || time.Duration(seconds)*time.Second > contestBatchImportRetryLimit {
		return nil, err
	}
	if seconds > 0 {
		timer := time.NewTimer(time.Duration(seconds) * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return fetch()
}
