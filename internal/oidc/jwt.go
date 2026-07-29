package oidc

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// clockSkew tolerates small clock differences between this host and the IdP.
const clockSkew = 2 * time.Minute

// IDToken holds the claims this platform relies on. Everything else in the
// token is ignored on purpose: unread claims cannot influence a decision.
type IDToken struct {
	Issuer        string
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
	Nonce         string
	Audience      []string
	ExpiresAt     time.Time
}

type rawClaims struct {
	Issuer        string          `json:"iss"`
	Subject       string          `json:"sub"`
	Audience      json.RawMessage `json:"aud"`
	Expiry        int64           `json:"exp"`
	IssuedAt      int64           `json:"iat"`
	Nonce         string          `json:"nonce"`
	Email         string          `json:"email"`
	EmailVerified json.RawMessage `json:"email_verified"`
	Name          string          `json:"name"`
	PreferredName string          `json:"preferred_username"`
}

type jwtHeader struct {
	Algorithm string `json:"alg"`
	KeyID     string `json:"kid"`
	Type      string `json:"typ"`
}

// VerifyParams is everything an ID token is checked against. All fields are
// required; there is no permissive default.
type VerifyParams struct {
	Issuer   string
	ClientID string
	Nonce    string
	Keys     KeySet
	Now      time.Time
}

// signingAlgorithms is an allowlist. It deliberately excludes "none" and every
// HMAC algorithm: accepting a symmetric alg here would let anyone holding the
// public JWKS material forge a token.
var signingAlgorithms = map[string]crypto.Hash{
	"RS256": crypto.SHA256,
	"RS384": crypto.SHA384,
	"RS512": crypto.SHA512,
	"ES256": crypto.SHA256,
	"ES384": crypto.SHA384,
	"PS256": crypto.SHA256,
	"PS384": crypto.SHA384,
	"PS512": crypto.SHA512,
}

func decodeSegment(segment string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(segment)
}

// VerifyIDToken checks the signature first and only then reads the claims.
func VerifyIDToken(token string, params VerifyParams) (IDToken, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return IDToken{}, errors.New("the ID token is not a signed JWT")
	}
	headerBytes, err := decodeSegment(parts[0])
	if err != nil {
		return IDToken{}, errors.New("the ID token header is not valid base64url")
	}
	var header jwtHeader
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return IDToken{}, errors.New("the ID token header is not valid JSON")
	}
	hash, supported := signingAlgorithms[header.Algorithm]
	if !supported {
		return IDToken{}, fmt.Errorf("unsupported ID token algorithm %q", header.Algorithm)
	}
	signature, err := decodeSegment(parts[2])
	if err != nil {
		return IDToken{}, errors.New("the ID token signature is not valid base64url")
	}
	signed := parts[0] + "." + parts[1]

	key, err := params.Keys.Key(header.KeyID, header.Algorithm)
	if err != nil {
		return IDToken{}, err
	}
	if err := verifySignature(header.Algorithm, hash, key, []byte(signed), signature); err != nil {
		return IDToken{}, err
	}

	payload, err := decodeSegment(parts[1])
	if err != nil {
		return IDToken{}, errors.New("the ID token payload is not valid base64url")
	}
	var claims rawClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return IDToken{}, errors.New("the ID token payload is not valid JSON")
	}
	return validateClaims(claims, params)
}

func verifySignature(algorithm string, hash crypto.Hash, key any, signed, signature []byte) error {
	digest := digestFor(hash, signed)
	switch {
	case strings.HasPrefix(algorithm, "RS"):
		rsaKey, ok := key.(*rsa.PublicKey)
		if !ok {
			return errors.New("the signing key does not match the ID token algorithm")
		}
		if err := rsa.VerifyPKCS1v15(rsaKey, hash, digest, signature); err != nil {
			return errors.New("the ID token signature is invalid")
		}
	case strings.HasPrefix(algorithm, "PS"):
		rsaKey, ok := key.(*rsa.PublicKey)
		if !ok {
			return errors.New("the signing key does not match the ID token algorithm")
		}
		if err := rsa.VerifyPSS(rsaKey, hash, digest, signature, nil); err != nil {
			return errors.New("the ID token signature is invalid")
		}
	case strings.HasPrefix(algorithm, "ES"):
		ecKey, ok := key.(*ecdsa.PublicKey)
		if !ok {
			return errors.New("the signing key does not match the ID token algorithm")
		}
		// JWS encodes ECDSA as the fixed-width R||S pair, not as ASN.1.
		if len(signature)%2 != 0 {
			return errors.New("the ID token signature is invalid")
		}
		half := len(signature) / 2
		r := new(big.Int).SetBytes(signature[:half])
		s := new(big.Int).SetBytes(signature[half:])
		if !ecdsa.Verify(ecKey, digest, r, s) {
			return errors.New("the ID token signature is invalid")
		}
	default:
		return fmt.Errorf("unsupported ID token algorithm %q", algorithm)
	}
	return nil
}

func digestFor(hash crypto.Hash, signed []byte) []byte {
	switch hash {
	case crypto.SHA384:
		sum := sha512.Sum384(signed)
		return sum[:]
	case crypto.SHA512:
		sum := sha512.Sum512(signed)
		return sum[:]
	default:
		sum := sha256.Sum256(signed)
		return sum[:]
	}
}

func validateClaims(claims rawClaims, params VerifyParams) (IDToken, error) {
	now := params.Now
	if now.IsZero() {
		now = time.Now()
	}
	if claims.Issuer == "" || claims.Issuer != params.Issuer {
		return IDToken{}, fmt.Errorf("the ID token issuer %q is not the configured provider", claims.Issuer)
	}
	if claims.Subject == "" {
		return IDToken{}, errors.New("the ID token has no subject")
	}
	audience, err := decodeAudience(claims.Audience)
	if err != nil {
		return IDToken{}, err
	}
	if !contains(audience, params.ClientID) {
		return IDToken{}, errors.New("the ID token was not issued for this client")
	}
	if claims.Expiry == 0 {
		return IDToken{}, errors.New("the ID token has no expiry")
	}
	expiry := time.Unix(claims.Expiry, 0)
	if now.After(expiry.Add(clockSkew)) {
		return IDToken{}, errors.New("the ID token has expired")
	}
	if claims.IssuedAt != 0 && time.Unix(claims.IssuedAt, 0).After(now.Add(clockSkew)) {
		return IDToken{}, errors.New("the ID token was issued in the future")
	}
	// The nonce binds the token to the browser that started this login.
	if params.Nonce == "" || claims.Nonce != params.Nonce {
		return IDToken{}, errors.New("the ID token nonce does not match this login attempt")
	}

	name := claims.Name
	if name == "" {
		name = claims.PreferredName
	}
	return IDToken{
		Issuer:        claims.Issuer,
		Subject:       claims.Subject,
		Email:         strings.ToLower(strings.TrimSpace(claims.Email)),
		EmailVerified: decodeBool(claims.EmailVerified),
		Name:          strings.TrimSpace(name),
		Nonce:         claims.Nonce,
		Audience:      audience,
		ExpiresAt:     expiry,
	}, nil
}

// decodeAudience accepts both shapes OIDC permits for aud.
func decodeAudience(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return nil, errors.New("the ID token has no audience")
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return []string{single}, nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err != nil {
		return nil, errors.New("the ID token audience is malformed")
	}
	return many, nil
}

// decodeBool accepts the string form some providers emit for email_verified.
func decodeBool(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err == nil {
		return value
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return strings.EqualFold(text, "true")
	}
	return false
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
