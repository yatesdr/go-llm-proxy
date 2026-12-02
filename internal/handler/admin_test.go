package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go-llm-proxy/internal/config"
	"go-llm-proxy/internal/ratelimit"
)

const adminFixture = `listen: ":8080"
models:
  - name: model-a
    backend: http://localhost:8000/v1
  - name: model-b
    backend: http://localhost:8001/v1
keys:
  - key: sk-first
    name: first
    models: [model-a]
  - key: sk-second
    name: second
usage_dashboard: true
usage_dashboard_password: hunter2
log_metrics: true
`

func newAdminTestHandler(t *testing.T) (*AdminHandler, *config.ConfigStore, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(adminFixture), 0o600); err != nil {
		t.Fatalf("writing fixture: %v", err)
	}
	cs, err := config.NewConfigStore(path)
	if err != nil {
		t.Fatalf("config store: %v", err)
	}
	rl := ratelimit.NewRateLimiter(nil)
	t.Cleanup(rl.Close)
	return NewAdminHandler(cs, rl, nil, nil), cs, path
}

func authedRequest(t *testing.T, h *AdminHandler, method, target string, body []byte) *http.Request {
	t.Helper()
	token := h.sessions.create()
	if token == "" {
		t.Fatal("session create failed")
	}
	var r *http.Request
	if body != nil {
		r = httptest.NewRequest(method, target, bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	r.AddCookie(&http.Cookie{Name: adminCookieName, Value: token})
	// Same-origin defaults for CSRF check.
	r.Host = "admin.test"
	r.Header.Set("Origin", "http://admin.test")
	return r
}

func TestLoginPageRenders(t *testing.T) {
	h, _, _ := newAdminTestHandler(t)
	w := httptest.NewRecorder()
	h.LoginPage(w, httptest.NewRequest("GET", "/admin/login", nil))
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "Sign In") {
		t.Errorf("login page missing Sign In: %q", w.Body.String())
	}
}

func TestModelsPageHasDedicatedAliasingTab(t *testing.T) {
	h, _, _ := newAdminTestHandler(t)
	r := authedRequest(t, h, http.MethodGet, "/admin/chat", nil)
	w := httptest.NewRecorder()
	h.RequirePage(h.ModelsPage).ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	page := w.Body.String()
	if !strings.Contains(page, `class="brand-app-accent">LLM Proxy</span>`) {
		t.Error("admin shell missing turquoise LLM Proxy wordmark")
	}
	if strings.Contains(page, `brand-app">· Admin`) {
		t.Error("admin shell still renders the old Admin wordmark")
	}
	for _, want := range []string{
		`id="subtabModels"`,
		`id="subtabHelpers"`,
		`id="subtabAliasing"`,
		`>Model Aliasing</button>`,
		`id="pane-aliasing"`,
		`?tab=aliasing`,
		`name="responses_mode"`,
		`value="native">Native passthrough`,
		`<option>xhigh</option>`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("models page missing %q", want)
		}
	}

	modelsPane := strings.Index(page, `id="pane-models"`)
	helpersPane := strings.Index(page, `id="pane-helpers"`)
	aliasingPane := strings.Index(page, `id="pane-aliasing"`)
	aliasTable := strings.Index(page, `id="aliasesBody"`)
	modelModal := strings.Index(page, `id="modelModal"`)
	if !(modelsPane < helpersPane && helpersPane < aliasingPane && aliasingPane < aliasTable && aliasTable < modelModal) {
		t.Errorf("expected aliases to render only in the third LLM pane; indexes models=%d helpers=%d aliasing=%d table=%d modal=%d", modelsPane, helpersPane, aliasingPane, aliasTable, modelModal)
	}
}

func TestLoginWithCorrectPasswordSetsCookie(t *testing.T) {
	h, _, _ := newAdminTestHandler(t)
	form := url.Values{"password": {"hunter2"}}
	r := httptest.NewRequest("POST", "/admin/login", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.HandleLogin(w, r)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("expected 303, got %d", w.Code)
	}
	cookies := w.Result().Cookies()
	found := false
	for _, c := range cookies {
		if c.Name == adminCookieName && c.Value != "" {
			found = true
			if c.HttpOnly != true {
				t.Error("cookie missing HttpOnly")
			}
			if c.SameSite != http.SameSiteStrictMode {
				t.Error("cookie missing SameSite=Strict")
			}
			if c.Path != "/" {
				t.Errorf("cookie path = %q, want /", c.Path)
			}
		}
	}
	if !found {
		t.Error("admin_auth cookie not set")
	}
}

