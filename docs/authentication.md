# Authentication

The installation supports two ways in. Both end at the same browser session
cookie and the same authorization model: signing in proves who you are, and
organization membership decides what you can reach.

## Local accounts

`POST /api/v1/bootstrap` creates the first account, which is the installation
administrator. Everyone else arrives through a 72-hour organization invitation.
Passwords are Argon2id hashed and must be at least 12 characters.

## Single sign-on (OIDC)

Configured through the environment, not the API. It decides who may
authenticate at all, so it is installation trust configuration rather than
tenant data an organization administrator could edit.

| Variable | Required | Meaning |
| --- | --- | --- |
| `OIDC_ISSUER` | yes | Provider issuer URL, e.g. `https://accounts.example.com` |
| `OIDC_CLIENT_ID` | yes | Registered client id |
| `OIDC_CLIENT_SECRET` | yes | Registered client secret |
| `OIDC_SCOPES` | no | Defaults to `openid email profile` |
| `OIDC_ALLOWED_DOMAINS` | no | Comma-separated email domain allowlist |
| `OIDC_LABEL` | no | Button text in the console |
| `OIDC_ALLOW_INSECURE_ISSUER` | no | Development only; see below |

Register this redirect URI with the provider:

```
<PUBLIC_URL>/api/v1/auth/oidc/callback
```

Leaving `OIDC_ISSUER` empty disables single sign-on and hides the console
button. Configuration that is present but unusable fails at startup rather than
at a user's first login.

### The flow

Authorization code with PKCE (`S256`). `GET /api/v1/auth/oidc/start` seals the
state, nonce, and PKCE verifier into a short-lived encrypted cookie and
redirects to the provider. The callback verifies the state, exchanges the code,
and validates the ID token before any account is touched.

There is no server-side login table: the attempt lives entirely in that cookie,
encrypted with the installation key, so it expires on its own and needs no
cleanup.

### ID token validation

The signature is checked before any claim is read. The algorithm comes from an
allowlist of asymmetric algorithms; `none` and every HMAC algorithm are
rejected, because accepting a symmetric algorithm would let anyone holding the
public JWKS material forge a token. The issuer must equal `OIDC_ISSUER`, the
audience must contain `OIDC_CLIENT_ID`, the token must be unexpired, and the
nonce must match the one this browser started with.

Signing keys come from the provider's JWKS and are cached. A token naming an
unknown key id triggers one rate-limited refetch, which is how key rotation is
picked up without a restart. Keys marked for encryption, and symmetric keys, are
never offered for signature verification.

### How an account is resolved

The identity is the `(issuer, subject)` pair, not the email: an address can be
renamed or reassigned at the provider, while the subject is stable.

1. A known `(issuer, subject)` signs into its existing account.
2. Otherwise, if a local account already has that email, the identity is linked
   to it — **only** when the provider asserts `email_verified`. Without that
   check, anyone who could set their own email at the provider could take over
   an existing account, including the installation administrator's.
3. Otherwise a new account is created with no password, so it is reachable only
   through the provider.

`OIDC_ALLOWED_DOMAINS` applies to steps 2 and 3. A second provider subject
cannot attach itself to an account that already federates through the same
issuer.

Signing in does not grant access to anything. A new federated user has no
organization until they are invited to one or create their own, exactly like a
local account. Federated accounts are never installation administrators.

### Development

`OIDC_ALLOW_INSECURE_ISSUER=true` permits a plaintext issuer outside loopback.
It exists for the end-to-end suite, whose mock provider is a container hostname
on an internal network. Never set it in a deployment: without TLS both the ID
token and the client secret are exposed.

## What is not implemented

SAML, SCIM provisioning, per-organization identity providers, group-to-role
mapping, and back-channel logout. Revoking access today means removing the
organization membership; the browser session then has nothing to reach, and it
expires with `SESSION_TTL`.
