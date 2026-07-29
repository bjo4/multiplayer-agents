package httpapi

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bjo4/multiplayer-agents/internal/domain"
	"github.com/bjo4/multiplayer-agents/internal/oidc"
	"github.com/bjo4/multiplayer-agents/internal/store"
	"github.com/google/uuid"
)

const (
	oidcStateCookie = "agent_platform_oidc"
	oidcStateTTL    = 10 * time.Minute
)

// loginState is the per-attempt secret held by the browser between the redirect
// out and the callback. It is encrypted with the installation key rather than
// stored server-side: it is short-lived, single-use, and needs no cleanup job.
type loginState struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	Expires  int64  `json:"expires"`
}

// authConfig tells the console which sign-in methods to offer.
func (s *Server) authConfig(w http.ResponseWriter, _ *http.Request) {
	payload := map[string]any{"passwordLogin": true, "oidcEnabled": false}
	if s.oidc != nil {
		config := s.oidc.Config()
		payload["oidcEnabled"] = true
		payload["oidcLabel"] = config.Label
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) oidcStart(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		writeError(w, http.StatusNotFound, "oidc_disabled", "Single sign-on is not configured.")
		return
	}
	state, err := oidc.RandomValue()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "oidc_failed", "Could not start the login.")
		return
	}
	nonce, err := oidc.RandomValue()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "oidc_failed", "Could not start the login.")
		return
	}
	verifier, err := oidc.RandomValue()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "oidc_failed", "Could not start the login.")
		return
	}
	payload, err := json.Marshal(loginState{
		State: state, Nonce: nonce, Verifier: verifier,
		Expires: time.Now().Add(oidcStateTTL).Unix(),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "oidc_failed", "Could not start the login.")
		return
	}
	sealed, err := s.secrets.Encrypt(payload, oidcStateCookie)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "oidc_failed", "Could not start the login.")
		return
	}
	redirect, err := s.oidc.AuthCodeURL(r.Context(), state, nonce, verifier)
	if err != nil {
		s.log.Warn("oidc discovery failed", "error", err)
		writeError(w, http.StatusBadGateway, "oidc_unavailable", "The identity provider is unavailable.")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     oidcStateCookie,
		Value:    encodeCookieValue(sealed),
		Path:     "/api/v1/auth/oidc",
		HttpOnly: true,
		Secure:   s.config.CookieSecure,
		// The callback is a cross-site top-level redirect, so Lax is the
		// strictest mode that still delivers the cookie.
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(oidcStateTTL / time.Second),
	})
	http.Redirect(w, r, redirect, http.StatusFound)
}

func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		writeError(w, http.StatusNotFound, "oidc_disabled", "Single sign-on is not configured.")
		return
	}
	// The state cookie is single-use whatever the outcome.
	defer s.clearLoginState(w)

	if message := r.URL.Query().Get("error"); message != "" {
		s.failLogin(w, r, "The identity provider rejected the sign-in.")
		return
	}
	state, err := s.readLoginState(r)
	if err != nil {
		s.failLogin(w, r, "This sign-in attempt expired. Try again.")
		return
	}
	if subtleCompare(r.URL.Query().Get("state"), state.State) != 1 {
		s.failLogin(w, r, "This sign-in attempt could not be verified.")
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		s.failLogin(w, r, "The identity provider returned no authorization code.")
		return
	}

	token, err := s.oidc.Exchange(r.Context(), code, state.Verifier, state.Nonce)
	if err != nil {
		s.log.Warn("oidc exchange failed", "error", err)
		s.failLogin(w, r, "The sign-in could not be completed.")
		return
	}
	user, err := s.federatedUser(r, token)
	if err != nil {
		s.log.Warn("oidc provisioning refused", "error", err, "subject", token.Subject)
		s.failLogin(w, r, err.Error())
		return
	}
	if !s.setSession(w, r, user) {
		return
	}
	http.Redirect(w, r, s.config.PublicURL+"/", http.StatusFound)
}

// federatedUser resolves the ID token to a local account.
//
// The identity is (issuer, subject). Email is only used to adopt a pre-existing
// local account, and only when the provider asserts the address is verified:
// an unverified address would otherwise let anyone who can set their email at
// the IdP take over a local account.
func (s *Server) federatedUser(r *http.Request, token oidc.IDToken) (domain.User, error) {
	existing, err := s.store.UserByFederatedIdentity(r.Context(), token.Issuer, token.Subject)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return domain.User{}, errors.New("The sign-in could not be completed.")
	}
	if token.Email == "" {
		return domain.User{}, errors.New("The identity provider returned no email address.")
	}
	if !s.oidc.Config().AllowsEmail(token.Email) {
		return domain.User{}, errors.New("This email domain is not allowed to sign in.")
	}

	local, err := s.store.UserByEmail(r.Context(), token.Email)
	switch {
	case err == nil:
		if !token.EmailVerified {
			return domain.User{}, errors.New("The identity provider has not verified this email address.")
		}
		if err := s.store.LinkFederatedIdentity(r.Context(), token.Issuer, token.Subject, local.ID); err != nil {
			return domain.User{}, errors.New("This account is already linked to a different provider identity.")
		}
		return local, nil
	case !errors.Is(err, store.ErrNotFound):
		return domain.User{}, errors.New("The sign-in could not be completed.")
	}

	name := token.Name
	if name == "" {
		name = token.Email
	}
	created := domain.User{
		ID: uuid.NewString(), Email: token.Email, Name: name,
		InstallationAdmin: false, CreatedAt: time.Now().UTC(),
	}
	err = s.store.CreateFederatedUser(r.Context(), created, token.Issuer, token.Subject)
	if errors.Is(err, store.ErrConflict) {
		// Another concurrent login created the account; adopt it.
		return s.federatedUser(r, token)
	}
	if err != nil {
		return domain.User{}, errors.New("The account could not be created.")
	}
	return created, nil
}

func (s *Server) readLoginState(r *http.Request) (loginState, error) {
	cookie, err := r.Cookie(oidcStateCookie)
	if err != nil {
		return loginState{}, errors.New("no login state")
	}
	sealed, err := decodeCookieValue(cookie.Value)
	if err != nil {
		return loginState{}, errors.New("malformed login state")
	}
	payload, err := s.secrets.Decrypt(sealed, oidcStateCookie)
	if err != nil {
		return loginState{}, errors.New("unreadable login state")
	}
	var state loginState
	if err := json.Unmarshal(payload, &state); err != nil {
		return loginState{}, errors.New("malformed login state")
	}
	if state.Expires < time.Now().Unix() {
		return loginState{}, errors.New("expired login state")
	}
	if state.State == "" || state.Nonce == "" || state.Verifier == "" {
		return loginState{}, errors.New("incomplete login state")
	}
	return state, nil
}

func (s *Server) clearLoginState(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: oidcStateCookie, Value: "", Path: "/api/v1/auth/oidc",
		HttpOnly: true, Secure: s.config.CookieSecure,
		SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
}

// failLogin returns the browser to the sign-in screen with a readable reason
// rather than rendering a raw API error.
func (s *Server) failLogin(w http.ResponseWriter, r *http.Request, message string) {
	target := s.config.PublicURL + "/?" + url.Values{"ssoError": {message}}.Encode()
	http.Redirect(w, r, target, http.StatusFound)
}

func encodeCookieValue(value []byte) string {
	return base64.RawURLEncoding.EncodeToString(value)
}

func decodeCookieValue(value string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimSpace(value))
}

// subtleCompare keeps the state check constant time.
func subtleCompare(a, b string) int {
	if len(a) != len(b) {
		return 0
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b))
}