func TestLoginWithWrongPasswordRejected(t *testing.T) {
	h, _, _ := newAdminTestHandler(t)
	form := url.Values{"password": {"wrong"}}
	r := httptest.NewRequest("POST", "/admin/login", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.HandleLogin(w, r)
	body := w.Body.String()
	if !strings.Contains(body, "Incorrect password") {
		t.Errorf("expected error notice, got %q", body)
	}
}

func TestRequireAPIRejectsUnauthenticated(t *testing.T) {
	h, _, _ := newAdminTestHandler(t)
	called := false
	handler := h.RequireAPI(func(w http.ResponseWriter, r *http.Request) { called = true })
	r := httptest.NewRequest("GET", "/admin/users/data", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", w.Code)
	}
	if called {
		t.Error("inner handler should not run for unauthenticated request")
	}
}

func TestRequireAPIRejectsCrossOriginPost(t *testing.T) {
	h, _, _ := newAdminTestHandler(t)
	handler := h.RequireAPI(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	token := h.sessions.create()
	r := httptest.NewRequest("POST", "/admin/users/mutate", strings.NewReader("{}"))
	r.AddCookie(&http.Cookie{Name: adminCookieName, Value: token})
	r.Host = "admin.test"
	r.Header.Set("Origin", "http://evil.example.com")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403, got %d", w.Code)
	}
}

func TestRequireAPIRequiresOriginOnPost(t *testing.T) {
	h, _, _ := newAdminTestHandler(t)
	handler := h.RequireAPI(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	token := h.sessions.create()
	r := httptest.NewRequest("POST", "/admin/users/mutate", strings.NewReader("{}"))
	r.AddCookie(&http.Cookie{Name: adminCookieName, Value: token})
	r.Host = "admin.test"
	// No Origin or Referer
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for missing origin, got %d", w.Code)
	}
}

func TestRequirePageRedirectsUnauthenticated(t *testing.T) {
	h, _, _ := newAdminTestHandler(t)
	handler := h.RequirePage(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/admin/users", nil))
	if w.Code != http.StatusSeeOther {
		t.Errorf("expected 303, got %d", w.Code)
	}
	if !strings.Contains(w.Header().Get("Location"), "/admin/login") {
		t.Errorf("expected redirect to /admin/login, got %q", w.Header().Get("Location"))
	}
}

func TestLogoutRevokesSession(t *testing.T) {
	h, _, _ := newAdminTestHandler(t)
	token := h.sessions.create()
	r := httptest.NewRequest("POST", "/admin/logout", nil)
	r.AddCookie(&http.Cookie{Name: adminCookieName, Value: token})
	w := httptest.NewRecorder()
	h.HandleLogout(w, r)
	if h.sessions.validate(token) {
		t.Error("session should be revoked after logout")
	}
}

func TestUsersDataReturnsMaskedKeys(t *testing.T) {
	h, _, _ := newAdminTestHandler(t)
	r := authedRequest(t, h, "GET", "/admin/users/data", nil)
	w := httptest.NewRecorder()
	h.RequireAPI(h.UsersData).ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Users []struct {
			Name    string   `json:"name"`
			KeyHash string   `json:"key_hash"`
			Masked  string   `json:"masked"`
			Models  []string `json:"models"`
		} `json:"users"`
		AllModels []string `json:"all_models"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Users) != 2 {
		t.Fatalf("expected 2 users, got %d", len(resp.Users))
	}
	for _, u := range resp.Users {
		if strings.Contains(u.Masked, "sk-first") || strings.Contains(u.Masked, "sk-second") {
			t.Errorf("masked form leaks key contents: %q", u.Masked)
		}
		if len(u.KeyHash) != 16 {
			t.Errorf("key_hash should be 16 hex chars, got %q", u.KeyHash)
		}
	}
	if len(resp.AllModels) != 2 {
		t.Errorf("expected 2 all_models, got %d", len(resp.AllModels))
	}
}

func TestUsersMutateUpdateModels(t *testing.T) {
	h, cs, _ := newAdminTestHandler(t)
	// Target the "second" key.
	hash := config.KeyHash("sk-second")
	body, _ := json.Marshal(map[string]any{
		"action":   "update_models",
		"key_hash": hash,
		"models":   []string{"model-b"},
	})
	r := authedRequest(t, h, "POST", "/admin/users/mutate", body)
	w := httptest.NewRecorder()
	h.RequireAPI(h.UsersMutate).ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	got := cs.Get().Keys[1].Models
	if len(got) != 1 || got[0] != "model-b" {
		t.Errorf("expected [model-b], got %v", got)
	}
}

func TestUsersMutateAddReturnsFullKeyOnce(t *testing.T) {
	h, cs, _ := newAdminTestHandler(t)
	body, _ := json.Marshal(map[string]any{"action": "add", "name": "brand-new"})
	r := authedRequest(t, h, "POST", "/admin/users/mutate", body)
	w := httptest.NewRecorder()
	h.RequireAPI(h.UsersMutate).ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		OK     bool   `json:"ok"`
		Key    string `json:"key"`
		Masked string `json:"masked"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.HasPrefix(resp.Key, "dy-") {
		t.Errorf("expected dy- prefix, got %q", resp.Key)
	}
	if len(cs.Get().Keys) != 3 {
		t.Errorf("expected 3 keys after add, got %d", len(cs.Get().Keys))
	}
	// Subsequent /admin/users/data must NOT return the full key.
	r2 := authedRequest(t, h, "GET", "/admin/users/data", nil)
	w2 := httptest.NewRecorder()
	h.RequireAPI(h.UsersData).ServeHTTP(w2, r2)
	if strings.Contains(w2.Body.String(), resp.Key) {
		t.Error("/admin/users/data leaks full key after add")
	}
}

func TestUsersMutateDeleteRefusesLast(t *testing.T) {
	h, _, path := newAdminTestHandler(t)
	// Delete one first so only one remains.
	hash := config.KeyHash("sk-first")
	body, _ := json.Marshal(map[string]any{"action": "delete", "key_hash": hash})
	r := authedRequest(t, h, "POST", "/admin/users/mutate", body)
	w := httptest.NewRecorder()
	h.RequireAPI(h.UsersMutate).ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("first delete should succeed, got %d: %s", w.Code, w.Body.String())
	}
	// Try to delete the remaining key.
	hash2 := config.KeyHash("sk-second")
	body2, _ := json.Marshal(map[string]any{"action": "delete", "key_hash": hash2})
	r2 := authedRequest(t, h, "POST", "/admin/users/mutate", body2)
	w2 := httptest.NewRecorder()
	h.RequireAPI(h.UsersMutate).ServeHTTP(w2, r2)
	if w2.Code != http.StatusConflict {
		t.Fatalf("expected 409 for last key, got %d: %s", w2.Code, w2.Body.String())
	}
	// Confirm file still contains the second key.
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "sk-second") {
		t.Error("second key should remain in config.yaml")
	}
}

