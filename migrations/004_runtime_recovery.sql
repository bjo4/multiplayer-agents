ALTER TABLE sessions
    ADD COLUMN runner_id text NOT NULL DEFAULT '',
    ADD COLUMN runtime_lease_expires_at timestamptz;

CREATE INDEX sessions_runtime_recovery_idx
    ON sessions (runner_id, runtime_lease_expires_at)
    WHERE state IN (
        'provisioning', 'running', 'pausing', 'paused',
        'waiting_approval', 'cancelling'
    );
