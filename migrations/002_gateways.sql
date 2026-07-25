CREATE TABLE secrets (
    id uuid PRIMARY KEY,
    organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    name text NOT NULL,
    description text NOT NULL DEFAULT '',
    ciphertext bytea NOT NULL,
    created_by uuid NOT NULL REFERENCES users(id),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    UNIQUE (organization_id, name)
);

CREATE TABLE model_providers (
    id uuid PRIMARY KEY,
    organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    name text NOT NULL,
    base_url text NOT NULL,
    secret_id uuid NOT NULL REFERENCES secrets(id),
    created_by uuid NOT NULL REFERENCES users(id),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    UNIQUE (organization_id, name)
);

CREATE TABLE mcp_servers (
    id uuid PRIMARY KEY,
    organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    name text NOT NULL,
    transport text NOT NULL CHECK (transport IN ('streamable-http', 'sse', 'stdio')),
    endpoint text NOT NULL DEFAULT '',
    command text[] NOT NULL DEFAULT '{}',
    environment jsonb NOT NULL DEFAULT '{}',
    created_by uuid NOT NULL REFERENCES users(id),
    created_at timestamptz NOT NULL,
    UNIQUE (organization_id, name)
);

CREATE TABLE skills (
    id uuid PRIMARY KEY,
    organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    name text NOT NULL,
    version text NOT NULL,
    description text NOT NULL DEFAULT '',
    content jsonb NOT NULL,
    digest text NOT NULL,
    created_by uuid NOT NULL REFERENCES users(id),
    created_at timestamptz NOT NULL,
    UNIQUE (organization_id, name, version)
);

CREATE TABLE model_usage (
    id bigserial PRIMARY KEY,
    organization_id uuid NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    session_id uuid NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    provider_id uuid NOT NULL REFERENCES model_providers(id),
    model text NOT NULL,
    input_tokens bigint NOT NULL DEFAULT 0,
    output_tokens bigint NOT NULL DEFAULT 0,
    latency_ms bigint NOT NULL,
    status_code integer NOT NULL,
    occurred_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX model_usage_org_time_idx ON model_usage(organization_id, occurred_at DESC);

ALTER TABLE secrets ENABLE ROW LEVEL SECURITY;
ALTER TABLE model_providers ENABLE ROW LEVEL SECURITY;
ALTER TABLE mcp_servers ENABLE ROW LEVEL SECURITY;
ALTER TABLE skills ENABLE ROW LEVEL SECURITY;
ALTER TABLE model_usage ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON secrets
    USING (organization_id = nullif(current_setting('app.current_org_id', true), '')::uuid);
CREATE POLICY tenant_isolation ON model_providers
    USING (organization_id = nullif(current_setting('app.current_org_id', true), '')::uuid);
CREATE POLICY tenant_isolation ON mcp_servers
    USING (organization_id = nullif(current_setting('app.current_org_id', true), '')::uuid);
CREATE POLICY tenant_isolation ON skills
    USING (organization_id = nullif(current_setting('app.current_org_id', true), '')::uuid);
CREATE POLICY tenant_isolation ON model_usage
    USING (organization_id = nullif(current_setting('app.current_org_id', true), '')::uuid);
