package integration_test

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arm2arm/open-llm-router/internal/adminaccess"
	"github.com/arm2arm/open-llm-router/internal/config"
	"github.com/arm2arm/open-llm-router/internal/portal"
	"github.com/arm2arm/open-llm-router/internal/proxy"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestAgentAdministrationLifecycle(t *testing.T) {
	f := startPortal(t, usageOptions{portal: func(_ *portal.Handler, cfg *config.Config, _ *pgxpool.Pool, _ *proxy.Handler) {
		cfg.AdminAPI.Enabled = true
	}})
	defer func() {
		for _, action := range []string{"agent.preview", "agent.apply"} {
			requireAuditAction(t, f.pool, action)
		}
		for _, action := range []string{"agent.read", "agent.access"} {
			var count int
			if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE action=$1 AND result='refused'`, action).Scan(&count); err != nil || count == 0 {
				t.Fatal("missing refused agent history", action, err)
			}
		}
	}()
	browser := signInLocalAdmin(t, f)
	issue := func(permissions, networks []string) string {
		body, _ := json.Marshal(map[string]any{"label": "test agent", "permissions": permissions, "allowed_networks": networks, "expires_in_days": 1})
		response, data := browser.call(t, "POST", "/portal/api/admin/agent-keys", string(body), f.cfg.Portal.BaseURL)
		if response.StatusCode != 201 {
			t.Fatalf("issue status %d", response.StatusCode)
		}
		var out struct{ Key string }
		if json.Unmarshal(data, &out) != nil || out.Key == "" {
			t.Fatal("missing one-time key")
		}
		return out.Key
	}
	key := issue(adminaccess.Permissions, []string{"127.0.0.1"})
	call := func(key, method, path string, body any, want int) []byte {
		encoded, _ := json.Marshal(body)
		req, err := http.NewRequestWithContext(t.Context(), method, f.router.URL+path, strings.NewReader(string(encoded)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		// A forged forwarded address must not defeat the socket-peer allowlist.
		req.Header.Set("X-Forwarded-For", "198.51.100.90")
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		if response.StatusCode != want {
			t.Fatalf("%s %s status %d want %d (body omitted to protect one-time credentials)", method, path, response.StatusCode, want)
		}
		return data
	}
	call(key, "GET", "/api/admin/v1/identity", nil, 200)
	if python := os.Getenv("OLR_TEST_MCP_PYTHON"); python != "" {
		script, err := filepath.Abs("../clients/check_admin_mcp.py")
		if err != nil {
			t.Fatal(err)
		}
		command := exec.CommandContext(t.Context(), python, script)
		command.Env = append(os.Environ(), "OLR_ADMIN_BASE_URL="+f.router.URL, "OLR_ADMIN_API_KEY="+key, "OLR_TEST_MCP_WRITE=1", "OLR_TEST_MCP_USER_ID="+f.owner)
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("MCP SDK check failed: %v %s", err, out)
		}
	}

	call(key, "GET", "/v1/models", nil, 401)
	call(f.key, "GET", "/api/admin/v1/identity", nil, 401)
	call("olr-not-an-admin-key", "GET", "/api/admin/v1/identity", nil, 401)
	denied := issue([]string{"service:read"}, []string{"192.0.2.1"})
	call(denied, "GET", "/api/admin/v1/identity", nil, 403)
	observer := issue([]string{"service:read"}, []string{"127.0.0.1"})
	call(observer, "POST", "/api/admin/v1/read/list_users", map[string]any{}, 403)
	call(observer, "POST", "/api/admin/v1/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, 200)
	// Both setting and clearing an override use the normal audited domain service.
	override := map[string]any{"parameters": map[string]string{"id": f.owner, "field": "tokens_per_day"}, "body": map[string]any{"value": 123, "reason": "agent acceptance"}}
	var overrideChange struct{ ID string }
	data := call(key, "POST", "/api/admin/v1/changes/preview", map[string]any{"operation": "set_user_override", "arguments": override}, 201)
	_ = json.Unmarshal(data, &overrideChange)
	call(key, "POST", "/api/admin/v1/changes/"+overrideChange.ID+"/apply", map[string]any{"arguments": override, "idempotency_key": "set-override-once"}, 204)
	delete(override, "body")
	data = call(key, "POST", "/api/admin/v1/changes/preview", map[string]any{"operation": "clear_user_override", "arguments": override}, 201)
	_ = json.Unmarshal(data, &overrideChange)
	call(key, "POST", "/api/admin/v1/changes/"+overrideChange.ID+"/apply", map[string]any{"arguments": override, "idempotency_key": "clear-override-once"}, 204)
	var actorDetails string
	if err := f.pool.QueryRow(t.Context(), `SELECT details->'agent' FROM audit_events WHERE details->'agent'->>'change_id'=$1 AND action='user.override_clear' ORDER BY id DESC LIMIT 1`, overrideChange.ID).Scan(&actorDetails); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{`"type": "admin_api_key"`, `"source_ip": "127.0.0.0/24"`, `"transport": "rest"`, overrideChange.ID} {
		if !strings.Contains(actorDetails, expected) {
			t.Fatal("mutation audit lost agent attribution")
		}
	}
	args := map[string]any{"body": map[string]any{"username": "agent-created-user", "password": "agent-temp-private-1234", "groups": []string{"staff"}}}
	preview := call(key, "POST", "/api/admin/v1/changes/preview", map[string]any{"operation": "create_user", "arguments": args}, 201)
	if strings.Contains(string(preview), "agent-temp-private") {
		t.Fatal("preview exposed password")
	}
	var change struct{ ID string }
	_ = json.Unmarshal(preview, &change)
	call(key, "POST", "/api/admin/v1/changes/"+change.ID+"/apply", map[string]any{"arguments": args, "idempotency_key": "create-user-one"}, 201)
	// Replay returns metadata, never executes the creation again.
	call(key, "POST", "/api/admin/v1/changes/"+change.ID+"/apply", map[string]any{"arguments": args, "idempotency_key": "create-user-one"}, 200)
	call(key, "GET", "/api/admin/v1/changes/"+change.ID, nil, 200)
	call(key, "POST", "/api/admin/v1/read/list_users", map[string]any{}, 200)
	preview = call(key, "POST", "/api/admin/v1/changes/preview", map[string]any{"operation": "create_user", "arguments": args}, 201)
	_ = json.Unmarshal(preview, &change)
	changed := map[string]any{"body": map[string]any{"username": "tampered", "password": "agent-temp-private-1234", "groups": []string{"staff"}}}
	call(key, "POST", "/api/admin/v1/changes/"+change.ID+"/apply", map[string]any{"arguments": changed, "idempotency_key": "tamper-one"}, 409)
	// A browser-issued key changes relevant state and invalidates an older preview.
	_ = issue([]string{"service:read"}, []string{"127.0.0.1"})
	call(key, "POST", "/api/admin/v1/changes/"+change.ID+"/apply", map[string]any{"arguments": args, "idempotency_key": "stale-one"}, 409)
	// Expired previews and uncertain claims must never execute a fresh write.
	preview = call(key, "POST", "/api/admin/v1/changes/preview", map[string]any{"operation": "create_user", "arguments": changed}, 201)
	_ = json.Unmarshal(preview, &change)
	if _, err := f.pool.Exec(t.Context(), `UPDATE admin_changes SET expires=clock_timestamp()-interval '1 second' WHERE id=$1`, change.ID); err != nil {
		t.Fatal(err)
	}
	call(key, "POST", "/api/admin/v1/changes/"+change.ID+"/apply", map[string]any{"arguments": changed, "idempotency_key": "expired-one"}, 409)
	if _, err := f.pool.Exec(t.Context(), `UPDATE admin_changes SET status='running',idempotency_key='uncertain-one' WHERE id=$1`, change.ID); err != nil {
		t.Fatal(err)
	}
	status := call(key, "POST", "/api/admin/v1/changes/"+change.ID+"/apply", map[string]any{"arguments": changed, "idempotency_key": "uncertain-one"}, 200)
	if !strings.Contains(string(status), "outcome_uncertain") {
		t.Fatal("uncertain operation did not require target inspection")
	}
	var count int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM users WHERE username='tampered'`).Scan(&count); err != nil || count != 0 {
		t.Fatal("uncertain operation was repeated", err)
	}
	var persisted string
	if err := f.pool.QueryRow(t.Context(), `SELECT coalesce(string_agg(summary::text,''),'') FROM admin_changes`).Scan(&persisted); err != nil || strings.Contains(persisted, "agent-temp-private") {
		t.Fatal("persisted preview leaked a password", err)
	}
	metadata := call(key, "GET", "/api/admin/v1/identity", nil, 200)
	var identity struct {
		KeyID string `json:"key_id"`
	}
	_ = json.Unmarshal(metadata, &identity)
	resp, _ := browser.call(t, "DELETE", "/portal/api/admin/agent-keys/"+identity.KeyID, `{}`, f.cfg.Portal.BaseURL)
	if resp.StatusCode != 204 {
		t.Fatal("revoke failed")
	}
	call(key, "GET", "/api/admin/v1/identity", nil, 401)
}

func TestAgentTrustedProxyBoundary(t *testing.T) {
	f := startPortal(t, usageOptions{portal: func(_ *portal.Handler, cfg *config.Config, _ *pgxpool.Pool, _ *proxy.Handler) {
		cfg.AdminAPI.Enabled = true
		cfg.AdminAPI.TrustedProxyCIDRs = []string{"127.0.0.1/32", "10.0.0.0/24"}
	}})
	browser := signInLocalAdmin(t, f)
	body := `{"label":"proxy test","permissions":["service:read"],"allowed_networks":["198.51.100.9"],"expires_in_days":1}`
	response, data := browser.call(t, "POST", "/portal/api/admin/agent-keys", body, f.cfg.Portal.BaseURL)
	if response.StatusCode != 201 {
		t.Fatal("issue failed")
	}
	var key struct{ Key string }
	_ = json.Unmarshal(data, &key)
	for _, tc := range []struct {
		chain string
		want  int
	}{{"198.51.100.9, 10.0.0.2", 200}, {"203.0.113.4, 198.51.100.9", 200}, {"198.51.100.9, 203.0.113.4", 403}, {"", 403}, {"invalid, 198.51.100.9", 403}} {
		req, err := http.NewRequestWithContext(t.Context(), "GET", f.router.URL+"/api/admin/v1/identity", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key.Key)
		if tc.chain != "" {
			req.Header.Set("X-Forwarded-For", tc.chain)
		}
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != tc.want {
			t.Fatalf("proxy boundary status %d want %d", response.StatusCode, tc.want)
		}
	}
}

func TestAgentInvalidFloodDoesNotThrottleValidKeys(t *testing.T) {
	f := startPortal(t, usageOptions{portal: func(_ *portal.Handler, cfg *config.Config, _ *pgxpool.Pool, _ *proxy.Handler) {
		cfg.AdminAPI.Enabled = true
		cfg.AdminAPI.TrustedProxyCIDRs = []string{"127.0.0.1/32"}
	}})
	browser := signInLocalAdmin(t, f)
	response, data := browser.call(t, "POST", "/portal/api/admin/agent-keys", `{"label":"flood isolation","permissions":["service:read"],"allowed_networks":["198.51.100.9"],"expires_in_days":1}`, f.cfg.Portal.BaseURL)
	if response.StatusCode != 201 {
		t.Fatal("issue failed")
	}
	var key struct{ Key string }
	if err := json.Unmarshal(data, &key); err != nil {
		t.Fatal(err)
	}
	call := func(credential, source string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), "GET", f.router.URL+"/api/admin/v1/identity", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+credential)
		req.Header.Set("X-Forwarded-For", source)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := call(key.Key, "198.51.100.9"); got != 200 {
		t.Fatalf("valid before flood: %d", got)
	}
	// Use a well-formed unknown key so the test exercises database lookups too.
	invalid := "olr-admin-" + strings.Repeat("x", 43)
	for i := range 125 {
		want := 401
		if i >= 120 {
			want = 429
		}
		if got := call(invalid, "203.0.113.66"); got != want {
			t.Fatalf("invalid request %d: %d, want %d", i, got, want)
		}
	}
	if got := call(key.Key, "198.51.100.9"); got != 200 {
		t.Fatalf("valid after flood: %d", got)
	}
	if got := call(invalid, "203.0.113.67"); got != 401 {
		t.Fatalf("independent forwarded client: %d", got)
	}
	// A source can recover with a valid key even after its own failure budget.
	for range 120 {
		call(invalid, "198.51.100.9")
	}
	if got := call(key.Key, "198.51.100.9"); got != 200 {
		t.Fatalf("valid key from a throttled source: %d", got)
	}
	// Exhaust the failure-only global budget from several addresses.
	for _, source := range []string{"203.0.113.68", "203.0.113.69", "203.0.113.70", "203.0.113.71", "203.0.113.72"} {
		for range 125 {
			call(invalid, source)
		}
	}
	if got := call(invalid, "203.0.113.73"); got != 429 {
		t.Fatalf("global failure budget was not enforced: %d", got)
	}
	if got := call(key.Key, "198.51.100.9"); got != 200 {
		t.Fatalf("valid after global failure flood: %d", got)
	}
}

