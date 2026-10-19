package api

import (
	"hsoj/internal/platform/config"
	"testing"
)

// Isolated fixtures exercise pure validation; production requires SQL and MinIO.
func New(cfg config.Config) *Server {
	s, err := newServer(cfg)
	if err != nil {
		panic(err)
	}
	return s
}
func closeFixture(t *testing.T, s *Server) { t.Helper(); t.Cleanup(func() { s.translator.Close() }) }
