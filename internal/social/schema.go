package social

import _ "embed"

// Schema is additive DDL for a database owner to apply during deployment.
// Runtime services never execute schema changes.
//
//go:embed schema.sql
var Schema string
