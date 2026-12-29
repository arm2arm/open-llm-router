package portal

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/arm2arm/open-llm-router/internal/adminaccess"
	"github.com/arm2arm/open-llm-router/internal/auth"
	"github.com/arm2arm/open-llm-router/internal/config"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/oauth2"
)

// MaxPendingLogins caps unfinished login attempts; each expires after ten minutes.
var MaxPendingLogins = 10000

const maxPendingPerSource = 256

var errTooManyLogins = errors.New("too many pending logins")
var errLoginSourceFull = errors.New("login source busy")

// RegisterMetrics exports only fixed outcomes, never addresses or user identifiers.
func (h *Handler) RegisterMetrics(reg prometheus.Registerer) {
	reg.MustRegister(h.loginAdmissions)
}

func (h *Handler) rejectLogin(w http.ResponseWriter, outcome, retry string, status int) {
	h.loginAdmissions.WithLabelValues(outcome).Inc()
	w.Header().Set("Retry-After", retry)
	if status == http.StatusTooManyRequests {
		fail(w, status, "rate_limit_error", "too many sign-in requests; try again shortly")
		return
	}
	fail(w, status, "overloaded_error", "too many logins in progress; try again shortly")
}

func safeReturnTo(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || !strings.HasPrefix(raw, "/portal/") || parsed.IsAbs() || parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/portal/") || strings.ContainsAny(parsed.Path, "\\\r\n\x00") {
		return "/portal/"
	}
	cleaned := path.Clean(parsed.Path)
	if cleaned != "/portal" && !strings.HasPrefix(cleaned, "/portal/") {
		return "/portal/"
	}
	if cleaned == "/portal" {
		cleaned = "/portal/"
	}
	parsed.Path, parsed.RawPath = cleaned, ""
	for _, prefix := range []string{"/portal/sign-in", "/portal/login", "/portal/logout", "/portal/callback"} {
		if parsed.Path == prefix || strings.HasPrefix(parsed.Path, prefix+"/") {
			return "/portal/"
		}
	}
	return parsed.String()
}

func loginDestination(path string, r *http.Request) string {
	if r.URL.Query().Get("next") == "" {
		return path
	}
	destination, _ := url.Parse(path)
	query := destination.Query()
	query.Set("next", safeReturnTo(r.URL.Query().Get("next")))
	destination.RawQuery = query.Encode()
	return destination.String()
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	if h.current().oidc == nil {
		http.Redirect(w, r, loginDestination("/portal/login/local", r), http.StatusSeeOther)
		return
	}
	sso := h.requireSSO(w)
	if sso == nil {
		return
	}
	h.startLogin(w, r, sso)
}

// Interactive sign-in always has a path back to local authentication when the
// provider becomes unavailable between displaying and choosing the SSO action.
func (h *Handler) browserLogin(w http.ResponseWriter, r *http.Request) {
	state := h.current()
	sso := state.provider.Load()
	if !h.safeCookies() || !state.available.Load() || sso == nil {
		http.Redirect(w, r, loginDestination("/portal/sign-in?sso=unavailable", r), http.StatusSeeOther)
		return
	}
	h.startLogin(w, r, sso)
}