func TestAgentRecentGrantAndOwnerRevocation(t *testing.T) {
	f := startPortal(t, usageOptions{portal: func(_ *portal.Handler, cfg *config.Config, _ *pgxpool.Pool, _ *proxy.Handler) {
		cfg.AdminAPI.Enabled = true
	}})
	browser := f.browser(t)
	browser.login(t, "sso-agent-admin", []string{"admins"})
	issue := func(permissions []string, want int) string {
		body, _ := json.Marshal(map[string]any{"label": "SSO agent", "permissions": permissions, "allowed_networks": []string{"127.0.0.1"}, "expires_in_days": 1})
		response, data := browser.call(t, "POST", "/portal/api/admin/agent-keys", string(body), f.cfg.Portal.BaseURL)
		if response.StatusCode != want {
			t.Fatalf("issue status %d want %d", response.StatusCode, want)
		}
		var out struct {
			Key   string
			Error struct{ Type, Message string }
		}
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		if want == 403 && (out.Error.Type != "reauthentication_required" || out.Key != "") {
			t.Fatal("expected a sign-in challenge")
		}
		// The refusal names the failed requirement: method for sensitive scopes, age otherwise.
		if explanation := map[bool]string{true: "signed in with Keycloak", false: "minutes ago"}[adminaccess.Sensitive(permissions)]; want == 403 && !strings.Contains(out.Error.Message, explanation) {
			t.Fatalf("sign-in challenge %q does not mention %q", out.Error.Message, explanation)
		}
		return out.Key
	}
	for _, permission := range []string{"users:credentials", "authentication:write", "admin_keys:delegate"} {
		issue([]string{permission}, 403)
	}
	key := issue([]string{"users:read", "users:write"}, 201)
	var owner string
	if err := f.pool.QueryRow(t.Context(), `SELECT id::text FROM users WHERE sub='sso-agent-admin'`).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	request := func(path, method, body string, want int) {
		req, err := http.NewRequestWithContext(t.Context(), method, f.router.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s status %d want %d", path, resp.StatusCode, want)
		}
	}
	request("/api/admin/v1/identity", "GET", "", 200)
	// User-write alone cannot grant administrator membership or reset credentials.
	request("/api/admin/v1/changes/preview", "POST", `{"operation":"set_user_groups","arguments":{"parameters":{"id":"`+f.owner+`"},"body":{"groups":["admins"]}}}`, 403)
	request("/api/admin/v1/changes/preview", "POST", `{"operation":"reset_user_password","arguments":{"parameters":{"id":"`+f.owner+`"},"body":{"password":"private-reset-attempt"}}}`, 403)
	if _, err := f.pool.Exec(t.Context(), `UPDATE sessions SET created=clock_timestamp()-interval '16 minutes' WHERE user_id=$1`, owner); err != nil {
		t.Fatal(err)
	}
	issue([]string{"service:read"}, 403)
	// Membership changes permanently invalidate keys, even if admin is restored.
	for _, groups := range [][]string{{"staff"}, {"admins"}} {
		if _, err := f.pool.Exec(t.Context(), `UPDATE users SET groups=$2 WHERE id=$1`, owner, groups); err != nil {
			t.Fatal(err)
		}
		request("/api/admin/v1/identity", "GET", "", 401)
	}
}

