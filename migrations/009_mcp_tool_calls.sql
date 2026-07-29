-- Shared queue for stdio MCP tool calls.
--
-- The Control Plane authorizes a call and the runtime worker executes it, but
-- workers only poll and are not addressable, so the call has to be parked
-- somewhere both sides can reach. Holding it in memory bound the call to the
-- instance that accepted it; in PostgreSQL any instance can hand it over and
-- any instance can deliver the result.
--
-- request and response are secretbox ciphertext, not plaintext JSON: the
-- request carries the decrypted MCP credential and the Session's Agent token,
-- and putting either in the clear here would undo the Secret Store.
CREATE TABLE mcp_tool_calls (
    id uuid PRIMARY KEY,
    organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    session_id uuid NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    worker_id text NOT NULL,
    request bytea NOT NULL,
    state text NOT NULL CHECK (state IN ('pending', 'claimed', 'done', 'abandoned')),
    response bytea,
    error text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX mcp_tool_calls_pending_idx
    ON mcp_tool_calls (worker_id, created_at)
    WHERE state = 'pending';

ALTER TABLE mcp_tool_calls ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON mcp_tool_calls
    USING (
        organization_id =
            nullif(current_setting('app.current_org_id', true), '')::uuid
    );
