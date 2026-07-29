package oidc

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"
)

var (
	testRSA   *rsa.PrivateKey
	testECDSA *ecdsa.PrivateKey
)

func init() {
	var err error
	if testRSA, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
		panic(err)
	}
	if testECDSA, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		panic(err)
	}
}

func encode(value any) string {
	data, _ := json.Marshal(value)
	return base64.RawURLEncoding.EncodeToString(data)
}

func signRS256(t *testing.T, header, claims map[string]any) string {
	t.Helper()
	signed := encode(header) + "." + encode(claims)
	digest := sha256.Sum256([]byte(signed))
	signature, err := rsa.SignPKCS1v15(rand.Reader, testRSA, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func signES256(t *testing.T, header, claims map[string]any) string {
	t.Helper()
	signed := encode(header) + "." + encode(claims)
	digest := sha256.Sum256([]byte(signed))
	r, s, err := ecdsa.Sign(rand.Reader, testECDSA, digest[:])
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	size := (testECDSA.Curve.Params().BitSize + 7) / 8
	signature := make([]byte, 2*size)
	r.FillBytes(signature[:size])
	s.FillBytes(signature[size:])
	return signed + "." + base64.RawURLEncoding.EncodeToString(signature)
}

type keys struct{ rsa, ec any }

func (k keys) Key(keyID, algorithm string) (any, error) {
	if strings.HasPrefix(algorithm, "ES") {
		return k.ec, nil
	}
	return k.rsa, nil
}

func testKeys() KeySet { return keys{rsa: &testRSA.PublicKey, ec: &testECDSA.PublicKey} }

func baseClaims() map[string]any {
	return map[string]any{
		"iss":            "https://idp.example.test",
		"sub":            "subject-1",
		"aud":            "client-1",
		"exp":            time.Now().Add(time.Hour).Unix(),
		"iat":            time.Now().Unix(),
		"nonce":          "nonce-1",
		"email":          "Person@Example.test",
		"email_verified": true,
		"name":           "A Person",
	}
}

func baseParams() VerifyParams {
	return VerifyParams{
		Issuer:   "https://idp.example.test",
		ClientID: "client-1",
		Nonce:    "nonce-1",
		Keys:     testKeys(),
		Now:      time.Now(),
	}
}

func TestVerifyIDTokenAcceptsAValidToken(t *testing.T) {
	token := signRS256(t, map[string]any{"alg": "RS256", "kid": "k1"}, baseClaims())

	verified, err := VerifyIDToken(token, baseParams())
	if err != nil {
		t.Fatalf("VerifyIDToken: %v", err)
	}
	if verified.Subject != "subject-1" {
		t.Errorf("subject = %q", verified.Subject)
	}
	if verified.Email != "person@example.test" {
		t.Errorf("email was not normalized: %q", verified.Email)
	}
	if !verified.EmailVerified || verified.Name != "A Person" {
		t.Errorf("unexpected claims: %+v", verified)
	}
}

func TestVerifyIDTokenAcceptsES256(t *testing.T) {
	token := signES256(t, map[string]any{"alg": "ES256"}, baseClaims())
	if _, err := VerifyIDToken(token, baseParams()); err != nil {
		t.Fatalf("VerifyIDToken: %v", err)
	}
}

// The alg header is attacker-controlled. Accepting "none" or an HMAC algorithm
// would let anyone who can read the public JWKS mint a valid-looking token.
func TestVerifyIDTokenRejectsUnsignedAndSymmetricAlgorithms(t *testing.T) {
	claims := baseClaims()

	unsigned := encode(map[string]any{"alg": "none"}) + "." + encode(claims) + "."
	if _, err := VerifyIDToken(unsigned, baseParams()); err == nil {
		t.Error("an unsigned token was accepted")
	}

	// HS256 forged with the RSA modulus, the classic key-confusion attack.
	signed := encode(map[string]any{"alg": "HS256"}) + "." + encode(claims)
	mac := hmac.New(sha256.New, testRSA.PublicKey.N.Bytes())
	mac.Write([]byte(signed))
	forged := signed + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if _, err := VerifyIDToken(forged, baseParams()); err == nil {
		t.Error("an HMAC token was accepted")
	}
}

func TestVerifyIDTokenRejectsATamperedPayload(t *testing.T) {
	token := signRS256(t, map[string]any{"alg": "RS256"}, baseClaims())
	parts := strings.Split(token, ".")

	elevated := baseClaims()
	elevated["sub"] = "someone-else"
	tampered := parts[0] + "." + encode(elevated) + "." + parts[2]

	if _, err := VerifyIDToken(tampered, baseParams()); err == nil {
		t.Fatal("a rewritten payload kept its original signature")
	}
}

func TestVerifyIDTokenRejectsWrongSigner(t *testing.T) {
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	params := baseParams()
	params.Keys = keys{rsa: &other.PublicKey}

	token := signRS256(t, map[string]any{"alg": "RS256"}, baseClaims())
	if _, err := VerifyIDToken(token, params); err == nil {
		t.Fatal("a token signed by another key was accepted")
	}
}

func TestVerifyIDTokenEnforcesClaims(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(map[string]any)
		params func(*VerifyParams)
	}{
		{"another issuer", func(c map[string]any) { c["iss"] = "https://evil.example.net" }, nil},
		{"missing issuer", func(c map[string]any) { delete(c, "iss") }, nil},
		{"missing subject", func(c map[string]any) { delete(c, "sub") }, nil},
		{"another audience", func(c map[string]any) { c["aud"] = "other-client" }, nil},
		{"missing audience", func(c map[string]any) { delete(c, "aud") }, nil},
		{"expired", func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() }, nil},
		{"missing expiry", func(c map[string]any) { delete(c, "exp") }, nil},
		{"issued far in the future", func(c map[string]any) { c["iat"] = time.Now().Add(time.Hour).Unix() }, nil},
		{"replayed nonce", func(c map[string]any) { c["nonce"] = "someone-elses-nonce" }, nil},
		{"missing nonce", func(c map[string]any) { delete(c, "nonce") }, nil},
		{"no nonce expected", nil, func(p *VerifyParams) { p.Nonce = "" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			claims := baseClaims()
			if test.mutate != nil {
				test.mutate(claims)
			}
			params := baseParams()
			if test.params != nil {
				test.params(&params)
			}
			token := signRS256(t, map[string]any{"alg": "RS256"}, claims)
			if _, err := VerifyIDToken(token, params); err == nil {
				t.Fatalf("%s was accepted", test.name)
			}
		})
	}
}

