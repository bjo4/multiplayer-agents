package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// KeySet resolves a signing key by the key id and algorithm named in a JWT
// header.
type KeySet interface {
	Key(keyID, algorithm string) (any, error)
}

type jsonWebKey struct {
	KeyType   string `json:"kty"`
	KeyID     string `json:"kid"`
	Use       string `json:"use"`
	Algorithm string `json:"alg"`
	Curve     string `json:"crv"`
	N         string `json:"n"`
	E         string `json:"e"`
	X         string `json:"x"`
	Y         string `json:"y"`
}

type jsonWebKeySet struct {
	Keys []jsonWebKey `json:"keys"`
}

// StaticKeySet is a resolved set of public keys.
type StaticKeySet struct {
	keys map[string]any
	// order preserves the document order so an untagged token can still be
	// checked against a single-key provider.
	order []any
}

func (s StaticKeySet) Key(keyID, algorithm string) (any, error) {
	if keyID != "" {
		if key, ok := s.keys[keyID]; ok {
			return key, nil
		}
		return nil, fmt.Errorf("the provider has no signing key %q", keyID)
	}
	// No kid: only unambiguous when the provider publishes exactly one key.
	if len(s.order) == 1 {
		return s.order[0], nil
	}
	return nil, errors.New("the ID token names no key id and the provider publishes several")
}

func parseKeySet(document []byte) (StaticKeySet, error) {
	var parsed jsonWebKeySet
	if err := json.Unmarshal(document, &parsed); err != nil {
		return StaticKeySet{}, errors.New("the provider JWKS document is not valid JSON")
	}
	set := StaticKeySet{keys: map[string]any{}}
	for _, entry := range parsed.Keys {
		// Encryption keys must never be accepted as signature keys.
		if entry.Use != "" && entry.Use != "sig" {
			continue
		}
		if strings.HasPrefix(entry.Algorithm, "HS") {
			continue
		}
		key, err := entry.publicKey()
		if err != nil {
			continue
		}
		if entry.KeyID != "" {
			set.keys[entry.KeyID] = key
		}
		set.order = append(set.order, key)
	}
	if len(set.order) == 0 {
		return StaticKeySet{}, errors.New("the provider published no usable signing keys")
	}
	return set, nil
}

func (k jsonWebKey) publicKey() (any, error) {
	switch k.KeyType {
	case "RSA":
		modulus, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			return nil, err
		}
		exponent, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			return nil, err
		}
		value := new(big.Int).SetBytes(exponent)
		if !value.IsInt64() || value.Int64() <= 0 || value.Int64() > 1<<31 {
			return nil, errors.New("unusable RSA exponent")
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: int(value.Int64())}, nil
	case "EC":
		var curve elliptic.Curve
		switch k.Curve {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return nil, fmt.Errorf("unsupported curve %q", k.Curve)
		}
		x, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil {
			return nil, err
		}
		y, err := base64.RawURLEncoding.DecodeString(k.Y)
		if err != nil {
			return nil, err
		}
		return &ecdsa.PublicKey{
			Curve: curve,
			X:     new(big.Int).SetBytes(x),
			Y:     new(big.Int).SetBytes(y),
		}, nil
	default:
		return nil, fmt.Errorf("unsupported key type %q", k.KeyType)
	}
}

// RemoteKeySet caches a provider's JWKS and refetches when a token names a key
// it has not seen, which is how key rotation is picked up without a restart.
type RemoteKeySet struct {
	url    string
	client *http.Client
	ttl    time.Duration

	mu        sync.Mutex
	cached    StaticKeySet
	fetchedAt time.Time
	// minRefetch rate-limits refetching so unknown key ids cannot be used to
	// hammer the provider.
	minRefetch time.Duration
}

func NewRemoteKeySet(url string, client *http.Client) *RemoteKeySet {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &RemoteKeySet{url: url, client: client, ttl: time.Hour, minRefetch: time.Minute}
}

func (r *RemoteKeySet) Key(keyID, algorithm string) (any, error) {
	r.mu.Lock()
	cached, fetchedAt := r.cached, r.fetchedAt
	r.mu.Unlock()

	if cached.order != nil && time.Since(fetchedAt) < r.ttl {
		if key, err := cached.Key(keyID, algorithm); err == nil {
			return key, nil
		}
		if time.Since(fetchedAt) < r.minRefetch {
			return nil, fmt.Errorf("the provider has no signing key %q", keyID)
		}
	}
	refreshed, err := r.fetch(context.Background())
	if err != nil {
		return nil, err
	}
	return refreshed.Key(keyID, algorithm)
}

func (r *RemoteKeySet) fetch(ctx context.Context) (StaticKeySet, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, r.url, nil)
	if err != nil {
		return StaticKeySet{}, err
	}
	request.Header.Set("Accept", "application/json")
	response, err := r.client.Do(request)
	if err != nil {
		return StaticKeySet{}, errors.New("the provider JWKS endpoint is unreachable")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return StaticKeySet{}, fmt.Errorf("the provider JWKS endpoint returned status %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return StaticKeySet{}, errors.New("the provider JWKS document could not be read")
	}
	set, err := parseKeySet(body)
	if err != nil {
		return StaticKeySet{}, err
	}
	r.mu.Lock()
	r.cached, r.fetchedAt = set, time.Now()
	r.mu.Unlock()
	return set, nil
}
