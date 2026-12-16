package portal

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/arm2arm/open-llm-router/internal/adminaccess"
	"github.com/arm2arm/open-llm-router/internal/audit"
	"github.com/arm2arm/open-llm-router/internal/reqid"
	"github.com/jackc/pgx/v5"
)

type agentContext struct{}
type agentIdentity struct {
	Key  adminaccess.Key
	User user
	IP   netip.Addr
}
type agentBucket struct {
	Start         time.Time
	Count, Active int
}
type agentLimiter struct {
	mu      sync.Mutex
	buckets map[string]*agentBucket
}

func (l *agentLimiter) acquire(id string, limit, concurrent int) (func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.buckets == nil {
		l.buckets = map[string]*agentBucket{}
	}
	for k, b := range l.buckets {
		if now.Sub(b.Start) > time.Minute && b.Active == 0 {
			delete(l.buckets, k)
		}
	}
	b := l.buckets[id]
	if b == nil {
		if len(l.buckets) >= 4096 {
			return nil, false
		}
		b = &agentBucket{Start: now}
		l.buckets[id] = b
	}
	if now.Sub(b.Start) >= time.Minute {
		b.Start = now
		b.Count = 0
	}
	if b.Count >= limit || b.Active >= concurrent {
		return nil, false
	}
	b.Count++
	b.Active++
	return func() { l.mu.Lock(); b.Active--; l.mu.Unlock() }, true
}
func positive(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}
func (h *Handler) agentIdentity(r *http.Request) (agentIdentity, error) {
	var identity agentIdentity
	if len(r.Header.Values("Authorization")) != 1 {
		return identity, adminaccess.ErrDenied
	}
	value := r.Header.Get("Authorization")
	if !strings.HasPrefix(value, "Bearer ") {
		return identity, adminaccess.ErrDenied
	}
	k, err := adminaccess.Lookup(r.Context(), h.pool, strings.TrimPrefix(value, "Bearer "))
	if err != nil {
		return identity, err
	}
	u := user{}
	err = h.pool.QueryRow(r.Context(), `SELECT id::text,username,email,groups,protected_admin FROM users WHERE id=$1 AND enabled`, k.OwnerID).Scan(&u.ID, &u.Username, &u.Email, &u.Groups, &u.ProtectedAdmin)
	if err != nil {
		return identity, err
	}
	if !h.access(u).Admin {
		actor := audit.Actor{Type: "admin_api_key", ID: u.ID, KeyID: k.ID, RequestID: reqid.FromContext(r.Context())}
		if err := adminaccess.RevokeOwner(r.Context(), h.pool, u.ID, "owner_no_longer_admin", actor); err != nil {
			return identity, err
		}
		return identity, adminaccess.ErrDenied
	}
	identity = agentIdentity{Key: k, User: u}
	ip, err := adminaccess.ClientIP(r, h.cfg.AdminAPI.TrustedProxyCIDRs)
	if err != nil {
		return identity, errAgentSource
	}
	identity = agentIdentity{Key: k, User: u, IP: ip}
	if !adminaccess.Contains(k.Networks, ip) {
		return identity, errAgentIP
	}
	global, err := adminaccess.GlobalNetworks(r.Context(), h.pool)
	if err != nil {
		return identity, err
	}
	if !adminaccess.AllowedGlobally(global, ip) {
		return identity, errAgentGlobalIP
	}
	transport := "rest"
	if strings.HasSuffix(r.URL.Path, "/mcp") {
		transport = "mcp"
	}
	identity.User.AgentActor = &audit.Actor{Type: "admin_api_key", ID: u.ID, KeyID: k.ID, SourceIP: ip.String(), Transport: transport, RequestID: reqid.FromContext(r.Context())}
	return identity, nil
}

var errAgentSource = errors.New("client IP cannot be resolved; check the trusted proxy chain")
var errAgentIP = errors.New("source IP is not allowed by this key")
var errAgentGlobalIP = errors.New("source IP is not allowed by the global IP allowlist for agent access")

