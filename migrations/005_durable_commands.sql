CREATE TABLE session_commands (
    id uuid PRIMARY KEY,
    organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    session_id uuid NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    type text NOT NULL,
    expected_version bigint NOT NULL DEFAULT 0,
    payload jsonb NOT NULL DEFAULT '{}'::jsonb,
    actor_type text NOT NULL,
    actor_id text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL,
    acknowledged_at timestamptz
);

CREATE INDEX session_commands_pending_idx
    ON session_commands (session_id, created_at)
    WHERE acknowledged_at IS NULL;

ALTER TABLE session_commands ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON session_commands
    USING (
        organization_id =
            nullif(current_setting('app.current_org_id', true), '')::uuid
    );