func TestModelsMutateAddAndUpdate(t *testing.T) {
	h, cs, _ := newAdminTestHandler(t)
	// Add
	body, _ := json.Marshal(map[string]any{
		"action": "add",
		"model": map[string]any{
			"name":            "model-c",
			"backend":         "http://localhost:9000/v1",
			"context_window":  32000,
			"supports_vision": true,
			"responses_mode":  "native",
			"defaults": map[string]any{
				"reasoning_effort": "xhigh",
			},
		},
	})
	r := authedRequest(t, h, "POST", "/admin/models/mutate", body)
	w := httptest.NewRecorder()
	h.RequireAPI(h.ModelsMutate).ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("add: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if m := config.FindModel(cs.Get(), "model-c"); m == nil || !m.SupportsVision || m.ResponsesMode != config.ResponsesModeNative || m.Defaults == nil || m.Defaults.ReasoningEffort == nil || *m.Defaults.ReasoningEffort != "xhigh" {
		t.Fatalf("added model missing or malformed: %+v", m)
	}
	// Update: rename + change context window
	body2, _ := json.Marshal(map[string]any{
		"action":        "update",
		"original_name": "model-c",
		"model": map[string]any{
			"name":           "model-c-prime",
			"backend":        "http://localhost:9000/v1",
			"context_window": 65536,
		},
	})
	r2 := authedRequest(t, h, "POST", "/admin/models/mutate", body2)
	w2 := httptest.NewRecorder()
	h.RequireAPI(h.ModelsMutate).ServeHTTP(w2, r2)
	if w2.Code != 200 {
		t.Fatalf("update: expected 200, got %d: %s", w2.Code, w2.Body.String())
	}
	m := config.FindModel(cs.Get(), "model-c-prime")
	if m == nil || m.ContextWindow != 65536 {
		t.Fatalf("update failed: %+v", m)
	}
}

