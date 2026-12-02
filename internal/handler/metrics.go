package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"go-llm-proxy/internal/auth"
	"go-llm-proxy/internal/config"
	"go-llm-proxy/internal/httputil"
	"go-llm-proxy/internal/lb"
	"go-llm-proxy/internal/metrics"
)

const (
	metricsCacheTTL        = 5 * time.Second
	upstreamMetricsTimeout = 2 * time.Second
	maxUpstreamMetricsSize = 2 << 20 // 2 MiB per backend
)

// MetricsHandler serves GET /metrics and GET /v1/metrics in standard
// Prometheus Exposition Format 0.0.4 (or JSON via ?format=json / Accept:
// application/json).
//
// Access control:
//   - Valid API key (Authorization: Bearer or x-api-key): returns strictly
//     key-scoped metrics for that key's own traffic and allowed models.
//   - API key with detailed_metrics: true, or an authenticated /admin session
//     cookie: also includes aggregate proxy totals, per-backend health/breaker
//     and latency stats, eidonix-connect hub telemetry, and upstream engine
//     Prometheus metrics (e.g. Flare/vLLM) for allowed models with metrics_path.
type MetricsHandler struct {
	cs        *config.ConfigStore
	collector *metrics.Collector
	health    *config.HealthStore
	sessions  *SessionStore
	client    *http.Client

	cacheMu     sync.Mutex
	hubCachedAt time.Time
	hubSites    []metrics.ConnectSiteInfo
	upCache     map[string]cachedUpstreamMetrics
}

type cachedUpstreamMetrics struct {
	fetchedAt time.Time
	body      string
}

// NewMetricsHandler constructs a MetricsHandler. sessions may be nil when the
// admin UI is disabled.
func NewMetricsHandler(cs *config.ConfigStore, collector *metrics.Collector, health *config.HealthStore, sessions *SessionStore) *MetricsHandler {
	return &MetricsHandler{
		cs:        cs,
		collector: collector,
		health:    health,
		sessions:  sessions,
		client:    httputil.NewHTTPClient(),
		upCache:   make(map[string]cachedUpstreamMetrics),
	}
}

func (h *MetricsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httputil.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	cfg := h.cs.Get()
	var (
		key      *config.KeyConfig
		keyHash  string
		keyName  string
		detailed bool
	)

	// 1. Check API key first (Authorization: Bearer or x-api-key).
	if rawKey := extractAPIKey(r); rawKey != "" {
		matched := auth.MatchKey(cfg, rawKey)
		if matched == nil {
			httputil.WriteError(w, http.StatusUnauthorized, "invalid api key")
			return
		}
		key = matched
		keyHash = config.KeyHash(matched.Key)
		keyName = matched.Name
		detailed = matched.DetailedMetrics
	} else if h.sessions != nil && hasValidSessionCookie(r, h.sessions, scopeAdmin) {
		// 2. Authenticated admin browser session gets full detailed view.
		detailed = true
	} else if len(cfg.Keys) == 0 {
		// 3. Keyless mode (local/dev deployments with no keys configured).
		detailed = true
	} else {
		httputil.WriteError(w, http.StatusUnauthorized, "missing api key")
		return
	}

	models := h.visibleModels(cfg, key, detailed)

	input := metrics.SnapshotInput{
		KeyHash:  keyHash,
		KeyName:  keyName,
		Detailed: detailed,
		Models:   models,
	}

	if detailed {
		input.ConnectSites = h.fetchConnectSites(r.Context(), cfg)
		input.UpstreamMetrics = h.fetchUpstreamMetrics(r.Context(), cfg, key)
	}

	w.Header().Set("Cache-Control", "no-store")
	if wantsJSONMetrics(r) {
		snap := h.collector.BuildSnapshot(input)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_ = json.NewEncoder(w).Encode(snap)
		return
	}

	body := h.collector.RenderPrometheus(input)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.WriteString(w, body)
}