func (h *Handler) agentAuth(next func(http.ResponseWriter, *http.Request, agentIdentity)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !h.cfg.AdminAPI.Enabled {
			fail(w, 404, "not_found_error", "agent administration is disabled")
			return
		}
		if values := r.Header.Values("Origin"); len(values) > 0 && (len(values) != 1 || values[0] != h.cfg.Portal.BaseURL) {
			fail(w, 403, "permission_error", "request origin is forbidden")
			return
		}
		ip, err := adminaccess.ClientIP(r, h.cfg.AdminAPI.TrustedProxyCIDRs)
		if err != nil {
			fail(w, 403, "client_ip_unavailable", errAgentSource.Error())
			return
		}
		// Only concurrent lookup work is shared with unknown credentials. Never
		// let anonymous traffic consume valid keys' minute-long admission budgets.
		select {
		case h.agentAuthSlots <- struct{}{}:
		default:
			w.Header().Set("Retry-After", "1")
			fail(w, 503, "api_error", "administration authentication busy")
			return
		}
		identity, err := h.agentIdentity(r)
		<-h.agentAuthSlots
		if err != nil {
			// Separate storage also prevents a flood of source addresses from
			// filling the authenticated limiter's bounded bucket map.
			for _, budget := range []struct {
				id    string
				limit int
			}{{"ip:" + ip.String(), 120}, {"global", 600}} {
				release, ok := h.agentFailures.acquire(budget.id, budget.limit, 8)
				if !ok {
					agentThrottle(w)
					return
				}
				release()
			}
			if errors.Is(err, errAgentIP) || errors.Is(err, errAgentGlobalIP) {
				// A valid credential denied by its source restriction cannot
				// multiply permanent history by rotating source addresses.
				release, ok := h.agentFailures.acquire("denied-key:"+identity.Key.ID, 5, 1)
				if !ok {
					agentThrottle(w)
					return
				}
				defer release()
				h.agentAudit(r, identity, "agent.access", audit.Refused, "")
				fail(w, 403, "ip_not_allowed", err.Error())
			} else if errors.Is(err, errAgentSource) {
				fail(w, 403, "client_ip_unavailable", err.Error())
			} else if errors.Is(err, adminaccess.ErrDenied) || errors.Is(err, pgx.ErrNoRows) {
				fail(w, 401, "authentication_error", "invalid administration credential")
			} else {
				fail(w, 503, "api_error", "administration authentication unavailable")
			}
			return
		}
		globalRelease, globalOK := h.agentLimits.acquire("global", 600, 8)
		if !globalOK {
			agentThrottle(w)
			return
		}
		defer globalRelease()
		releaseKey, ok := h.agentLimits.acquire("key:"+identity.Key.ID, positive(h.cfg.AdminAPI.RequestsPerMinute, 60), positive(h.cfg.AdminAPI.MaxConcurrent, 4))
		if !ok {
			agentThrottle(w)
			return
		}
		defer releaseKey()
		ctx := context.WithValue(r.Context(), agentContext{}, identity)
		ctx = audit.WithActor(ctx, *identity.User.AgentActor)
		_, err = h.pool.Exec(ctx, `UPDATE admin_api_keys SET last_used=clock_timestamp(),last_ip=$2 WHERE id=$1`, identity.Key.ID, audit.SourceNetwork(identity.IP.String()))
		if err != nil {
			unavailable(w)
			return
		}
		next(w, r.WithContext(ctx), identity)
	}
}
func agentThrottle(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	fail(w, 429, "rate_limit_error", "administration request limit reached")
}
func (h *Handler) agentAudit(r *http.Request, a agentIdentity, action, result, change string) {
	actor := audit.Actor{Type: "admin_api_key", ID: a.User.ID, KeyID: a.Key.ID, SourceIP: a.IP.String(), RequestID: reqid.FromContext(r.Context()), ChangeID: change}
	if a.User.AgentActor != nil {
		actor = *a.User.AgentActor
		actor.ChangeID = change
	}
	_ = audit.Record(r.Context(), h.pool, audit.Event{Actor: actor, Action: action, Result: result, TargetType: "admin_change", TargetID: change})
}
func (h *Handler) registerAgent() {
	h.mux.HandleFunc("/api/admin/v1", h.agentAuth(func(w http.ResponseWriter, _ *http.Request, _ agentIdentity) {
		fail(w, 404, "not_found_error", "administration route not found")
	}))
	h.mux.HandleFunc("GET /api/admin/v1/identity", h.agentAuth(h.agentMe))
	h.mux.HandleFunc("GET /api/admin/v1/operations", h.agentAuth(h.agentOperations))
	h.mux.HandleFunc("GET /api/admin/v1/openapi.json", h.agentAuth(h.agentOpenAPI))
	h.mux.HandleFunc("POST /api/admin/v1/read/{operation}", h.agentAuth(h.agentRead))
	h.mux.HandleFunc("POST /api/admin/v1/changes/preview", h.agentAuth(h.agentPreview))
	h.mux.HandleFunc("POST /api/admin/v1/changes/{id}/apply", h.agentAuth(h.agentApply))
	h.mux.HandleFunc("GET /api/admin/v1/changes/{id}", h.agentAuth(h.agentChange))
	h.mux.HandleFunc("POST /api/admin/v1/mcp", h.agentAuth(h.agentMCP))
	h.mux.HandleFunc("GET /api/admin/v1/mcp", h.agentAuth(func(w http.ResponseWriter, _ *http.Request, _ agentIdentity) {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}))
	h.mux.HandleFunc("/api/admin/v1/", h.agentAuth(func(w http.ResponseWriter, _ *http.Request, _ agentIdentity) {
		fail(w, 404, "not_found_error", "administration route not found")
	}))
	h.mux.HandleFunc("GET /portal/api/admin/agent-keys", h.admin(h.agentKeys))
	h.mux.HandleFunc("POST /portal/api/admin/agent-keys", h.admin(h.agentIssue))
	h.mux.HandleFunc("PUT /portal/api/admin/agent-keys/{id}", h.admin(h.agentNarrow))
	h.mux.HandleFunc("DELETE /portal/api/admin/agent-keys/{id}", h.admin(h.agentRevoke))
	h.mux.HandleFunc("PUT /portal/api/admin/agent-networks", h.admin(h.agentGlobalNetworks))
}
func (h *Handler) agentMe(w http.ResponseWriter, _ *http.Request, a agentIdentity) {
	respond(w, 200, map[string]any{"user_id": a.User.ID, "key_id": a.Key.ID, "permissions": a.Key.Permissions, "source_ip": a.IP.String(), "expires": a.Key.Expires, "allowed_networks": a.Key.Networks})
}
func (h *Handler) agentKeys(w http.ResponseWriter, r *http.Request, u user) {
	keys, err := adminaccess.List(r.Context(), h.pool, u.ID)
	if err != nil {
		unavailable(w)
		return
	}
	global, err := adminaccess.GlobalNetworks(r.Context(), h.pool)
	if err != nil {
		unavailable(w)
		return
	}
	for i := range keys {
		if !keys[i].Revoked {
			keys[i].OutsideGlobal = adminaccess.OutsideGlobal(keys[i].Networks, global)
		}
	}
	ip, ipErr := adminaccess.ClientIP(r, h.cfg.AdminAPI.TrustedProxyCIDRs)
	detected := ""
	if ipErr == nil {
		detected = ip.String()
	}
	respond(w, 200, map[string]any{"enabled": h.cfg.AdminAPI.Enabled, "keys": keys, "global_networks": global, "permissions": adminaccess.Permissions, "source_ip": detected, "peer_ip": clientAddress(r), "proxy_trusted": adminaccess.Contains(h.cfg.AdminAPI.TrustedProxyCIDRs, netip.MustParseAddr(positiveIP(clientAddress(r)))), "address_error": ipErr != nil, "base_url": h.cfg.Portal.BaseURL, "max_lifetime_days": positive(h.cfg.AdminAPI.MaxLifetimeDays, 90), "default_lifetime_days": positive(h.cfg.AdminAPI.DefaultLifetimeDays, 7)})
}
func positiveIP(ip string) string {
	if _, err := netip.ParseAddr(ip); err != nil {
		return "0.0.0.0"
	}
	return ip
}
func (h *Handler) agentIssue(w http.ResponseWriter, r *http.Request, u user) {
	if !h.cfg.AdminAPI.Enabled {
		fail(w, 403, "feature_disabled", "operator must enable admin_api.enabled")
		return
	}
	var body adminaccess.Create
	if !h.jsonBody(w, r, &body) {
		return
	}
	if adminaccess.Sensitive(body.Permissions) && !recentLocal(u) {
		fail(w, 403, "reauthentication_required", "These permissions require a local administrator sign-in within the last 15 minutes.")
		return
	}
	if time.Since(u.SessionCreated) > recentLocalSignIn {
		fail(w, 403, "reauthentication_required", "Your last sign-in was over 15 minutes ago. Sign in again to issue this key.")
		return
	}
	h.issueAgentKey(w, r, u, body, nil)
}
func (h *Handler) issueAgentKey(w http.ResponseWriter, r *http.Request, u user, body adminaccess.Create, parent *adminaccess.Key) {
	if body.Days == 0 {
		body.Days = positive(h.cfg.AdminAPI.DefaultLifetimeDays, 7)
	}
	c, err := adminaccess.Validate(body, positive(h.cfg.AdminAPI.MaxLifetimeDays, 90))
	if err != nil {
		fail(w, 400, "invalid_request_error", err.Error())
		return
	}
	global, err := adminaccess.GlobalNetworks(r.Context(), h.pool)
	if err != nil {
		unavailable(w)
		return
	}
	if err := adminaccess.WithinGlobal(c.Networks, global); err != nil {
		fail(w, 400, "invalid_request_error", err.Error())
		return
	}
	k, secret, err := adminaccess.Issue(r.Context(), h.pool, u.ID, c, parent, positive(h.cfg.AdminAPI.MaxActiveKeys, 10), portalActor(u))
	if errors.Is(err, adminaccess.ErrDenied) {
		fail(w, 403, "permission_error", err.Error())
		return
	}
	if errors.Is(err, adminaccess.ErrLimit) {
		fail(w, 409, "key_limit_error", err.Error())
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	respond(w, 201, map[string]any{"key": secret, "metadata": k})
}

// agentGlobalNetworks replaces the global allowlist. It is browser-only: an
// administration key cannot change the ceiling that applies to itself.
func (h *Handler) agentGlobalNetworks(w http.ResponseWriter, r *http.Request, u user) {
	var body struct {
		Networks []string `json:"allowed_networks"`
	}
	if !h.jsonBody(w, r, &body) {
		return
	}
	if time.Since(u.SessionCreated) > recentLocalSignIn {
		fail(w, 403, "reauthentication_required", "Your last sign-in was over 15 minutes ago. Sign in again to change the global IP allowlist.")
		return
	}
	networks, err := adminaccess.SetGlobalNetworks(r.Context(), h.pool, body.Networks, portalActor(u))
	if errors.Is(err, adminaccess.ErrInput) {
		fail(w, 400, "invalid_request_error", err.Error())
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	respond(w, 200, map[string]any{"global_networks": networks})
}
func (h *Handler) agentRevoke(w http.ResponseWriter, r *http.Request, u user) {
	var body struct{}
	if !h.jsonBody(w, r, &body) {
		return
	}
	id, ok := pathUUID(w, r, "id", "key not found")
	if !ok {
		return
	}
	if err := adminaccess.Revoke(r.Context(), h.pool, u.ID, id, portalActor(u)); err != nil {
		fail(w, 404, "not_found_error", "key not found")
		return
	}
	w.WriteHeader(204)
}

// canonicalArguments binds an exact JSON value without depending on object key order.
func canonicalArguments(raw json.RawMessage) ([]byte, error) {
	var value any
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	if err := d.Decode(&value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

// The authenticated key is not stored in the database. A database copy of a
// preview must not become a fast offline oracle for its temporary password.
func argumentHash(raw json.RawMessage, key string) ([]byte, error) {
	if key == "" {
		return nil, errors.New("missing preview binding key")
	}
	canonical, err := canonicalArguments(raw)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write([]byte("olr admin preview arguments v1\x00"))
	_, _ = mac.Write(canonical)
	return mac.Sum(nil), nil
}

func agentCanReadUsers(r *http.Request) bool {
	identity, agent := r.Context().Value(agentContext{}).(agentIdentity)
	return !agent || identity.Key.Allows("users:read")
}

func (h *Handler) agentNarrow(w http.ResponseWriter, r *http.Request, u user) {
	var body struct {
		Permissions []string  `json:"permissions"`
		Networks    []string  `json:"allowed_networks"`
		Expires     time.Time `json:"expires"`
	}
	if !h.jsonBody(w, r, &body) {
		return
	}
	id, ok := pathUUID(w, r, "id", "key not found")
	if !ok {
		return
	}
	networks, err := adminaccess.Networks(body.Networks)
	if err != nil {
		fail(w, 400, "invalid_request_error", err.Error())
		return
	}
	if err := adminaccess.Narrow(r.Context(), h.pool, u.ID, id, body.Permissions, networks, body.Expires, portalActor(u)); err != nil {
		fail(w, 403, "permission_error", "key authority may only be reduced")
		return
	}
	w.WriteHeader(204)
}
