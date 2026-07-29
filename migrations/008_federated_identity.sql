-- Federated sign-in. The (issuer, subject) pair is the identity, not the email:
-- an address can be renamed or reassigned at the provider, while the subject is
-- stable for the life of the account.
CREATE TABLE user_identities (
    issuer text NOT NULL,
    subject text NOT NULL,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_login_at timestamptz,
    PRIMARY KEY (issuer, subject)
);

-- One local account per provider, so a second subject cannot quietly attach
-- itself to an account that already federates.
CREATE UNIQUE INDEX user_identities_user_issuer_idx ON user_identities (user_id, issuer);

-- Federated users have no password. The column stays NOT NULL so nothing has to
-- handle NULL; an empty hash never verifies, which is exactly the intent.
COMMENT ON COLUMN users.password_hash IS
    'Argon2id hash, or empty for accounts that authenticate only through an identity provider.';