func TestVerifyIDTokenAcceptsAnAudienceArray(t *testing.T) {
	claims := baseClaims()
	claims["aud"] = []string{"another-client", "client-1"}

	token := signRS256(t, map[string]any{"alg": "RS256"}, claims)
	if _, err := VerifyIDToken(token, baseParams()); err != nil {
		t.Fatalf("an audience array was rejected: %v", err)
	}
}

// Some providers emit email_verified as a string.
func TestVerifyIDTokenReadsStringEmailVerified(t *testing.T) {
	claims := baseClaims()
	claims["email_verified"] = "true"
	token := signRS256(t, map[string]any{"alg": "RS256"}, claims)

	verified, err := VerifyIDToken(token, baseParams())
	if err != nil {
		t.Fatalf("VerifyIDToken: %v", err)
	}
	if !verified.EmailVerified {
		t.Fatal("a string email_verified was not honoured")
	}
}

func TestVerifyIDTokenDefaultsEmailVerifiedToFalse(t *testing.T) {
	claims := baseClaims()
	delete(claims, "email_verified")
	token := signRS256(t, map[string]any{"alg": "RS256"}, claims)

	verified, err := VerifyIDToken(token, baseParams())
	if err != nil {
		t.Fatalf("VerifyIDToken: %v", err)
	}
	if verified.EmailVerified {
		t.Fatal("a missing email_verified must not read as verified")
	}
}

func TestVerifyIDTokenRejectsMalformedTokens(t *testing.T) {
	for _, token := range []string{"", "a.b", "a.b.c.d", "!!.!!.!!"} {
		if _, err := VerifyIDToken(token, baseParams()); err == nil {
			t.Errorf("malformed token %q was accepted", token)
		}
	}
}

func TestVerifyIDTokenFallsBackToPreferredUsername(t *testing.T) {
	claims := baseClaims()
	delete(claims, "name")
	claims["preferred_username"] = "person"
	token := signRS256(t, map[string]any{"alg": "RS256"}, claims)

	verified, err := VerifyIDToken(token, baseParams())
	if err != nil {
		t.Fatalf("VerifyIDToken: %v", err)
	}
	if verified.Name != "person" {
		t.Fatalf("name = %q", verified.Name)
	}
}

func TestParseKeySetSkipsEncryptionAndSymmetricKeys(t *testing.T) {
	document := map[string]any{"keys": []any{
		map[string]any{"kty": "RSA", "kid": "enc", "use": "enc",
			"n": base64.RawURLEncoding.EncodeToString(testRSA.PublicKey.N.Bytes()), "e": "AQAB"},
		map[string]any{"kty": "oct", "kid": "sym", "alg": "HS256", "k": "c2VjcmV0"},
		map[string]any{"kty": "RSA", "kid": "sig", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(testRSA.PublicKey.N.Bytes()), "e": "AQAB"},
	}}
	body, _ := json.Marshal(document)

	set, err := parseKeySet(body)
	if err != nil {
		t.Fatalf("parseKeySet: %v", err)
	}
	if _, err := set.Key("enc", "RS256"); err == nil {
		t.Error("an encryption key was offered for signature verification")
	}
	if _, err := set.Key("sym", "RS256"); err == nil {
		t.Error("a symmetric key was offered for signature verification")
	}
	if _, err := set.Key("sig", "RS256"); err != nil {
		t.Errorf("the signing key was not usable: %v", err)
	}
}

func TestStaticKeySetRefusesAmbiguousLookup(t *testing.T) {
	modulus := base64.RawURLEncoding.EncodeToString(testRSA.PublicKey.N.Bytes())
	body, _ := json.Marshal(map[string]any{"keys": []any{
		map[string]any{"kty": "RSA", "kid": "a", "n": modulus, "e": "AQAB"},
		map[string]any{"kty": "RSA", "kid": "b", "n": modulus, "e": "AQAB"},
	}})
	set, err := parseKeySet(body)
	if err != nil {
		t.Fatalf("parseKeySet: %v", err)
	}
	// Without a kid the provider's several keys are ambiguous.
	if _, err := set.Key("", "RS256"); err == nil {
		t.Error("an untagged token matched a multi-key provider")
	}
	if _, err := set.Key("missing", "RS256"); err == nil {
		t.Error("an unknown kid resolved to a key")
	}
}

func TestParseKeySetRejectsAnUnusableExponent(t *testing.T) {
	huge := new(big.Int).Lsh(big.NewInt(1), 64)
	body, _ := json.Marshal(map[string]any{"keys": []any{map[string]any{
		"kty": "RSA", "kid": "a",
		"n": base64.RawURLEncoding.EncodeToString(testRSA.PublicKey.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(huge.Bytes()),
	}}})
	if _, err := parseKeySet(body); err == nil {
		t.Fatal("an unusable RSA exponent was accepted")
	}
}