func TestModelsAliasMutationsAndData(t *testing.T) {
	h, cs, _ := newAdminTestHandler(t)
	const alias = "codex-reviewer-test"
	const unknown = "unknown-admin-payload-test"
	Remove(alias)
	Remove(unknown)
	t.Cleanup(func() {
		Remove(alias)
		Remove(unknown)
	})
	Record(alias, "responses")

	body, _ := json.Marshal(map[string]any{
		"action": "alias_add", "alias": alias, "target": "model-b",
	})
	r := authedRequest(t, h, http.MethodPost, "/admin/models/mutate", body)
	w := httptest.NewRecorder()
	h.RequireAPI(h.ModelsMutate).ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("alias_add status = %d: %s", w.Code, w.Body.String())
	}
	if got := cs.Get().Aliases[alias]; got != "model-b" {
		t.Fatalf("alias target = %q", got)
	}
	for _, entry := range Snapshot() {
		if entry.ID == alias {
			t.Fatal("alias_add did not remove the unknown-model row")
		}
	}

	Record(unknown, "messages")
	dataReq := authedRequest(t, h, http.MethodGet, "/admin/models/data", nil)
	dataW := httptest.NewRecorder()
	h.RequireAPI(h.ModelsData).ServeHTTP(dataW, dataReq)
	if dataW.Code != http.StatusOK {
		t.Fatalf("ModelsData status = %d", dataW.Code)
	}
	var payload struct {
		Aliases []struct {
			Alias  string `json:"alias"`
			Target string `json:"target"`
		} `json:"aliases"`
		Unknown []struct {
			ID       string `json:"id"`
			Count    uint64 `json:"count"`
			Endpoint string `json:"endpoint"`
		} `json:"unknown_models"`
	}
	if err := json.Unmarshal(dataW.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Aliases) != 1 || payload.Aliases[0].Alias != alias || payload.Aliases[0].Target != "model-b" {
		t.Fatalf("aliases payload = %+v", payload.Aliases)
	}
	foundUnknown := false
	for _, entry := range payload.Unknown {
		if entry.ID == unknown {
			foundUnknown = entry.Count == 1 && entry.Endpoint == "messages"
		}
	}
	if !foundUnknown {
		t.Fatalf("unknown_models payload missing expected row: %+v", payload.Unknown)
	}

	deleteBody, _ := json.Marshal(map[string]any{"action": "alias_delete", "alias": alias})
	deleteReq := authedRequest(t, h, http.MethodPost, "/admin/models/mutate", deleteBody)
	deleteW := httptest.NewRecorder()
	h.RequireAPI(h.ModelsMutate).ServeHTTP(deleteW, deleteReq)
	if deleteW.Code != http.StatusOK {
		t.Fatalf("alias_delete status = %d: %s", deleteW.Code, deleteW.Body.String())
	}
	if _, exists := cs.Get().Aliases[alias]; exists {
		t.Fatal("alias remains after alias_delete")
	}
}