func extractAPIKey(r *http.Request) string {
	if authHeader := r.Header.Get("Authorization"); authHeader != "" {
		if strings.HasPrefix(authHeader, "Bearer ") {
			return strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
		}
	}
	if xk := strings.TrimSpace(r.Header.Get("x-api-key")); xk != "" {
		return xk
	}
	return ""
}

func wantsJSONMetrics(r *http.Request) bool {
	if strings.EqualFold(r.URL.Query().Get("format"), "json") {
		return true
	}
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "application/json") && !strings.Contains(accept, "text/plain")
}

func (h *MetricsHandler) visibleModels(cfg *config.Config, key *config.KeyConfig, detailed bool) []metrics.ModelInfo {
	out := make([]metrics.ModelInfo, 0, len(cfg.Models))
	for i := range cfg.Models {
		m := &cfg.Models[i]
		if key != nil && !auth.KeyAllowsModel(key, m.Name) {
			continue
		}
		backends := cfg.EffectiveBackends(m)
		available := false
		var beInfos []metrics.BackendInfo
		if detailed {
			beInfos = make([]metrics.BackendInfo, 0, len(backends))
		}
		for _, b := range backends {
			if b.Disabled {
				continue
			}
			st := lb.Status(b.URL)
			healthy := !st.ProbeDown && st.Breaker != "open"
			if healthy {
				available = true
			}
			if detailed {
				beInfos = append(beInfos, metrics.BackendInfo{
					URL:         b.URL,
					Healthy:     healthy,
					Breaker:     st.Breaker,
					InFlight:    st.Inflight,
					ConsecFails: st.ConsecFails,
				})
			}
		}
		// Fallback to HealthStore for single-backend/Bedrock models if no probe marked down.
		if !available && len(backends) == 0 && h.health != nil {
			if st, ok := h.health.GetStatusForModel(m.Name); ok {
				available = st.Online
			}
		}
		out = append(out, metrics.ModelInfo{
			Name:      m.Name,
			Available: available,
			Backends:  beInfos,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (h *MetricsHandler) fetchConnectSites(ctx context.Context, cfg *config.Config) []metrics.ConnectSiteInfo {
	if !usesConnect(cfg) {
		return nil
	}
	h.cacheMu.Lock()
	if time.Since(h.hubCachedAt) < metricsCacheTTL && h.hubSites != nil {
		cached := append([]metrics.ConnectSiteInfo(nil), h.hubSites...)
		h.cacheMu.Unlock()
		return cached
	}
	h.cacheMu.Unlock()

	hubURL, application := cfg.ConnectSettings()
	fctx, cancel := context.WithTimeout(ctx, upstreamMetricsTimeout)
	defer cancel()
	cat, err := config.FetchHubCatalog(fctx, h.client, hubURL, application, "")
	if err != nil || cat == nil {
		return nil
	}

	sites := make([]metrics.ConnectSiteInfo, 0, len(cat.Sites))
	for _, s := range cat.Sites {
		svcs := make([]metrics.ConnectServiceInfo, 0, len(s.Services))
		for _, svc := range s.Services {
			svcs = append(svcs, metrics.ConnectServiceInfo{
				Name:          svc.Name,
				Kind:          svc.Kind,
				Healthy:       svc.Healthy,
				InFlight:      svc.InFlight,
				MaxConcurrent: svc.MaxConcurrentRequests,
			})
		}
		sites = append(sites, metrics.ConnectSiteInfo{
			Name:     s.Name,
			Online:   s.Online,
			Sessions: len(s.Sessions),
			Services: svcs,
		})
	}

	h.cacheMu.Lock()
	h.hubCachedAt = time.Now()
	h.hubSites = sites
	h.cacheMu.Unlock()
	return sites
}

type upstreamTarget struct {
	model   config.ModelConfig
	backend config.BackendConfig
	url     string
}

func (h *MetricsHandler) fetchUpstreamMetrics(ctx context.Context, cfg *config.Config, key *config.KeyConfig) []metrics.UpstreamMetrics {
	var targets []upstreamTarget
	for i := range cfg.Models {
		m := &cfg.Models[i]
		if m.MetricsPath == "" {
			continue
		}
		if key != nil && !auth.KeyAllowsModel(key, m.Name) {
			continue
		}
		for _, b := range cfg.EffectiveBackends(m) {
			if b.Disabled || b.URL == "" {
				continue
			}
			u := metricsTargetURL(b.URL, m.MetricsPath)
			if u == "" {
				continue
			}
			view := *m
			view.Backend = b.URL
			view.APIKey = b.APIKey
			targets = append(targets, upstreamTarget{model: view, backend: b, url: u})
		}
	}
	if len(targets) == 0 {
		return nil
	}

	results := make([]metrics.UpstreamMetrics, len(targets))
	var wg sync.WaitGroup
	for idx, t := range targets {
		wg.Add(1)
		go func(i int, tgt upstreamTarget) {
			defer wg.Done()
			body := h.fetchOneUpstreamMetrics(ctx, tgt)
			if body != "" {
				results[i] = metrics.UpstreamMetrics{
					Model:   tgt.model.Name,
					Backend: tgt.backend.URL,
					Body:    body,
				}
			}
		}(idx, t)
	}
	wg.Wait()

	out := make([]metrics.UpstreamMetrics, 0, len(targets))
	for _, r := range results {
		if r.Body != "" {
			out = append(out, r)
		}
	}
	return out
}

func (h *MetricsHandler) fetchOneUpstreamMetrics(ctx context.Context, tgt upstreamTarget) string {
	cacheKey := tgt.model.Name + "|" + tgt.url
	h.cacheMu.Lock()
	if c, ok := h.upCache[cacheKey]; ok && time.Since(c.fetchedAt) < metricsCacheTTL {
		h.cacheMu.Unlock()
		return c.body
	}
	h.cacheMu.Unlock()

	fctx, cancel := context.WithTimeout(ctx, upstreamMetricsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(fctx, http.MethodGet, tgt.url, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Accept", "text/plain; version=0.0.4, text/plain, */*")
	config.ApplyUpstreamAuthHeaders(req, tgt.model)

	resp, err := h.client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamMetricsSize))
	if err != nil || len(raw) == 0 {
		return ""
	}
	body := string(raw)

	h.cacheMu.Lock()
	h.upCache[cacheKey] = cachedUpstreamMetrics{fetchedAt: time.Now(), body: body}
	h.cacheMu.Unlock()
	return body
}

// metricsTargetURL derives the upstream Prometheus scrape URL from a backend's
// configured inference base URL and metrics_path (e.g. "/metrics").
//
// Examples:
//   - "connect://mre-auburn-hills/glm/v1" + "/metrics" -> "connect://mre-auburn-hills/glm/metrics"
//   - "http://10.200.10.146:8000/v1"      + "/metrics" -> "http://10.200.10.146:8000/metrics"
func metricsTargetURL(backendURL, metricsPath string) string {
	if !strings.HasPrefix(metricsPath, "/") {
		metricsPath = "/" + metricsPath
	}
	if httputil.IsConnectURL(backendURL) {
		u, err := url.Parse(backendURL)
		if err != nil || u.Host == "" {
			return ""
		}
		// Path is "/<service>" or "/<service>/v1..." — keep "/<service>".
		trimmed := strings.TrimPrefix(u.Path, "/")
		service, _, _ := strings.Cut(trimmed, "/")
		if service == "" {
			return ""
		}
		return "connect://" + u.Host + "/" + service + metricsPath
	}
	base := strings.TrimRight(backendURL, "/")
	base = strings.TrimSuffix(base, "/v1")
	return base + metricsPath
}
