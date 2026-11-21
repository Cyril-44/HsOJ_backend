-- Apply as the database owner while the API is stopped. Contest configuration
-- history is an independent immutable stream; ACL and lifecycle data do not
-- belong in these snapshots.
CREATE TABLE IF NOT EXISTS contest.config_revisions (
    id uuid PRIMARY KEY,
    contest_id text NOT NULL REFERENCES contest.contests(id) ON DELETE CASCADE,
    revision_no integer NOT NULL CHECK (revision_no > 0),
    data jsonb NOT NULL CHECK (jsonb_typeof(data) = 'object'),
    actor_id uuid NOT NULL REFERENCES auth.users(id),
    reason text NOT NULL CHECK (length(btrim(reason)) BETWEEN 1 AND 2048),
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (contest_id, revision_no)
);

CREATE INDEX IF NOT EXISTS contest_config_revisions_page_idx
    ON contest.config_revisions (contest_id, revision_no DESC);

-- Existing converted contests receive a baseline before the new optimistic
-- configuration writes are enabled. New contests create revision 1 in API.
UPDATE contest.contests c
SET data = jsonb_set(c.data, '{configVersion}', '1'::jsonb, true)
WHERE NOT EXISTS (
    SELECT 1 FROM contest.config_revisions r WHERE r.contest_id = c.id
);

INSERT INTO contest.config_revisions
    (id, contest_id, revision_no, data, actor_id, reason, created_at)
SELECT gen_random_uuid(), c.id, 1,
       jsonb_build_object(
           'name', c.data->'name',
           'description', c.data->'description',
           'startsAt', c.data->'startsAt',
           'endsAt', c.data->'endsAt',
           'format', c.data->'format',
           'scoreBasis', c.data->'scoreBasis',
           'scoreboardVisibility', c.data->'scoreboardVisibility',
           'ownScoreVisible', c.data->'ownScoreVisible',
           'freezeMinutes', c.data->'freezeMinutes',
           'penaltyMinutes', c.data->'penaltyMinutes',
           'penaltyMode', c.data->'penaltyMode',
           'maxSubmissionsPerProblem', c.data->'maxSubmissionsPerProblem',
           'problems', c.data->'problems'
       ),
       (c.data->>'createdBy')::uuid, 'initial contest configuration', now()
FROM contest.contests c
WHERE NOT EXISTS (
    SELECT 1 FROM contest.config_revisions r WHERE r.contest_id = c.id
);

REVOKE UPDATE, DELETE, TRUNCATE ON contest.config_revisions FROM PUBLIC;
