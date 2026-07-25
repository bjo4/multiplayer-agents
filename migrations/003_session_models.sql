CREATE TABLE session_model_selections (
    session_id uuid NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    binding_name text NOT NULL,
    provider_id uuid NOT NULL REFERENCES model_providers(id),
    model text NOT NULL,
    updated_by uuid NOT NULL REFERENCES users(id),
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (session_id, binding_name)
);

CREATE INDEX session_model_selections_provider_idx
    ON session_model_selections(provider_id);

ALTER TABLE session_model_selections ENABLE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON session_model_selections
    USING (
        EXISTS (
            SELECT 1 FROM sessions
            WHERE sessions.id = session_model_selections.session_id
              AND sessions.organization_id =
                  nullif(current_setting('app.current_org_id', true), '')::uuid
        )
    );