func TestAgentGlobalNetworks(t *testing.T) {
	f := startPortal(t, usageOptions{portal: func(_ *portal.Handler, cfg *config.Config, _ *pgxpool.Pool, _ *proxy.Handler) {
		cfg.AdminAPI.Enabled = true
	}})
	browser := signInLocalAdmin(t, f)
	request := func(method, path, body string, want int) []byte {
		t.Helper()
		response, data := browser.call(t, method, path, body, f.cfg.Portal.BaseURL)
		if response.StatusCode != want {
			t.Fatalf("%s %s status %d want %d", method, path, response.StatusCode, want)
		}
		return data
	}
	setGlobal := func(networks []string, want int) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"allowed_networks": networks})
		request("PUT", "/portal/api/admin/agent-networks", string(body), want)
	}
	issue := func(networks []string, want int) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"label": "global allowlist agent", "permissions": []string{"service:read"}, "allowed_networks": networks, "expires_in_days": 1})
		var out struct{ Key string }
		_ = json.Unmarshal(request("POST", "/portal/api/admin/agent-keys", string(body), want), &out)
		return out.Key
	}
	identity := func(key string, want int, errorType string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), "GET", f.router.URL+"/api/admin/v1/identity", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		// A forged forwarded address must not satisfy the global allowlist.
		req.Header.Set("X-Forwarded-For", "192.0.2.10")
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		var out struct{ Error struct{ Type string } }
		_ = json.NewDecoder(response.Body).Decode(&out)
		if response.StatusCode != want || out.Error.Type != errorType {
			t.Fatalf("identity status %d %q want %d %q", response.StatusCode, out.Error.Type, want, errorType)
		}
	}
	key := issue([]string{"127.0.0.1"}, 201)
	identity(key, 200, "")
	setGlobal([]string{"0.0.0.0/0"}, 400)
	setGlobal([]string{"192.0.2.0/24"}, 200)
	// The global allowlist is a ceiling: the key's own network no longer suffices.
	identity(key, 403, "ip_not_allowed")
	issue([]string{"127.0.0.1"}, 400)
	var inventory struct {
		Global []string `json:"global_networks"`
		Keys   []struct {
			Outside []string `json:"outside_global_networks"`
		}
	}
	if err := json.Unmarshal(request("GET", "/portal/api/admin/agent-keys", "", 200), &inventory); err != nil {
		t.Fatal(err)
	}
	if len(inventory.Global) != 1 || inventory.Global[0] != "192.0.2.0/24" || len(inventory.Keys) != 1 || len(inventory.Keys[0].Outside) != 1 {
		t.Fatal("inventory does not report the global allowlist", inventory)
	}
	setGlobal([]string{"127.0.0.0/8", "192.0.2.0/24"}, 200)
	identity(key, 200, "")
	narrowKey := issue([]string{"127.0.0.1"}, 201)
	identity(narrowKey, 200, "")
	// An empty list removes the ceiling without widening any key.
	setGlobal([]string{}, 200)
	identity(key, 200, "")
	requireAuditAction(t, f.pool, "admin_key.global_networks")
	var refused int
	if err := f.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_events WHERE action='agent.access' AND result='refused'`).Scan(&refused); err != nil || refused == 0 {
		t.Fatal("global allowlist refusal was not audited", err)
	}
}

// The recent sign-in window is measured by the database clock that created the
// session, and refusals say which requirement failed.
func TestAgentIssuanceRecentSignIn(t *testing.T) {
	f := startPortal(t, usageOptions{portal: func(_ *portal.Handler, cfg *config.Config, _ *pgxpool.Pool, _ *proxy.Handler) {
		cfg.AdminAPI.Enabled = true
	}})
	browser := signInLocalAdmin(t, f)
	remaining := func() int {
		t.Helper()
		_, data := browser.call(t, "GET", "/portal/api/auth/session", "", "")
		var out struct {
			Seconds *int `json:"recent_sign_in_seconds"`
		}
		if err := json.Unmarshal(data, &out); err != nil || out.Seconds == nil {
			t.Fatal("session does not report the recent sign-in window", err)
		}
		return *out.Seconds
	}
	issue := func(want int, message string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"label": "sensitive agent", "permissions": []string{"admin_keys:delegate", "admin_keys:write"}, "allowed_networks": []string{"127.0.0.1"}, "expires_in_days": 1})
		response, data := browser.call(t, "POST", "/portal/api/admin/agent-keys", string(body), f.cfg.Portal.BaseURL)
		var out struct {
			Error struct{ Type, Message string }
		}
		_ = json.Unmarshal(data, &out)
		if response.StatusCode != want || !strings.Contains(out.Error.Message, message) {
			t.Fatalf("issue status %d %q want %d containing %q", response.StatusCode, out.Error.Message, want, message)
		}
	}
	age := func(minutes int) {
		t.Helper()
		if _, err := f.pool.Exec(t.Context(), `UPDATE sessions SET created=clock_timestamp()-$1::int*interval '1 minute'`, minutes); err != nil {
			t.Fatal(err)
		}
	}
	if seconds := remaining(); seconds < 800 || seconds > 900 {
		t.Fatal("fresh local session window", seconds)
	}
	issue(201, "")
	age(14)
	if seconds := remaining(); seconds < 1 || seconds > 60 {
		t.Fatal("aged session window", seconds)
	}
	issue(201, "")
	age(20)
	if seconds := remaining(); seconds != 0 {
		t.Fatal("expired session window", seconds)
	}
	issue(403, "Your sign-in was 20 minutes ago")
	response, _ := browser.call(t, "PUT", "/portal/api/admin/agent-networks", `{"allowed_networks":["127.0.0.1"]}`, f.cfg.Portal.BaseURL)
	if response.StatusCode != 403 {
		t.Fatal("stale session changed the global allowlist", response.StatusCode)
	}
}
