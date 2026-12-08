package api

import (
	"context"
	"errors"
	"time"

	"hsoj/internal/contestarchive"
)

const contestBatchImportRetryLimit = 15 * time.Second

// fetchContestBatchImport retries one upstream 429 only when the provider
// supplies a short, usable Retry-After value. The caller's context bounds both
// the wait and the retried request.
func (s *Server) fetchContestBatchImport(ctx context.Context, rawURL, nameHint string, observe func(int64, int64)) (*importFetch, error) {
	fetched, err := s.fetchImportObservedWithLimit(ctx, rawURL, nameHint, observe, contestarchive.MaxZIPBytes)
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
	return s.fetchImportObservedWithLimit(ctx, rawURL, nameHint, observe, contestarchive.MaxZIPBytes)
}
