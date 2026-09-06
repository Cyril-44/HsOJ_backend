-- Platform API contract extension.  The bootstrap is deliberately idempotent,
-- so this migration can safely bring an early development database to the
-- current contract.  Production migration runners may inline schema.sql.
\ir ../schema.sql
