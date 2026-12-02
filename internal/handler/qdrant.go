package handler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"strings"
	"time"

	"go-llm-proxy/internal/api"
	"go-llm-proxy/internal/auth"
	"go-llm-proxy/internal/config"
	"go-llm-proxy/internal/httputil"
	"go-llm-proxy/internal/usage"
)

// QdrantHandler proxies requests to a Qdrant vector database with app isolation.
type QdrantHandler struct {
	config *config.ConfigStore
	client *http.Client
	usage  *usage.UsageLogger
}

// NewQdrantHandler creates a new Qdrant proxy handler.
func NewQdrantHandler(cs *config.ConfigStore, usage *usage.UsageLogger) *QdrantHandler {
	return &QdrantHandler{
		config: cs,
		client: httputil.NewHTTPClient(),
		usage:  usage,
	}
}

// Path patterns for app isolation. Any path accepted by isAllowedQdrantPath
// must match exactly one of these (or the bare-collection-name infoPattern
// used for the GET schema case), otherwise isolation isn't applied and the
// caller could reach a collection's contents as a different tenant.
var (
	putPointsPattern    = regexp.MustCompile(`^/collections/[^/]+/points$`)
	searchPattern       = regexp.MustCompile(`^/collections/[^/]+/points/(search|scroll|query|count)$`)
	deletePointsPattern = regexp.MustCompile(`^/collections/[^/]+/points/delete$`)
	getCollectionInfo   = regexp.MustCompile(`^/collections/[^/]+$`)
)

// isAllowedQdrantPath decides whether a (method, path) combination is
// permitted for an app-keyed client.
//
// The previous implementation proxied **every** path through to Qdrant
// after applying isolation only to a narrow allowlist of points-level
// routes. That meant app keys could create/delete collections, read
// snapshots, hit /cluster, etc. — capabilities that bypass the
// per-tenant filter entirely. Tenant A could list or destroy tenant B's
// collections.
//
// The fix is to flip the model to strict allowlist: only the operational,
// isolation-covered routes are accepted; everything else returns 403.
// Operators who need admin routes (schema migrations, snapshots, cluster
// health) should go straight to Qdrant with the backend API key, not
// through this proxy.
func isAllowedQdrantPath(method, path string) bool {
	switch method {
	case http.MethodGet:
		// Collection schema is safe to expose — it doesn't leak points.
		return getCollectionInfo.MatchString(path)
	case http.MethodPut:
		// Upsert points; isolation injects the caller's app name.
		return putPointsPattern.MatchString(path)
	case http.MethodPost:
		// Search / query / scroll / count / delete — all isolation-filtered.
		return searchPattern.MatchString(path) || deletePointsPattern.MatchString(path)
	}
	return false
}

