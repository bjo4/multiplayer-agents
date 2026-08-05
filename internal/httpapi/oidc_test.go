package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/broker"
	"github.com/bjo4/multiplayer-agents/internal/config"
	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/bjo4/multiplayer-agents/internal/objectstore"
	"github.com/bjo4/multiplayer-agents/internal/oidc"
	"github.com/bjo4/multiplayer-agents/internal/store"
	"github.com/google/uuid"
)

func federatedServer(t *testing.T, allowedDomains []string) (*Server, *store.Memory) {
	t.Helper()
	memory := store.NewMemory()
	objects, err := objectstore.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("object store: %v", err)
	}
	server, err := New(memory, broker.NewMemory(), objects, config.Config{
		PublicURL: "https://console.example.test",
		OIDC: config.OIDC{
			Issuer:         "https://idp.example.test",
			ClientID:       "client-1",
			ClientSecret:   "secret",
			AllowedDomains: allowedDomains,
		},
	}, slog.New(slog.DiscardHandler), nil, nil)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	return server, memory
}

func idToken(email string, verified bool) oidc.IDToken {
	return oidc.IDToken{
		Issuer: "https://idp.example.test", Subject: "subject-1",
		Email: email, EmailVerified: verified, Name: "A Person",
	}
}

func resolve(t *testing.T, server *Server, token oidc.IDToken) (domain.User, error) {
	t.Helper()
	return server.federatedUser(httptest.NewRequest("GET", "/api/v1/auth/oidc/callback", nil), token)
}

func TestFederatedUserCreatesAnAccountOnFirstSignIn(t *testing.T) {
	server, memory := federatedServer(t, nil)

	user, err := resolve(t, server, idToken("person@example.test", true))
	if err != nil {
		t.Fatalf("federatedUser: %v", err)
	}
	if user.Email != "person@example.test" || user.Name != "A Person" {
		t.Fatalf("unexpected user: %+v", user)
	}
	// A federated account must not inherit installation-wide privileges.
	if user.InstallationAdmin {
		t.Error("a federated account was made an installation administrator")
	}
	// It must also be unreachable by password.
	if _, err := memory.Authenticate(context.Background(), user.Email, "any-password"); err == nil {
		t.Error("a federated account accepted a password login")
	}
}

