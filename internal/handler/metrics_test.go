package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go-llm-proxy/internal/config"
	"go-llm-proxy/internal/metrics"
)

func TestMetricsHandlerScopesAndDetailedFlag(t *testing.T) {
	// Fake upstream Flare server exposing /metrics.
	flare := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("# HELP flare_kv_codec_active Active.\n# TYPE flare_kv_codec_active gauge\nflare_kv_codec_active{replica=\"a\"} 1\n"))
	}))
	defer flare.Close()

	// Fake eidonix-connect hub catalog.
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"sites":[{"name":"mre-auburn-hills","online":true,"sessions":[{"instance":"i1","version":"0.7.0"}],"services":[{"name":"glm","kind":"http","healthy":true,"in_flight":2,"max_concurrent_requests":64}]}]}`))
	}))
	defer hub.Close()

	yamlCfg := fmt.Sprintf(`listen: ":8080"
connect:
  url: %q
models:
  - name: GLM-5.3-Flash
    backend: %q
    metrics_path: /metrics
  - name: DeepSeek-V4.1
    backend: http://127.0.0.1:19999/v1
keys:
  - key: sk-tenant-only
    name: Shakudo Kaji
    models: [GLM-5.3-Flash]
  - key: sk-ops-detailed
    name: Ops Monitor
    detailed_metrics: true
`, hub.URL, flare.URL+"/v1")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cs, err := config.NewConfigStore(cfgPath)
	if err != nil {
		t.Fatalf("NewConfigStore: %v", err)
	}
	mc := metrics.NewCollector()
	mc.Observe(metrics.Observation{
		KeyHash:      config.KeyHash("sk-tenant-only"),
		Model:        "GLM-5.3-Flash",
		Endpoint:     "/v1/chat/completions",
		Backend:      flare.URL + "/v1",
		StatusCode:   200,
		InputTokens:  500,
		OutputTokens: 100,
		DurationMS:   250,
	})
	mc.Observe(metrics.Observation{
		KeyHash:      config.KeyHash("sk-ops-detailed"),
		Model:        "DeepSeek-V4.1",
		Endpoint:     "/v1/chat/completions",
		Backend:      "http://127.0.0.1:19999/v1",
		StatusCode:   200,
		InputTokens:  9000,
		OutputTokens: 1000,
		DurationMS:   1000,
	})

	h := NewMetricsHandler(cs, mc, nil, nil)

	// 1. Unauthenticated request is rejected with 401.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", w.Code)
	}

	// 2. Tenant key gets strictly key-scoped Prometheus metrics for its allowed model only.
	req := httptest.NewRequest(http.MethodGet, "/v1/metrics", nil)
	req.Header.Set("Authorization", "Bearer sk-tenant-only")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("tenant status = %d: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Fatalf("unexpected Content-Type %q", ct)
	}
	body := w.Body.String()
	if !strings.Contains(body, `llm_proxy_tokens_total{model="GLM-5.3-Flash",direction="input"} 500`) {
		t.Fatalf("missing tenant tokens:\n%s", body)
	}
	for _, forbid := range []string{"DeepSeek-V4.1", "flare_kv_codec_active", "llm_proxy_connect_", "llm_proxy_backend_", flare.URL} {
		if strings.Contains(body, forbid) {
			t.Fatalf("tenant metrics leaked %q:\n%s", forbid, body)
		}
	}

	// 3. Detailed key gets aggregate, per-backend, connector hub, AND Flare upstream metrics.
	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer sk-ops-detailed")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("detailed status = %d: %s", w.Code, w.Body.String())
	}
	body = w.Body.String()
	for _, want := range []string{
		`llm_proxy_aggregate_tokens_total{model="GLM-5.3-Flash",direction="input"} 500`,
		`llm_proxy_aggregate_tokens_total{model="DeepSeek-V4.1",direction="input"} 9000`,
		`llm_proxy_connect_site_online{site="mre-auburn-hills"} 1`,
		`llm_proxy_connect_service_in_flight{site="mre-auburn-hills",service="glm"} 2`,
		`flare_kv_codec_active{replica="a",model="GLM-5.3-Flash"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("detailed metrics missing %q:\n%s", want, body)
		}
	}

	// 4. JSON format negotiation works via ?format=json.
	req = httptest.NewRequest(http.MethodGet, "/v1/metrics?format=json", nil)
	req.Header.Set("Authorization", "Bearer sk-ops-detailed")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("json status = %d", w.Code)
	}
	var snap metrics.Snapshot
	if err := json.Unmarshal(w.Body.Bytes(), &snap); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, w.Body.String())
	}
	if snap.Scope != "detailed" || len(snap.ConnectHub) != 1 || len(snap.UpstreamRaw) != 1 {
		t.Fatalf("unexpected json snapshot: %+v", snap)
	}
}

func TestMetricsTargetURL(t *testing.T) {
	cases := [][3]string{
		{"connect://mre-auburn-hills/glm/v1", "/metrics", "connect://mre-auburn-hills/glm/metrics"},
		{"connect://eidonix-woodcrest/cn4/v1/", "/metrics", "connect://eidonix-woodcrest/cn4/metrics"},
		{"http://10.200.10.146:8000/v1", "/metrics", "http://10.200.10.146:8000/metrics"},
		{"https://gpu.example.com:8443/v1/", "/metrics", "https://gpu.example.com:8443/metrics"},
	}
	for _, tc := range cases {
		if got := metricsTargetURL(tc[0], tc[1]); got != tc[2] {
			t.Errorf("metricsTargetURL(%q, %q) = %q, want %q", tc[0], tc[1], got, tc[2])
		}
	}
}