func (h *Handler) startLogin(w http.ResponseWriter, r *http.Request, sso *ssoProvider) {
	base, err := url.Parse(h.cfg.Portal.BaseURL)
	if err != nil {
		unavailable(w)
		return
	}
	// The login cookie must be issued on the callback's host. A home page
	// opened through an alias (such as 127.0.0.1 instead of localhost) would
	// otherwise lose its browser binding when the provider redirects back.
	if !strings.EqualFold(r.Host, base.Host) {
		http.Redirect(w, r, loginDestination(h.cfg.Portal.BaseURL+"/portal/login", r), http.StatusSeeOther)
		return
	}
	ip, err := adminaccess.ClientIP(r, h.cfg.AdminAPI.TrustedProxyCIDRs)
	if err != nil {
		h.loginAdmissions.WithLabelValues("invalid_peer").Inc()
		fail(w, 400, "invalid_request_error", "invalid sign-in proxy configuration")
		return
	}
	// Share a bucket across IPv6 privacy addresses in the same subnet.
	source := ip.String()
	if ip.Is6() {
		prefix, _ := ip.Prefix(64)
		source = prefix.String()
	}
	release, ok := h.loginSources.acquire(source, 300, 2)
	if !ok {
		h.rejectLogin(w, "source_busy", "60", http.StatusTooManyRequests)
		return
	}
	defer release()
	select {
	case h.loginSlots <- struct{}{}:
		defer func() { <-h.loginSlots }()
	default:
		h.rejectLogin(w, "busy", "1", http.StatusServiceUnavailable)
		return
	}
	bucket := sha256.Sum256([]byte(source))
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	state, nonce, browser, verifier := randomToken(), randomToken(), randomToken(), oauth2.GenerateVerifier()
	idHash, stateHash := sha256.Sum256([]byte(browser)), sha256.Sum256([]byte(state))
	err = pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		// Serialize only the short reservation, across every replica. Callbacks
		// and local recovery never wait on this advisory lock.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(1330398547, hashtext('portal-login-start'))`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM portal_login_attempts WHERE expires<=statement_timestamp()`); err != nil {
			return err
		}
		if old, ok := cookieHash(r, loginCookie); ok {
			if _, err := tx.Exec(ctx, `DELETE FROM portal_login_attempts WHERE id_hash=$1 AND test_revision IS NULL`, old[:]); err != nil {
				return err
			}
		}
		var total, local int
		if err := tx.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE source_bucket=$1)
			FROM portal_login_attempts WHERE test_revision IS NULL`, bucket[:]).Scan(&total, &local); err != nil {
			return err
		}
		if local >= maxPendingPerSource {
			return errLoginSourceFull
		}
		if total >= MaxPendingLogins {
			return errTooManyLogins
		}
		_, err := tx.Exec(ctx, `INSERT INTO portal_login_attempts(id_hash,state_hash,nonce,verifier,expires,return_to,source_bucket)
			VALUES ($1,$2,$3,$4,clock_timestamp()+interval '10 minutes',$5,$6)`, idHash[:], stateHash[:], nonce, verifier, safeReturnTo(r.URL.Query().Get("next")), bucket[:])
		return err
	})
	switch {
	case errors.Is(err, errLoginSourceFull):
		h.rejectLogin(w, "source_full", "60", http.StatusTooManyRequests)
		return
	case errors.Is(err, errTooManyLogins):
		h.rejectLogin(w, "full", "60", http.StatusServiceUnavailable)
		return
	case errors.Is(err, context.DeadlineExceeded):
		h.rejectLogin(w, "busy", "1", http.StatusServiceUnavailable)
		return
	case err != nil:
		h.loginAdmissions.WithLabelValues("error").Inc()
		unavailable(w)
		return
	}
	h.loginAdmissions.WithLabelValues("accepted").Inc()
	h.cookie(w, loginCookie, browser, 10*time.Minute)
	http.Redirect(w, r, sso.oauth.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oidc.Nonce(nonce)), http.StatusSeeOther)
}

func (h *Handler) callback(w http.ResponseWriter, r *http.Request) {
	// A test sign-in uses its own cookie and settings revision; it works
	// even while the active SSO connection is unavailable.
	if h.testCallback(w, r) {
		return
	}
	sso := h.requireSSO(w)
	if sso == nil {
		return
	}
	idHash, ok := cookieHash(r, loginCookie)
	query := r.URL.Query()
	if !ok || len(query["state"]) != 1 || query.Get("state") == "" || len(query["code"]) != 1 || query.Get("code") == "" || query.Has("error") {
		fail(w, 400, "invalid_request_error", "invalid login callback")
		return
	}
	stateHash := sha256.Sum256([]byte(query.Get("state")))
	var nonce, verifier, returnTo string
	err := h.pool.QueryRow(r.Context(), `DELETE FROM portal_login_attempts WHERE id_hash=$1 AND state_hash=$2 AND expires>clock_timestamp() RETURNING nonce,verifier,return_to`, idHash[:], stateHash[:]).Scan(&nonce, &verifier, &returnTo)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, 400, "invalid_request_error", "invalid or expired login state")
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	h.cookie(w, loginCookie, "", -1)
	ctx := oidc.ClientContext(r.Context(), sso.idp.HTTP)
	token, err := sso.oauth.Exchange(ctx, query.Get("code"), oauth2.VerifierOption(verifier))
	if err != nil {
		var rejected *oauth2.RetrieveError
		if errors.As(err, &rejected) && rejected.Response.StatusCode >= 400 && rejected.Response.StatusCode < 500 {
			fail(w, 400, "invalid_request_error", "authorization code exchange failed")
		} else {
			unavailable(w)
		}
		return
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok {
		fail(w, 400, "invalid_request_error", "identity token is missing")
		return
	}
	id, err := sso.verifier.Verify(ctx, raw)
	// Claims are checked against the configuration of the provider that
	// verified the token, even if settings change during this request.
	settings := sso.cfg
	if err != nil || id.Subject == "" || id.Issuer != settings.Issuer || subtle.ConstantTimeCompare([]byte(id.Nonce), []byte(nonce)) != 1 {
		fail(w, 400, "invalid_request_error", "identity token validation failed")
		return
	}
	if id.AccessTokenHash != "" && id.VerifyAccessToken(token.AccessToken) != nil {
		fail(w, 400, "invalid_request_error", "identity token validation failed")
		return
	}
	var claims map[string]json.RawMessage
	if id.Claims(&claims) != nil {
		fail(w, 400, "invalid_request_error", "invalid identity claims")
		return
	}
	var username, email, party string
	var groups []string
	var emailVerified bool
	decode := func(name string, value any) bool {
		raw, ok := claims[name]
		return !ok || json.Unmarshal(raw, value) == nil
	}
	if !decode(settings.UsernameClaim, &username) || !decode("email", &email) || !decode("email_verified", &emailVerified) || !decode(settings.GroupsClaim, &groups) || !decode("azp", &party) || (party != "" && party != sso.oauth.ClientID) || (len(id.Audience) > 1 && party != sso.oauth.ClientID) {
		fail(w, 400, "invalid_request_error", "invalid identity claims")
		return
	}
	if !hasRequiredClaim(claims, settings.RequiredClaim) {
		fail(w, 403, "permission_error", "your account is not entitled to use this service")
		return
	}
	if username == "" {
		username = id.Subject
	}
	groups = auth.GroupNames(groups, settings.GroupNames)
	userID, err := (&auth.Admin{Pool: h.pool}).SyncIdentityProfile(r.Context(), id.Issuer, id.Subject, username, email, groups, emailVerified, auth.ReadProfileClaims(claims, settings.InstitutionClaim))
	if errors.Is(err, auth.ErrNotFound) {
		fail(w, 403, "permission_error", "user is disabled")
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	session, err := h.establish(r, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, 403, "permission_error", "user is disabled")
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	h.cookie(w, sessionCookie, session, sessionLifetime)
	http.Redirect(w, r, safeReturnTo(returnTo), http.StatusSeeOther)
}

// hasRequiredClaim reports whether the ID token carries the configured claim:
// a string equal to the value, or an array of strings containing it.
func hasRequiredClaim(claims map[string]json.RawMessage, rc *config.RequiredClaim) bool {
	if rc == nil {
		return true
	}
	raw, ok := claims[rc.Name]
	if !ok {
		return false
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one == rc.Value
	}
	var many []string
	return json.Unmarshal(raw, &many) == nil && slices.Contains(many, rc.Value)
}