func TestFederatedUserReturnsTheSameAccountOnRepeatSignIn(t *testing.T) {
	server, _ := federatedServer(t, nil)

	first, err := resolve(t, server, idToken("person@example.test", true))
	if err != nil {
		t.Fatalf("first sign-in: %v", err)
	}
	second, err := resolve(t, server, idToken("person@example.test", true))
	if err != nil {
		t.Fatalf("second sign-in: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("a repeat sign-in created a second account: %s then %s", first.ID, second.ID)
	}
}

// The subject is the identity. A provider that renames the address must still
// resolve to the same local account rather than creating a duplicate.
func TestFederatedUserFollowsTheSubjectWhenTheEmailChanges(t *testing.T) {
	server, _ := federatedServer(t, nil)

	original, err := resolve(t, server, idToken("person@example.test", true))
	if err != nil {
		t.Fatalf("first sign-in: %v", err)
	}
	renamed, err := resolve(t, server, idToken("new-address@example.test", true))
	if err != nil {
		t.Fatalf("renamed sign-in: %v", err)
	}
	if renamed.ID != original.ID {
		t.Fatal("a renamed address created a second account")
	}
}

func TestFederatedUserAdoptsAVerifiedExistingAccount(t *testing.T) {
	server, memory := federatedServer(t, nil)
	local := domain.User{
		ID: uuid.NewString(), Email: "person@example.test", Name: "Local",
		InstallationAdmin: true, CreatedAt: time.Now().UTC(),
	}
	if err := memory.Bootstrap(context.Background(), local, "unused-but-present"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	user, err := resolve(t, server, idToken("person@example.test", true))
	if err != nil {
		t.Fatalf("federatedUser: %v", err)
	}
	if user.ID != local.ID {
		t.Fatalf("the existing account was not adopted: %s vs %s", user.ID, local.ID)
	}
}

// Linking on an unverified address would let anyone who can set their email at
// the provider take over an existing local account.
func TestFederatedUserRefusesToAdoptOnAnUnverifiedEmail(t *testing.T) {
	server, memory := federatedServer(t, nil)
	local := domain.User{
		ID: uuid.NewString(), Email: "owner@example.test", Name: "Owner",
		InstallationAdmin: true, CreatedAt: time.Now().UTC(),
	}
	if err := memory.Bootstrap(context.Background(), local, "unused-but-present"); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	if _, err := resolve(t, server, idToken("owner@example.test", false)); err == nil {
		t.Fatal("an unverified address took over an existing account")
	}
}

// A brand-new account is fine unverified: nothing is being taken over.
func TestFederatedUserAllowsUnverifiedEmailForANewAccount(t *testing.T) {
	server, _ := federatedServer(t, nil)

	if _, err := resolve(t, server, idToken("newcomer@example.test", false)); err != nil {
		t.Fatalf("a new unverified account was refused: %v", err)
	}
}

func TestFederatedUserAppliesTheDomainAllowlist(t *testing.T) {
	server, _ := federatedServer(t, []string{"example.test"})

	if _, err := resolve(t, server, idToken("insider@example.test", true)); err != nil {
		t.Fatalf("an allowed domain was refused: %v", err)
	}
	if _, err := resolve(t, server, oidc.IDToken{
		Issuer: "https://idp.example.test", Subject: "subject-2",
		Email: "outsider@other.test", EmailVerified: true,
	}); err == nil {
		t.Fatal("a disallowed domain signed in")
	}
}

func TestFederatedUserRequiresAnEmail(t *testing.T) {
	server, _ := federatedServer(t, nil)

	if _, err := resolve(t, server, idToken("", true)); err == nil {
		t.Fatal("a token without an email created an account")
	}
}

// A second provider subject must not attach itself to an account that already
// federates through the same issuer.
func TestFederatedUserRefusesASecondSubjectForTheSameAccount(t *testing.T) {
	server, _ := federatedServer(t, nil)
	if _, err := resolve(t, server, idToken("person@example.test", true)); err != nil {
		t.Fatalf("first sign-in: %v", err)
	}

	_, err := resolve(t, server, oidc.IDToken{
		Issuer: "https://idp.example.test", Subject: "subject-impostor",
		Email: "person@example.test", EmailVerified: true,
	})
	if err == nil {
		t.Fatal("a second subject linked itself to an already federated account")
	}
}

func TestAuthConfigAdvertisesSingleSignOn(t *testing.T) {
	server, _ := federatedServer(t, nil)
	recorder := httptest.NewRecorder()
	server.authConfig(recorder, httptest.NewRequest("GET", "/api/v1/auth/config", nil))

	if body := recorder.Body.String(); !strings.Contains(body, `"oidcEnabled":true`) {
		t.Fatalf("auth config did not advertise SSO: %s", body)
	}
}

func TestAuthConfigReportsSingleSignOnDisabled(t *testing.T) {
	memory := store.NewMemory()
	objects, err := objectstore.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(memory, broker.NewMemory(), objects, config.Config{}, slog.New(slog.DiscardHandler), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if server.oidc != nil {
		t.Fatal("SSO was enabled without configuration")
	}

	recorder := httptest.NewRecorder()
	server.authConfig(recorder, httptest.NewRequest("GET", "/api/v1/auth/config", nil))
	if body := recorder.Body.String(); !strings.Contains(body, `"oidcEnabled":false`) {
		t.Fatalf("auth config = %s", body)
	}
}

// Misconfiguration must stop the process, not surface at a user's first login.
func TestNewRefusesUnusableSingleSignOnConfiguration(t *testing.T) {
	memory := store.NewMemory()
	objects, err := objectstore.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, err = New(memory, broker.NewMemory(), objects, config.Config{
		PublicURL: "https://console.example.test",
		OIDC: config.OIDC{
			Issuer:   "https://idp.example.test",
			ClientID: "client-1",
			// No client secret.
		},
	}, slog.New(slog.DiscardHandler), nil, nil)
	if err == nil {
		t.Fatal("an unusable SSO configuration started anyway")
	}
}

func sealState(t *testing.T, server *Server, state loginState) string {
	t.Helper()
	payload, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	sealed, err := server.secrets.Encrypt(payload, oidcStateCookie)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	return encodeCookieValue(sealed)
}

func stateRequest(value string) *http.Request {
	request := httptest.NewRequest("GET", "/api/v1/auth/oidc/callback", nil)
	request.AddCookie(&http.Cookie{Name: oidcStateCookie, Value: value})
	return request
}

func TestLoginStateSurvivesARoundTrip(t *testing.T) {
	server, _ := federatedServer(t, nil)
	sealed := sealState(t, server, loginState{
		State: "state-1", Nonce: "nonce-1", Verifier: "verifier-1",
		Expires: time.Now().Add(time.Minute).Unix(),
	})

	state, err := server.readLoginState(stateRequest(sealed))
	if err != nil {
		t.Fatalf("readLoginState: %v", err)
	}
	if state.State != "state-1" || state.Nonce != "nonce-1" || state.Verifier != "verifier-1" {
		t.Fatalf("unexpected state: %+v", state)
	}
}

// The cookie is authenticated, so an edited one must not decrypt at all.
func TestLoginStateRejectsATamperedCookie(t *testing.T) {
	server, _ := federatedServer(t, nil)
	sealed := sealState(t, server, loginState{
		State: "state-1", Nonce: "nonce-1", Verifier: "verifier-1",
		Expires: time.Now().Add(time.Minute).Unix(),
	})

	for _, value := range []string{
		sealed[:len(sealed)-4] + "AAAA",
		sealed[:len(sealed)/2],
		"not-base64-!!",
		"",
	} {
		if _, err := server.readLoginState(stateRequest(value)); err == nil {
			t.Errorf("a tampered cookie was accepted: %q", value)
		}
	}
}

func TestLoginStateRejectsExpiredAndIncompleteAttempts(t *testing.T) {
	server, _ := federatedServer(t, nil)

	expired := sealState(t, server, loginState{
		State: "s", Nonce: "n", Verifier: "v",
		Expires: time.Now().Add(-time.Minute).Unix(),
	})
	if _, err := server.readLoginState(stateRequest(expired)); err == nil {
		t.Error("an expired login attempt was accepted")
	}

	incomplete := sealState(t, server, loginState{
		State: "s", Expires: time.Now().Add(time.Minute).Unix(),
	})
	if _, err := server.readLoginState(stateRequest(incomplete)); err == nil {
		t.Error("a login attempt without a nonce or verifier was accepted")
	}
}

func TestLoginStateRequiresACookie(t *testing.T) {
	server, _ := federatedServer(t, nil)
	request := httptest.NewRequest("GET", "/api/v1/auth/oidc/callback", nil)
	if _, err := server.readLoginState(request); err == nil {
		t.Fatal("a callback without any state cookie was accepted")
	}
}