func TestModelsDataMasksSecrets(t *testing.T) {
	// Write a fixture with a secret, then ensure ModelsData never surfaces it.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	fixture := `listen: ":8080"
models:
  - name: model-a
    backend: http://localhost:8000/v1
    api_key: super-secret-key-value
keys:
  - key: sk-only
    name: only
usage_dashboard: true
usage_dashboard_password: hunter2
log_metrics: true
`
	if err := os.WriteFile(path, []byte(fixture), 0o600); err != nil {
		t.Fatalf("writing fixture: %v", err)
	}
	cs, err := config.NewConfigStore(path)
	if err != nil {
		t.Fatal(err)
	}
	rl := ratelimit.NewRateLimiter(nil)
	t.Cleanup(rl.Close)
	h := NewAdminHandler(cs, rl, nil, nil)

	r := authedRequest(t, h, "GET", "/admin/models/data", nil)
	w := httptest.NewRecorder()
	h.RequireAPI(h.ModelsData).ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "super-secret-key-value") {
		t.Fatal("full api key leaked in models data payload")
	}
	if !strings.Contains(w.Body.String(), "has_api_key") {
		t.Error("has_api_key field missing from payload")
	}
}

func TestModelsMutateUpdatePreservesOmittedSecret(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	fixture := `listen: ":8080"
models:
  - name: model-a
    backend: http://localhost:8000/v1
    api_key: keep-me-please
keys:
  - key: sk-only
    name: only
usage_dashboard: true
usage_dashboard_password: hunter2
log_metrics: true
`
	if err := os.WriteFile(path, []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	cs, err := config.NewConfigStore(path)
	if err != nil {
		t.Fatal(err)
	}
	rl := ratelimit.NewRateLimiter(nil)
	t.Cleanup(rl.Close)
	h := NewAdminHandler(cs, rl, nil, nil)

	// Update without sending api_key field — should preserve existing secret.
	body, _ := json.Marshal(map[string]any{
		"action":        "update",
		"original_name": "model-a",
		"model": map[string]any{
			"name":           "model-a",
			"backend":        "http://localhost:8000/v1",
			"context_window": 16000,
		},
	})
	r := authedRequest(t, h, "POST", "/admin/models/mutate", body)
	w := httptest.NewRecorder()
	h.RequireAPI(h.ModelsMutate).ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	m := config.FindModel(cs.Get(), "model-a")
	if m == nil || m.APIKey != "keep-me-please" {
		t.Errorf("api_key not preserved after update: got %q", func() string {
			if m == nil {
				return "<nil>"
			}
			return m.APIKey
		}())
	}
	// Now send api_key:"" explicitly — should clear.
	empty := ""
	body2, _ := json.Marshal(map[string]any{
		"action":        "update",
		"original_name": "model-a",
		"model": map[string]any{
			"name":    "model-a",
			"backend": "http://localhost:8000/v1",
			"api_key": empty,
		},
	})
	r2 := authedRequest(t, h, "POST", "/admin/models/mutate", body2)
	w2 := httptest.NewRecorder()
	h.RequireAPI(h.ModelsMutate).ServeHTTP(w2, r2)
	if w2.Code != 200 {
		t.Fatalf("explicit empty api_key: expected 200, got %d: %s", w2.Code, w2.Body.String())
	}
	m2 := config.FindModel(cs.Get(), "model-a")
	if m2 == nil || m2.APIKey != "" {
		t.Errorf("api_key should be cleared: got %q", func() string {
			if m2 == nil {
				return "<nil>"
			}
			return m2.APIKey
		}())
	}
}

func TestOriginMatches(t *testing.T) {
	r := httptest.NewRequest("POST", "/admin/x", nil)
	r.Host = "admin.test"

	r.Header.Set("Origin", "http://admin.test")
	if !originMatches(r, nil) {
		t.Error("same origin should match")
	}
	r.Header.Set("Origin", "https://admin.test")
	if originMatches(r, nil) {
		t.Error("scheme mismatch should not match")
	}
	r.Header.Set("Origin", "http://evil.com")
	if originMatches(r, nil) {
		t.Error("cross origin should not match")
	}
	r.Header.Del("Origin")
	r.Header.Set("Referer", "http://admin.test/admin/users")
	if !originMatches(r, nil) {
		t.Error("referer same-host should match")
	}
	r.Header.Del("Referer")
	if originMatches(r, nil) {
		t.Error("no origin/referer should not match")
	}
}

func TestUnifiedAdminAndUsageSession(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgYAML := `listen: ":8080"
models:
  - name: model-a
    backend: http://localhost:8000/v1
keys:
  - key: sk-first
    name: first
admin_password: admin-secret
usage_dashboard: true
usage_dashboard_password: viewer-secret
log_metrics: true
`
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cs, err := config.NewConfigStore(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	rl := ratelimit.NewRateLimiter(nil)
	t.Cleanup(rl.Close)

	shared := NewSessionStore()
	admin := NewAdminHandler(cs, rl, nil, nil)
	admin.SetSessions(shared)
	dash := NewUsageDashboardHandler(cs, nil, rl)
	dash.SetSessions(shared)

	// 1. Logging into /admin grants seamless access to /usage without a second login.
	form := url.Values{"password": {"admin-secret"}}
	rLogin := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form.Encode()))
	rLogin.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	wLogin := httptest.NewRecorder()
	admin.HandleLogin(wLogin, rLogin)
	if wLogin.Code != http.StatusSeeOther {
		t.Fatalf("admin login status = %d", wLogin.Code)
	}
	var adminCookie *http.Cookie
	for _, c := range wLogin.Result().Cookies() {
		if c.Name == adminCookieName {
			adminCookie = c
		}
	}
	if adminCookie == nil {
		t.Fatal("missing admin_auth cookie")
	}

	rUsage := httptest.NewRequest(http.MethodGet, "/usage", nil)
	rUsage.AddCookie(adminCookie)
	wUsage := httptest.NewRecorder()
	dash.LoginPage(wUsage, rUsage)
	if !strings.Contains(wUsage.Body.String(), "Daily Tokens") {
		t.Fatalf("admin session should render usage dashboard directly, got: %s", wUsage.Body.String()[:200])
	}
	if !strings.Contains(wUsage.Body.String(), `href="/admin/users"`) {
		t.Error("admin session on /usage should show unified admin tabs")
	}

	// 2. Logging into /usage with the lower-privilege viewer password grants /usage ONLY, not /admin.
	vForm := url.Values{"password": {"viewer-secret"}}
	rVLogin := httptest.NewRequest(http.MethodPost, "/usage", strings.NewReader(vForm.Encode()))
	rVLogin.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	wVLogin := httptest.NewRecorder()
	dash.HandleLogin(wVLogin, rVLogin)
	var usageCookie *http.Cookie
	for _, c := range wVLogin.Result().Cookies() {
		if c.Name == dashboardCookieName {
			usageCookie = c
		}
	}
	if usageCookie == nil {
		t.Fatal("missing usage_auth cookie")
	}

	rAdminTry := httptest.NewRequest(http.MethodGet, "/admin/users", nil)
	rAdminTry.AddCookie(usageCookie)
	wAdminTry := httptest.NewRecorder()
	admin.RequirePage(admin.UsersPage).ServeHTTP(wAdminTry, rAdminTry)
	if wAdminTry.Code != http.StatusSeeOther {
		t.Fatalf("viewer-only cookie must not access /admin, got %d", wAdminTry.Code)
	}

	// 3. Logging out from /usage revokes the admin session too.
	rLogout := httptest.NewRequest(http.MethodPost, "/usage/logout", nil)
	rLogout.AddCookie(adminCookie)
	wLogout := httptest.NewRecorder()
	dash.HandleLogout(wLogout, rLogout)

	rAdminAfter := httptest.NewRequest(http.MethodGet, "/admin/users", nil)
	rAdminAfter.AddCookie(adminCookie)
	wAdminAfter := httptest.NewRecorder()
	admin.RequirePage(admin.UsersPage).ServeHTTP(wAdminAfter, rAdminAfter)
	if wAdminAfter.Code != http.StatusSeeOther {
		t.Fatalf("revoked admin cookie should redirect to login, got %d", wAdminAfter.Code)
	}
}

func TestCookieShadowingFromLegacyPathDoesNotBreakLogin(t *testing.T) {
	h, _, _ := newAdminTestHandler(t)
	validToken := h.sessions.createWithScope(scopeAll)

	// Simulate a browser sending a stale pre-v0.8.0 Path=/admin cookie before
	// the new valid Path=/ cookie (RFC 6265 longest-path-first ordering).
	r := httptest.NewRequest(http.MethodGet, "/admin/users", nil)
	r.AddCookie(&http.Cookie{Name: adminCookieName, Value: "stale-old-token"})
	r.AddCookie(&http.Cookie{Name: adminCookieName, Value: validToken})
	if !h.authed(r) {
		t.Fatal("stale duplicate admin_auth cookie must not shadow a valid session cookie")
	}

	// HandleLogin must also expire legacy /admin and /usage cookie paths.
	form := url.Values{"password": {"hunter2"}}
	rl := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form.Encode()))
	rl.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.HandleLogin(w, rl)
	clearedAdmin, clearedUsage := false, false
	for _, c := range w.Result().Cookies() {
		if c.Name == adminCookieName && c.Path == "/admin" && c.MaxAge < 0 {
			clearedAdmin = true
		}
		if c.Name == dashboardCookieName && c.Path == "/usage" && c.MaxAge < 0 {
			clearedUsage = true
		}
	}
	if !clearedAdmin || !clearedUsage {
		t.Fatalf("HandleLogin should clear legacy paths: clearedAdmin=%v clearedUsage=%v", clearedAdmin, clearedUsage)
	}
}

func TestModelsMutateAutoMode(t *testing.T) {
	h, cs, _ := newAdminTestHandler(t)
	post := func(payload map[string]any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(payload)
		w := httptest.NewRecorder()
		h.RequireAPI(h.ModelsMutate).ServeHTTP(w, authedRequest(t, h, http.MethodPost, "/admin/models/mutate", body))
		return w
	}

	if w := post(map[string]any{"action": "auto_mode", "auto_model": "model-b", "block_probability": 0.4}); w.Code != http.StatusOK {
		t.Fatalf("set: %d %s", w.Code, w.Body.String())
	}
	if a := cs.Get().AutoMode; a == nil || a.Model != "model-b" || a.Threshold() != 0.4 {
		t.Fatalf("auto_mode not saved: %+v", a)
	}

	w := httptest.NewRecorder()
	h.RequireAPI(h.ModelsData).ServeHTTP(w, authedRequest(t, h, http.MethodGet, "/admin/models/data", nil))
	if !strings.Contains(w.Body.String(), `"auto_mode":{"block_probability":0.4,"model":"model-b"}`) {
		t.Fatalf("models data lacks auto_mode: %s", w.Body.String())
	}

	if w := post(map[string]any{"action": "auto_mode", "auto_model": "nope"}); w.Code == http.StatusOK {
		t.Fatal("unknown model must be refused")
	}
	if w := post(map[string]any{"action": "auto_mode", "auto_model": ""}); w.Code != http.StatusOK || cs.Get().AutoMode != nil {
		t.Fatalf("clear: %d, auto_mode %+v", w.Code, cs.Get().AutoMode)
	}
}

func TestUsersMutateDetailedMetrics(t *testing.T) {
	h, cs, _ := newAdminTestHandler(t)
	post := func(payload map[string]any) *httptest.ResponseRecorder {
		body, _ := json.Marshal(payload)
		w := httptest.NewRecorder()
		h.RequireAPI(h.UsersMutate).ServeHTTP(w, authedRequest(t, h, http.MethodPost, "/admin/users/mutate", body))
		return w
	}

	kh := config.KeyHash("sk-first")
	if w := post(map[string]any{"action": "update_detailed_metrics", "key_hash": kh, "detailed_metrics": true}); w.Code != http.StatusOK {
		t.Fatalf("enable detailed_metrics: %d %s", w.Code, w.Body.String())
	}
	if !cs.Get().Keys[0].DetailedMetrics {
		t.Fatal("expected detailed_metrics=true after enable")
	}

	w := httptest.NewRecorder()
	h.RequireAPI(h.UsersData).ServeHTTP(w, authedRequest(t, h, http.MethodGet, "/admin/users/data", nil))
	if !strings.Contains(w.Body.String(), `"detailed_metrics":true`) {
		t.Fatalf("users data missing detailed_metrics=true: %s", w.Body.String())
	}

	if w := post(map[string]any{"action": "update_detailed_metrics", "key_hash": kh, "detailed_metrics": false}); w.Code != http.StatusOK {
		t.Fatalf("disable detailed_metrics: %d %s", w.Code, w.Body.String())
	}
	if cs.Get().Keys[0].DetailedMetrics {
		t.Fatal("expected detailed_metrics=false after disable")
	}
}