func (h *QdrantHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	startTime := time.Now()

	cfg := h.config.Get()
	if cfg.Services.Qdrant == nil {
		httputil.WriteError(w, http.StatusNotFound, "qdrant service not configured")
		return
	}

	appKey := auth.AppKeyFromContext(r.Context())
	if appKey == nil {
		httputil.WriteError(w, http.StatusUnauthorized, "missing app key")
		return
	}

	// Strip /qdrant prefix and normalize to prevent path traversal.
	qdrantPath := path.Clean(strings.TrimPrefix(r.URL.Path, "/qdrant"))
	if qdrantPath == "." {
		qdrantPath = "/"
	}
	if strings.Contains(qdrantPath, "..") {
		httputil.WriteError(w, http.StatusBadRequest, "invalid path")
		return
	}

	// Strict allowlist: block admin/discovery routes (list collections,
	// snapshots, cluster, telemetry, /collections/{name} create+delete,
	// etc.). Only operational, isolation-filtered paths are accepted.
	if !isAllowedQdrantPath(r.Method, qdrantPath) {
		slog.Warn("qdrant: blocked non-allowlisted path",
			"app", appKey.Name, "method", r.Method, "path", qdrantPath)
		httputil.WriteError(w, http.StatusForbidden,
			"this path is not available via the proxy; only points-level operations are exposed to app keys")
		return
	}

	// Read request body if present.
	var body []byte
	var err error
	if r.Body != nil && r.Method != http.MethodGet && r.Method != http.MethodHead {
		bodyLimit := h.config.Get().RequestBodyLimit()
		r.Body = http.MaxBytesReader(w, r.Body, bodyLimit)
		body, err = io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			logBodyLimit(r, err, bodyLimit)
			httputil.WriteError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
	}

	// Apply app isolation transformations (fail-closed).
	body, err = h.applyIsolation(qdrantPath, r.Method, body, appKey.Name)
	if err != nil {
		slog.Warn("qdrant: rejected request failing isolation check", "app", appKey.Name, "path", qdrantPath, "error", err)
		httputil.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Build upstream URL.
	upstreamURL := strings.TrimRight(cfg.Services.Qdrant.Backend, "/") + qdrantPath
	if r.URL.RawQuery != "" {
		upstreamURL += "?" + r.URL.RawQuery
	}

	// Create upstream request.
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamURL, bytes.NewReader(body))
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to create upstream request")
		return
	}

	// Copy relevant headers.
	if ct := r.Header.Get("Content-Type"); ct != "" {
		upReq.Header.Set("Content-Type", ct)
	}
	upReq.Header.Set("Accept", "application/json")

	// Set Qdrant API key.
	if cfg.Services.Qdrant.APIKey != "" {
		upReq.Header.Set("api-key", cfg.Services.Qdrant.APIKey)
	}

	slog.Info("proxying qdrant request", "app", appKey.Name, "method", r.Method, "path", qdrantPath)

	// Execute request.
	resp, err := h.client.Do(upReq)
	if err != nil {
		if r.Context().Err() != nil {
			httputil.WriteError(w, http.StatusGatewayTimeout, "upstream request timed out")
			return
		}
		slog.Error("qdrant upstream request failed", "error", err, "app", appKey.Name)
		httputil.WriteError(w, http.StatusBadGateway, "upstream request failed")
		return
	}
	defer resp.Body.Close()

	// Copy response headers.
	for k, v := range resp.Header {
		if k == "Content-Type" || k == "Content-Length" || k == "X-Request-ID" {
			w.Header()[k] = v
		}
	}
	httputil.SetSecurityHeaders(w)

	// Read and forward response.
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, api.MaxResponseBodySize))
	if err != nil {
		slog.Error("failed to read qdrant response", "error", err)
		httputil.WriteError(w, http.StatusBadGateway, "failed to read upstream response")
		return
	}

	w.WriteHeader(resp.StatusCode)
	w.Write(respBody)

	logUsage(h.usage, usageLogInput{
		startTime: startTime, statusCode: resp.StatusCode,
		keyName: appKey.Name, keyHash: usage.HashKey(appKey.Key),
		model: "qdrant", endpoint: "/qdrant" + qdrantPath,
		requestBytes: int64(len(body)), responseBytes: int64(len(respBody)),
	})
}

// applyIsolation modifies request bodies to enforce app-level isolation.
// Returns an error (fail-closed) when an isolation-protected request cannot be
// parsed or uses an unsupported selector that would bypass tenant scoping.
func (h *QdrantHandler) applyIsolation(path, method string, body []byte, appName string) ([]byte, error) {
	// PUT /collections/{name}/points - inject app into payloads
	if method == http.MethodPut && putPointsPattern.MatchString(path) {
		return h.injectAppIntoPoints(body, appName)
	}

	// POST /collections/{name}/points/search|scroll|query|count - inject app filter
	if method == http.MethodPost && searchPattern.MatchString(path) {
		return h.injectAppFilter(body, appName, false)
	}

	// POST /collections/{name}/points/delete - require filter-only delete with app filter
	if method == http.MethodPost && deletePointsPattern.MatchString(path) {
		return h.injectAppFilter(body, appName, true)
	}

	return body, nil
}

// injectAppIntoPoints adds "app" field to each point's payload (supporting both
// the standard "points" array and Qdrant's columnar "batch" upsert format).
func (h *QdrantHandler) injectAppIntoPoints(body []byte, appName string) ([]byte, error) {
	if len(body) == 0 {
		return nil, fmt.Errorf("empty points request body")
	}
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("invalid JSON in points request")
	}

	if rawPoints, hasPoints := req["points"]; hasPoints {
		points, ok := rawPoints.([]any)
		if !ok {
			return nil, fmt.Errorf("points field must be an array")
		}
		for _, p := range points {
			point, ok := p.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("each point must be an object")
			}
			payload, ok := point["payload"].(map[string]any)
			if !ok {
				payload = make(map[string]any)
				point["payload"] = payload
			}
			payload["app"] = appName
		}
		newBody, err := json.Marshal(req)
		if err != nil {
			return nil, fmt.Errorf("failed to serialize isolated points request")
		}
		slog.Debug("qdrant: injected app into points", "app", appName, "count", len(points))
		return newBody, nil
	}

	if rawBatch, hasBatch := req["batch"]; hasBatch {
		batch, ok := rawBatch.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("batch field must be an object")
		}
		ids, ok := batch["ids"].([]any)
		if !ok {
			return nil, fmt.Errorf("batch.ids must be an array")
		}
		var payloads []any
		if rawPayloads, exists := batch["payloads"]; exists && rawPayloads != nil {
			pSlice, ok := rawPayloads.([]any)
			if !ok || len(pSlice) != len(ids) {
				return nil, fmt.Errorf("batch.payloads must be an array matching batch.ids length")
			}
			payloads = pSlice
		} else {
			payloads = make([]any, len(ids))
		}
		for i := range ids {
			payload, ok := payloads[i].(map[string]any)
			if !ok {
				payload = make(map[string]any)
				payloads[i] = payload
			}
			payload["app"] = appName
		}
		batch["payloads"] = payloads
		newBody, err := json.Marshal(req)
		if err != nil {
			return nil, fmt.Errorf("failed to serialize isolated batch request")
		}
		slog.Debug("qdrant: injected app into batch", "app", appName, "count", len(ids))
		return newBody, nil
	}

	return nil, fmt.Errorf("points upsert must contain a points array or batch object")
}

// injectAppFilter adds a filter clause to restrict operations to the app's data.
// When isDelete is true, raw ID-based deletion ("points") is rejected so tenants
// cannot delete another app's points by ID. Nested "prefetch" stages are also
// scoped recursively.
func (h *QdrantHandler) injectAppFilter(body []byte, appName string, isDelete bool) ([]byte, error) {
	if len(body) == 0 {
		body = []byte("{}")
	}
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("invalid JSON in qdrant request")
	}

	if isDelete {
		if _, hasIDs := req["points"]; hasIDs {
			return nil, fmt.Errorf("delete by point IDs is not allowed; use a filter instead")
		}
	}

	addAppFilterToObject(req, appName)
	if prefetch, exists := req["prefetch"]; exists && prefetch != nil {
		if err := injectAppFilterIntoPrefetch(prefetch, appName); err != nil {
			return nil, err
		}
	}

	newBody, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize isolated qdrant request")
	}

	slog.Debug("qdrant: injected app filter", "app", appName)
	return newBody, nil
}

func addAppFilterToObject(obj map[string]any, appName string) {
	appFilter := map[string]any{
		"key": "app",
		"match": map[string]any{
			"value": appName,
		},
	}
	filter, exists := obj["filter"].(map[string]any)
	if !exists {
		obj["filter"] = map[string]any{
			"must": []any{appFilter},
		}
		return
	}
	must, ok := filter["must"].([]any)
	if !ok {
		must = []any{}
	}
	must = append(must, appFilter)
	filter["must"] = must
}

func injectAppFilterIntoPrefetch(prefetch any, appName string) error {
	switch p := prefetch.(type) {
	case map[string]any:
		addAppFilterToObject(p, appName)
		if nested, exists := p["prefetch"]; exists && nested != nil {
			return injectAppFilterIntoPrefetch(nested, appName)
		}
		return nil
	case []any:
		for _, item := range p {
			m, ok := item.(map[string]any)
			if !ok {
				return fmt.Errorf("prefetch entries must be objects")
			}
			addAppFilterToObject(m, appName)
			if nested, exists := m["prefetch"]; exists && nested != nil {
				if err := injectAppFilterIntoPrefetch(nested, appName); err != nil {
					return err
				}
			}
		}
		return nil
	default:
		return fmt.Errorf("prefetch must be an object or array of objects")
	}
}
