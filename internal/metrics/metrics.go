// Package metrics collects in-memory request, token, latency, and in-flight
// telemetry for go-llm-proxy and renders Prometheus 0.0.4 text exposition as
// well as structured JSON snapshots.
//
// Two scopes are supported:
//   - Key-scoped (default): strictly filtered to the calling API key's own
//     traffic and allowed models, exposing no backend URLs or other keys' data.
//   - Detailed (opt-in per API key via detailed_metrics: true, or admin):
//     adds proxy-wide aggregates, per-backend health/breaker/latency metrics,
//     eidonix-connect hub telemetry, and upstream engine Prometheus metrics
//     (e.g. Flare/vLLM) with model and backend labels attached.
package metrics

import (
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DurationBuckets are standard Prometheus latency histogram upper bounds (seconds).
var DurationBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

// Observation captures one completed request.
type Observation struct {
	KeyHash      string
	Model        string
	Endpoint     string
	Backend      string
	StatusCode   int
	InputTokens  int64
	OutputTokens int64
	DurationMS   int64
}

type reqKey struct {
	model       string
	endpoint    string
	statusClass string
}

type backendReqKey struct {
	model       string
	backend     string
	statusClass string
}

type backendModelKey struct {
	model   string
	backend string
}

type histogram struct {
	buckets [10]uint64 // matches len(DurationBuckets)
	count   uint64
	sumSec  float64
}

func (h *histogram) observe(sec float64) {
	if sec < 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
		sec = 0
	}
	h.count++
	h.sumSec += sec
	for i, bound := range DurationBuckets {
		if sec <= bound {
			h.buckets[i]++
		}
	}
}

func (h *histogram) clone() histogram { return *h }

type keyStats struct {
	requests     map[reqKey]uint64
	inputTokens  map[string]uint64
	outputTokens map[string]uint64
	successByMod map[string]uint64
	duration     map[string]*histogram
	inFlight     map[string]int64
}

func newKeyStats() *keyStats {
	return &keyStats{
		requests:     make(map[reqKey]uint64),
		inputTokens:  make(map[string]uint64),
		outputTokens: make(map[string]uint64),
		successByMod: make(map[string]uint64),
		duration:     make(map[string]*histogram),
		inFlight:     make(map[string]int64),
	}
}

// Collector is a thread-safe in-memory metrics store.
type Collector struct {
	started time.Time

	mu            sync.RWMutex
	byKey         map[string]*keyStats
	agg           *keyStats
	backendReqs   map[backendReqKey]uint64
	backendDur    map[backendModelKey]*histogram
}

// NewCollector creates an empty Collector anchored at time.Now().
func NewCollector() *Collector {
	return &Collector{
		started:     time.Now(),
		byKey:       make(map[string]*keyStats),
		agg:         newKeyStats(),
		backendReqs: make(map[backendReqKey]uint64),
		backendDur:  make(map[backendModelKey]*histogram),
	}
}

// StatusClass buckets an HTTP status code into 2xx, 3xx, 4xx, 5xx, or other.
func StatusClass(code int) string {
	switch {
	case code >= 200 && code < 300:
		return "2xx"
	case code >= 300 && code < 400:
		return "3xx"
	case code >= 400 && code < 500:
		return "4xx"
	case code >= 500 && code < 600:
		return "5xx"
	default:
		return "other"
	}
}

// SanitizeBackend strips userinfo, query parameters, and fragments from a
// backend URL so secrets embedded in URLs never appear in metrics labels.
func SanitizeBackend(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// TrackInFlight increments live in-flight gauges for (keyHash, model) and
// aggregate (model), returning an idempotent release function.
func (c *Collector) TrackInFlight(keyHash, model string) func() {
	if c == nil || model == "" {
		return func() {}
	}
	c.mu.Lock()
	c.agg.inFlight[model]++
	if keyHash != "" {
		ks := c.keyLocked(keyHash)
		ks.inFlight[model]++
	}
	c.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			if c.agg.inFlight[model] > 0 {
				c.agg.inFlight[model]--
			}
			if keyHash != "" {
				if ks, ok := c.byKey[keyHash]; ok && ks.inFlight[model] > 0 {
					ks.inFlight[model]--
				}
			}
			c.mu.Unlock()
		})
	}
}

// Observe records a completed request.
func (c *Collector) Observe(obs Observation) {
	if c == nil {
		return
	}
	model := obs.Model
	if model == "" {
		model = "unknown"
	}
	endpoint := obs.Endpoint
	if endpoint == "" {
		endpoint = "unknown"
	}
	sc := StatusClass(obs.StatusCode)
	durSec := float64(obs.DurationMS) / 1000.0
	if durSec < 0 {
		durSec = 0
	}
	inTok := uint64(max(obs.InputTokens, 0))
	outTok := uint64(max(obs.OutputTokens, 0))
	backend := SanitizeBackend(obs.Backend)

	c.mu.Lock()
	defer c.mu.Unlock()

	recordStats(c.agg, model, endpoint, sc, inTok, outTok, durSec)
	if obs.KeyHash != "" {
		recordStats(c.keyLocked(obs.KeyHash), model, endpoint, sc, inTok, outTok, durSec)
	}
	if backend != "" {
		c.backendReqs[backendReqKey{model: model, backend: backend, statusClass: sc}]++
		bmk := backendModelKey{model: model, backend: backend}
		h, ok := c.backendDur[bmk]
		if !ok {
			h = &histogram{}
			c.backendDur[bmk] = h
		}
		h.observe(durSec)
	}
}

func (c *Collector) keyLocked(keyHash string) *keyStats {
	ks, ok := c.byKey[keyHash]
	if !ok {
		ks = newKeyStats()
		c.byKey[keyHash] = ks
	}
	return ks
}

func recordStats(ks *keyStats, model, endpoint, sc string, inTok, outTok uint64, durSec float64) {
	ks.requests[reqKey{model: model, endpoint: endpoint, statusClass: sc}]++
	if sc == "2xx" {
		ks.successByMod[model]++
	}
	if inTok > 0 {
		ks.inputTokens[model] += inTok
	}
	if outTok > 0 {
		ks.outputTokens[model] += outTok
	}
	h, ok := ks.duration[model]
	if !ok {
		h = &histogram{}
		ks.duration[model] = h
	}
	h.observe(durSec)
}

// ModelInfo describes one configured model visible to the caller.
type ModelInfo struct {
	Name      string
	Available bool
	Backends  []BackendInfo
}

// BackendInfo describes live state of one backend replica (detailed scope only).
type BackendInfo struct {
	URL         string
	Healthy     bool
	Breaker     string // closed | half-open | open
	InFlight    int64
	ConsecFails int
}

// ConnectSiteInfo captures live telemetry from the eidonix-connect hub (detailed scope only).
type ConnectSiteInfo struct {
	Name     string
	Online   bool
	Sessions int
	Services []ConnectServiceInfo
}

// ConnectServiceInfo captures one service exposed by a connected remote site.
type ConnectServiceInfo struct {
	Name          string
	Kind          string
	Healthy       bool
	InFlight      int
	MaxConcurrent int
}

// UpstreamMetrics holds raw Prometheus exposition text scraped from one upstream
// inference engine (e.g. Flare or vLLM) for a model/backend pair.
type UpstreamMetrics struct {
	Model   string
	Backend string
	Body    string
}

// SnapshotInput holds all caller-scoped metadata needed to render /metrics.
type SnapshotInput struct {
	KeyHash         string // empty for admin-cookie-only sessions
	KeyName         string
	Detailed        bool
	Models          []ModelInfo // already filtered to caller's allowed models
	ConnectSites    []ConnectSiteInfo
	UpstreamMetrics []UpstreamMetrics
}

// Snapshot is the structured representation used for JSON rendering and testing.
type Snapshot struct {
	Scope       string                   `json:"scope"` // "key" or "detailed"
	UptimeSec   float64                  `json:"uptime_seconds,omitempty"`
	Models      []ModelSnapshot          `json:"models"`
	Aggregate   *AggregateSnapshot       `json:"aggregate,omitempty"`
	Backends    []BackendSnapshot        `json:"backends,omitempty"`
	ConnectHub  []ConnectSiteSnapshot    `json:"connect_hub,omitempty"`
	UpstreamRaw map[string]string        `json:"upstream_metrics,omitempty"`
}

// ModelSnapshot is key-scoped telemetry for one allowed model.
type ModelSnapshot struct {
	Name          string            `json:"name"`
	Available     bool              `json:"available"`
	InFlight      int64             `json:"in_flight"`
	Requests      map[string]uint64 `json:"requests"` // "<endpoint>:<status_class>" -> count
	SuccessTotal  uint64            `json:"success_total"`
	InputTokens   uint64            `json:"input_tokens"`
	OutputTokens  uint64            `json:"output_tokens"`
	DurationCount uint64            `json:"duration_count"`
	DurationSumS  float64           `json:"duration_sum_seconds"`
}

// AggregateSnapshot holds proxy-wide totals across all keys (detailed scope only).
type AggregateSnapshot struct {
	Models []ModelSnapshot `json:"models"`
}

// BackendSnapshot holds live and cumulative telemetry for one (model, backend).
type BackendSnapshot struct {
	Model         string            `json:"model"`
	Backend       string            `json:"backend"`
	Healthy       bool              `json:"healthy"`
	Breaker       string            `json:"breaker"`
	InFlight      int64             `json:"in_flight"`
	Requests      map[string]uint64 `json:"requests"` // "<status_class>" -> count
	DurationCount uint64            `json:"duration_count"`
	DurationSumS  float64           `json:"duration_sum_seconds"`
}

// ConnectSiteSnapshot is the JSON view of one remote connector site.
type ConnectSiteSnapshot struct {
	Name     string                   `json:"name"`
	Online   bool                     `json:"online"`
	Sessions int                      `json:"sessions"`
	Services []ConnectServiceSnapshot `json:"services"`
}

// ConnectServiceSnapshot is the JSON view of one service on a connector site.
type ConnectServiceSnapshot struct {
	Name          string  `json:"name"`
	Kind          string  `json:"kind"`
	Healthy       bool    `json:"healthy"`
	InFlight      int     `json:"in_flight"`
	MaxConcurrent int     `json:"max_concurrent"`
	Utilization   float64 `json:"utilization_ratio"`
}

// BuildSnapshot produces a consistent point-in-time Snapshot for JSON responses.
func (c *Collector) BuildSnapshot(in SnapshotInput) Snapshot {
	allowed := make(map[string]bool, len(in.Models))
	for _, m := range in.Models {
		allowed[m.Name] = true
	}

	c.mu.RLock()
	defer c.mu.RUnlock()

	snap := Snapshot{
		Scope:  "key",
		Models: make([]ModelSnapshot, 0, len(in.Models)),
	}
	if in.Detailed {
		snap.Scope = "detailed"
		snap.UptimeSec = time.Since(c.started).Seconds()
	}

	var ks *keyStats
	if in.KeyHash != "" {
		ks = c.byKey[in.KeyHash]
	}

	for _, m := range in.Models {
		snap.Models = append(snap.Models, buildModelSnapshot(m.Name, m.Available, ks))
	}

	if !in.Detailed {
		return snap
	}

	aggModels := make([]ModelSnapshot, 0, len(in.Models))
	for _, m := range in.Models {
		aggModels = append(aggModels, buildModelSnapshot(m.Name, m.Available, c.agg))
	}
	snap.Aggregate = &AggregateSnapshot{Models: aggModels}

	for _, m := range in.Models {
		for _, b := range m.Backends {
			sb := SanitizeBackend(b.URL)
			bs := BackendSnapshot{
				Model:    m.Name,
				Backend:  sb,
				Healthy:  b.Healthy,
				Breaker:  b.Breaker,
				InFlight: b.InFlight,
				Requests: map[string]uint64{},
			}
			for k, v := range c.backendReqs {
				if k.model == m.Name && k.backend == sb {
					bs.Requests[k.statusClass] = v
				}
			}
			if h, ok := c.backendDur[backendModelKey{model: m.Name, backend: sb}]; ok {
				bs.DurationCount = h.count
				bs.DurationSumS = h.sumSec
			}
			snap.Backends = append(snap.Backends, bs)
		}
	}

	for _, site := range in.ConnectSites {
		cs := ConnectSiteSnapshot{
			Name:     site.Name,
			Online:   site.Online,
			Sessions: site.Sessions,
			Services: make([]ConnectServiceSnapshot, 0, len(site.Services)),
		}
		for _, svc := range site.Services {
			util := 0.0
			if svc.MaxConcurrent > 0 {
				util = float64(svc.InFlight) / float64(svc.MaxConcurrent)
			}
			cs.Services = append(cs.Services, ConnectServiceSnapshot{
				Name:          svc.Name,
				Kind:          svc.Kind,
				Healthy:       svc.Healthy,
				InFlight:      svc.InFlight,
				MaxConcurrent: svc.MaxConcurrent,
				Utilization:   util,
			})
		}
		snap.ConnectHub = append(snap.ConnectHub, cs)
	}

	if len(in.UpstreamMetrics) > 0 {
		snap.UpstreamRaw = make(map[string]string, len(in.UpstreamMetrics))
		for _, um := range in.UpstreamMetrics {
			if !allowed[um.Model] {
				continue
			}
			snap.UpstreamRaw[um.Model+"@"+SanitizeBackend(um.Backend)] = um.Body
		}
	}

	return snap
}

func buildModelSnapshot(name string, available bool, ks *keyStats) ModelSnapshot {
	ms := ModelSnapshot{
		Name:      name,
		Available: available,
		Requests:  map[string]uint64{},
	}
	if ks == nil {
		return ms
	}
	ms.InFlight = ks.inFlight[name]
	ms.SuccessTotal = ks.successByMod[name]
	ms.InputTokens = ks.inputTokens[name]
	ms.OutputTokens = ks.outputTokens[name]
	for k, v := range ks.requests {
		if k.model == name {
			ms.Requests[k.endpoint+":"+k.statusClass] = v
		}
	}
	if h, ok := ks.duration[name]; ok {
		ms.DurationCount = h.count
		ms.DurationSumS = h.sumSec
	}
	return ms
}

// RenderPrometheus formats metrics in standard Prometheus Exposition Format 0.0.4.
func (c *Collector) RenderPrometheus(in SnapshotInput) string {
	allowed := make(map[string]bool, len(in.Models))
	models := append([]ModelInfo(nil), in.Models...)
	sort.Slice(models, func(i, j int) bool { return models[i].Name < models[j].Name })
	for _, m := range models {
		allowed[m.Name] = true
	}

	c.mu.RLock()
	var ks *keyStats
	if in.KeyHash != "" {
		ks = c.byKey[in.KeyHash]
	}

	// Copy the data we need under the read lock so rendering does zero locking.
	keyReq := copyReqMap(ks, allowed)
	keyInTok := copyUintMap(ks, func(s *keyStats) map[string]uint64 { return s.inputTokens }, allowed)
	keyOutTok := copyUintMap(ks, func(s *keyStats) map[string]uint64 { return s.outputTokens }, allowed)
	keySuccess := copyUintMap(ks, func(s *keyStats) map[string]uint64 { return s.successByMod }, allowed)
	keyInFlight := copyIntMap(ks, allowed)
	keyDur := copyHistMap(ks, allowed)

	var (
		aggReq      map[reqKey]uint64
		aggInTok    map[string]uint64
		aggOutTok   map[string]uint64
		aggInFlight map[string]int64
		aggDur      map[string]histogram
		beReq       map[backendReqKey]uint64
		beDur       map[backendModelKey]histogram
		uptimeSec   float64
	)
	if in.Detailed {
		uptimeSec = time.Since(c.started).Seconds()
		aggReq = copyReqMap(c.agg, allowed)
		aggInTok = copyUintMap(c.agg, func(s *keyStats) map[string]uint64 { return s.inputTokens }, allowed)
		aggOutTok = copyUintMap(c.agg, func(s *keyStats) map[string]uint64 { return s.outputTokens }, allowed)
		aggInFlight = copyIntMap(c.agg, allowed)
		aggDur = copyHistMap(c.agg, allowed)
		beReq = make(map[backendReqKey]uint64)
		for k, v := range c.backendReqs {
			if allowed[k.model] {
				beReq[k] = v
			}
		}
		beDur = make(map[backendModelKey]histogram)
		for k, h := range c.backendDur {
			if allowed[k.model] {
				beDur[k] = h.clone()
			}
		}
	}
	c.mu.RUnlock()

	var b strings.Builder

	// --- Key-scoped (or model availability) metrics ---
	b.WriteString("# HELP llm_proxy_model_available Whether at least one healthy backend is available for this model (1=available, 0=unavailable).\n")
	b.WriteString("# TYPE llm_proxy_model_available gauge\n")
	for _, m := range models {
		fmt.Fprintf(&b, "llm_proxy_model_available{model=%q} %d\n", m.Name, boolInt(m.Available))
	}

	if in.KeyHash != "" {
		b.WriteString("# HELP llm_proxy_requests_total Total requests made by this API key.\n")
		b.WriteString("# TYPE llm_proxy_requests_total counter\n")
		writeReqMap(&b, "llm_proxy_requests_total", keyReq)

		b.WriteString("# HELP llm_proxy_tokens_total Total tokens consumed by this API key.\n")
		b.WriteString("# TYPE llm_proxy_tokens_total counter\n")
		for _, m := range models {
			fmt.Fprintf(&b, "llm_proxy_tokens_total{model=%q,direction=\"input\"} %d\n", m.Name, keyInTok[m.Name])
			fmt.Fprintf(&b, "llm_proxy_tokens_total{model=%q,direction=\"output\"} %d\n", m.Name, keyOutTok[m.Name])
		}

		b.WriteString("# HELP llm_proxy_requests_in_flight Current in-flight requests for this API key.\n")
		b.WriteString("# TYPE llm_proxy_requests_in_flight gauge\n")
		for _, m := range models {
			fmt.Fprintf(&b, "llm_proxy_requests_in_flight{model=%q} %d\n", m.Name, keyInFlight[m.Name])
		}

		b.WriteString("# HELP llm_proxy_request_duration_seconds End-to-end request duration for this API key.\n")
		b.WriteString("# TYPE llm_proxy_request_duration_seconds histogram\n")
		for _, m := range models {
			if h, ok := keyDur[m.Name]; ok && h.count > 0 {
				writeHistogram(&b, "llm_proxy_request_duration_seconds", fmt.Sprintf("model=%q", m.Name), h)
			}
		}

		// Standard vLLM-compatible metric aliases (strictly scoped to this API key).
		b.WriteString("# HELP vllm:prompt_tokens_total Key-scoped input tokens processed (vLLM compatibility alias).\n")
		b.WriteString("# TYPE vllm:prompt_tokens_total counter\n")
		for _, m := range models {
			fmt.Fprintf(&b, "vllm:prompt_tokens_total{model_name=%q} %d\n", m.Name, keyInTok[m.Name])
		}
		b.WriteString("# HELP vllm:generation_tokens_total Key-scoped output tokens generated (vLLM compatibility alias).\n")
		b.WriteString("# TYPE vllm:generation_tokens_total counter\n")
		for _, m := range models {
			fmt.Fprintf(&b, "vllm:generation_tokens_total{model_name=%q} %d\n", m.Name, keyOutTok[m.Name])
		}
		b.WriteString("# HELP vllm:request_success_total Key-scoped successful (2xx) requests (vLLM compatibility alias).\n")
		b.WriteString("# TYPE vllm:request_success_total counter\n")
		for _, m := range models {
			fmt.Fprintf(&b, "vllm:request_success_total{model_name=%q} %d\n", m.Name, keySuccess[m.Name])
		}
		b.WriteString("# HELP vllm:num_requests_running Key-scoped live in-flight requests (vLLM compatibility alias).\n")
		b.WriteString("# TYPE vllm:num_requests_running gauge\n")
		for _, m := range models {
			fmt.Fprintf(&b, "vllm:num_requests_running{model_name=%q} %d\n", m.Name, keyInFlight[m.Name])
		}
	}

	if !in.Detailed {
		return b.String()
	}

	// --- Detailed / Aggregate metrics ---
	b.WriteString("# HELP llm_proxy_uptime_seconds Proxy process uptime in seconds.\n")
	b.WriteString("# TYPE llm_proxy_uptime_seconds gauge\n")
	fmt.Fprintf(&b, "llm_proxy_uptime_seconds %.3f\n", uptimeSec)

	b.WriteString("# HELP llm_proxy_aggregate_requests_total Total proxy requests across all API keys.\n")
	b.WriteString("# TYPE llm_proxy_aggregate_requests_total counter\n")
	writeReqMap(&b, "llm_proxy_aggregate_requests_total", aggReq)

	b.WriteString("# HELP llm_proxy_aggregate_tokens_total Total tokens across all API keys.\n")
	b.WriteString("# TYPE llm_proxy_aggregate_tokens_total counter\n")
	for _, m := range models {
		fmt.Fprintf(&b, "llm_proxy_aggregate_tokens_total{model=%q,direction=\"input\"} %d\n", m.Name, aggInTok[m.Name])
		fmt.Fprintf(&b, "llm_proxy_aggregate_tokens_total{model=%q,direction=\"output\"} %d\n", m.Name, aggOutTok[m.Name])
	}

	b.WriteString("# HELP llm_proxy_aggregate_requests_in_flight Total live in-flight requests across all API keys.\n")
	b.WriteString("# TYPE llm_proxy_aggregate_requests_in_flight gauge\n")
	for _, m := range models {
		fmt.Fprintf(&b, "llm_proxy_aggregate_requests_in_flight{model=%q} %d\n", m.Name, aggInFlight[m.Name])
	}

	b.WriteString("# HELP llm_proxy_aggregate_request_duration_seconds End-to-end request duration across all API keys.\n")
	b.WriteString("# TYPE llm_proxy_aggregate_request_duration_seconds histogram\n")
	for _, m := range models {
		if h, ok := aggDur[m.Name]; ok && h.count > 0 {
			writeHistogram(&b, "llm_proxy_aggregate_request_duration_seconds", fmt.Sprintf("model=%q", m.Name), h)
		}
	}

	// --- Per-backend metrics ---
	b.WriteString("# HELP llm_proxy_backend_healthy Whether the backend is currently healthy (1=healthy, 0=down).\n")
	b.WriteString("# TYPE llm_proxy_backend_healthy gauge\n")
	for _, m := range models {
		for _, be := range m.Backends {
			fmt.Fprintf(&b, "llm_proxy_backend_healthy{model=%q,backend=%q} %d\n", m.Name, SanitizeBackend(be.URL), boolInt(be.Healthy))
		}
	}

	b.WriteString("# HELP llm_proxy_backend_breaker_state Backend circuit breaker state (0=closed, 1=half-open, 2=open).\n")
	b.WriteString("# TYPE llm_proxy_backend_breaker_state gauge\n")
	for _, m := range models {
		for _, be := range m.Backends {
			fmt.Fprintf(&b, "llm_proxy_backend_breaker_state{model=%q,backend=%q} %d\n", m.Name, SanitizeBackend(be.URL), breakerInt(be.Breaker))
		}
	}

	b.WriteString("# HELP llm_proxy_backend_in_flight Current live in-flight requests on this backend.\n")
	b.WriteString("# TYPE llm_proxy_backend_in_flight gauge\n")
	for _, m := range models {
		for _, be := range m.Backends {
			fmt.Fprintf(&b, "llm_proxy_backend_in_flight{model=%q,backend=%q} %d\n", m.Name, SanitizeBackend(be.URL), be.InFlight)
		}
	}

	if len(beReq) > 0 {
		b.WriteString("# HELP llm_proxy_backend_requests_total Total requests routed to each backend.\n")
		b.WriteString("# TYPE llm_proxy_backend_requests_total counter\n")
		keys := make([]backendReqKey, 0, len(beReq))
		for k := range beReq {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].model != keys[j].model {
				return keys[i].model < keys[j].model
			}
			if keys[i].backend != keys[j].backend {
				return keys[i].backend < keys[j].backend
			}
			return keys[i].statusClass < keys[j].statusClass
		})
		for _, k := range keys {
			fmt.Fprintf(&b, "llm_proxy_backend_requests_total{model=%q,backend=%q,status_class=%q} %d\n", k.model, k.backend, k.statusClass, beReq[k])
		}
	}

	if len(beDur) > 0 {
		b.WriteString("# HELP llm_proxy_backend_duration_seconds Request duration routed to each backend.\n")
		b.WriteString("# TYPE llm_proxy_backend_duration_seconds histogram\n")
		keys := make([]backendModelKey, 0, len(beDur))
		for k := range beDur {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].model != keys[j].model {
				return keys[i].model < keys[j].model
			}
			return keys[i].backend < keys[j].backend
		})
		for _, k := range keys {
			if h := beDur[k]; h.count > 0 {
				writeHistogram(&b, "llm_proxy_backend_duration_seconds", fmt.Sprintf("model=%q,backend=%q", k.model, k.backend), h)
			}
		}
	}

	// --- Connector hub telemetry ---
	if len(in.ConnectSites) > 0 {
		sites := append([]ConnectSiteInfo(nil), in.ConnectSites...)
		sort.Slice(sites, func(i, j int) bool { return sites[i].Name < sites[j].Name })

		b.WriteString("# HELP llm_proxy_connect_site_online Whether a remote eidonix-connector site is online (1=online, 0=offline).\n")
		b.WriteString("# TYPE llm_proxy_connect_site_online gauge\n")
		for _, s := range sites {
			fmt.Fprintf(&b, "llm_proxy_connect_site_online{site=%q} %d\n", s.Name, boolInt(s.Online))
		}

		b.WriteString("# HELP llm_proxy_connect_site_sessions Number of active connector sessions for a remote site.\n")
		b.WriteString("# TYPE llm_proxy_connect_site_sessions gauge\n")
		for _, s := range sites {
			fmt.Fprintf(&b, "llm_proxy_connect_site_sessions{site=%q} %d\n", s.Name, s.Sessions)
		}

		b.WriteString("# HELP llm_proxy_connect_service_healthy Whether a connector service is healthy (1=healthy, 0=unhealthy).\n")
		b.WriteString("# TYPE llm_proxy_connect_service_healthy gauge\n")
		for _, s := range sites {
			for _, svc := range s.Services {
				fmt.Fprintf(&b, "llm_proxy_connect_service_healthy{site=%q,service=%q,kind=%q} %d\n", s.Name, svc.Name, svc.Kind, boolInt(svc.Healthy))
			}
		}

		b.WriteString("# HELP llm_proxy_connect_service_in_flight Current in-flight requests on a connector service.\n")
		b.WriteString("# TYPE llm_proxy_connect_service_in_flight gauge\n")
		for _, s := range sites {
			for _, svc := range s.Services {
				fmt.Fprintf(&b, "llm_proxy_connect_service_in_flight{site=%q,service=%q} %d\n", s.Name, svc.Name, svc.InFlight)
			}
		}

		b.WriteString("# HELP llm_proxy_connect_service_max_concurrent Maximum concurrent requests configured on a connector service.\n")
		b.WriteString("# TYPE llm_proxy_connect_service_max_concurrent gauge\n")
		for _, s := range sites {
			for _, svc := range s.Services {
				fmt.Fprintf(&b, "llm_proxy_connect_service_max_concurrent{site=%q,service=%q} %d\n", s.Name, svc.Name, svc.MaxConcurrent)
			}
		}

		b.WriteString("# HELP llm_proxy_connect_service_utilization_ratio In-flight divided by max_concurrent on a connector service.\n")
		b.WriteString("# TYPE llm_proxy_connect_service_utilization_ratio gauge\n")
		for _, s := range sites {
			for _, svc := range s.Services {
				util := 0.0
				if svc.MaxConcurrent > 0 {
					util = float64(svc.InFlight) / float64(svc.MaxConcurrent)
				}
				fmt.Fprintf(&b, "llm_proxy_connect_service_utilization_ratio{site=%q,service=%q} %.6f\n", s.Name, svc.Name, util)
			}
		}
	}

	// --- Upstream engine Prometheus metrics (Flare/vLLM aggregate + per-replica) ---
	if len(in.UpstreamMetrics) > 0 {
		merged := MergeUpstreamPrometheus(in.UpstreamMetrics, allowed)
		if merged != "" {
			b.WriteString(merged)
		}
	}

	return b.String()
}

type promFamily struct {
	help    string
	typ     string
	samples []string
}

// MergeUpstreamPrometheus combines raw Prometheus text outputs from multiple
// upstream inference backends, injecting `model` and `backend` labels on every
// sample while preserving existing labels (such as Flare's `replica="a"`/`"b"`)
// and emitting each family's # HELP and # TYPE header at most once.
func MergeUpstreamPrometheus(items []UpstreamMetrics, allowed map[string]bool) string {
	families := map[string]*promFamily{}
	var order []string
	ensure := func(name string) *promFamily {
		f, ok := families[name]
		if !ok {
			f = &promFamily{}
			families[name] = f
			order = append(order, name)
		}
		return f
	}

	for _, item := range items {
		if allowed != nil && !allowed[item.Model] {
			continue
		}
		extra := fmt.Sprintf("model=%q,backend=%q", item.Model, SanitizeBackend(item.Backend))
		for _, rawLine := range strings.Split(item.Body, "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, "# HELP ") {
				rest := strings.TrimPrefix(line, "# HELP ")
				if name, _, ok := strings.Cut(rest, " "); ok && name != "" {
					f := ensure(name)
					if f.help == "" {
						f.help = line
					}
				}
				continue
			}
			if strings.HasPrefix(line, "# TYPE ") {
				rest := strings.TrimPrefix(line, "# TYPE ")
				if name, _, ok := strings.Cut(rest, " "); ok && name != "" {
					f := ensure(name)
					if f.typ == "" {
						f.typ = line
					}
				}
				continue
			}
			if strings.HasPrefix(line, "#") {
				continue
			}
			name, labeled := injectPromLabels(line, extra)
			if name == "" {
				continue
			}
			famName := baseFamilyName(name, families)
			f := ensure(famName)
			f.samples = append(f.samples, labeled)
		}
	}

	var b strings.Builder
	for _, name := range order {
		f := families[name]
		if len(f.samples) == 0 {
			continue
		}
		if f.help != "" {
			b.WriteString(f.help + "\n")
		}
		if f.typ != "" {
			b.WriteString(f.typ + "\n")
		}
		for _, s := range f.samples {
			b.WriteString(s + "\n")
		}
	}
	return b.String()
}

// baseFamilyName maps histogram/summary sub-series (_bucket, _sum, _count)
// back to their declared family when a # HELP/# TYPE was already seen.
func baseFamilyName(sampleName string, known map[string]*promFamily) string {
	if _, ok := known[sampleName]; ok {
		return sampleName
	}
	for _, suf := range []string{"_bucket", "_sum", "_count"} {
		if base, ok := strings.CutSuffix(sampleName, suf); ok {
			if _, exists := known[base]; exists {
				return base
			}
		}
	}
	return sampleName
}

// injectPromLabels parses a Prometheus sample line (`metric{a="1"} 42` or
// `metric 42`) and returns (metricName, lineWithExtraLabels).
func injectPromLabels(line, extra string) (string, string) {
	// Find the end of metric name: first '{' or whitespace.
	i := 0
	for i < len(line) && line[i] != '{' && line[i] != ' ' && line[i] != '\t' {
		i++
	}
	if i == 0 || i >= len(line) {
		return "", ""
	}
	name := line[:i]
	if line[i] == '{' {
		// Scan for matching unescaped closing '}' outside quoted strings.
		inStr := false
		escaped := false
		closeIdx := -1
		for j := i + 1; j < len(line); j++ {
			ch := line[j]
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' && inStr {
				escaped = true
				continue
			}
			if ch == '"' {
				inStr = !inStr
				continue
			}
			if ch == '}' && !inStr {
				closeIdx = j
				break
			}
		}
		if closeIdx < 0 {
			return "", ""
		}
		inner := strings.TrimSpace(line[i+1 : closeIdx])
		inner = strings.TrimRight(inner, ",")
		if inner == "" {
			return name, name + "{" + extra + "}" + line[closeIdx+1:]
		}
		return name, name + "{" + inner + "," + extra + "}" + line[closeIdx+1:]
	}
	// No existing labels: insert `{extra}` right after metric name.
	return name, name + "{" + extra + "}" + line[i:]
}

func writeReqMap(b *strings.Builder, metricName string, m map[reqKey]uint64) {
	keys := make([]reqKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].model != keys[j].model {
			return keys[i].model < keys[j].model
		}
		if keys[i].endpoint != keys[j].endpoint {
			return keys[i].endpoint < keys[j].endpoint
		}
		return keys[i].statusClass < keys[j].statusClass
	})
	for _, k := range keys {
		fmt.Fprintf(b, "%s{model=%q,endpoint=%q,status_class=%q} %d\n", metricName, k.model, k.endpoint, k.statusClass, m[k])
	}
}

func writeHistogram(b *strings.Builder, metricName, labels string, h histogram) {
	for i, bound := range DurationBuckets {
		fmt.Fprintf(b, "%s_bucket{%s,le=%q} %d\n", metricName, labels, strconv.FormatFloat(bound, 'f', -1, 64), h.buckets[i])
	}
	fmt.Fprintf(b, "%s_bucket{%s,le=\"+Inf\"} %d\n", metricName, labels, h.count)
	fmt.Fprintf(b, "%s_sum{%s} %.6f\n", metricName, labels, h.sumSec)
	fmt.Fprintf(b, "%s_count{%s} %d\n", metricName, labels, h.count)
}

func copyReqMap(ks *keyStats, allowed map[string]bool) map[reqKey]uint64 {
	out := map[reqKey]uint64{}
	if ks == nil {
		return out
	}
	for k, v := range ks.requests {
		if allowed[k.model] {
			out[k] = v
		}
	}
	return out
}

func copyUintMap(ks *keyStats, sel func(*keyStats) map[string]uint64, allowed map[string]bool) map[string]uint64 {
	out := map[string]uint64{}
	if ks == nil {
		return out
	}
	for k, v := range sel(ks) {
		if allowed[k] {
			out[k] = v
		}
	}
	return out
}

func copyIntMap(ks *keyStats, allowed map[string]bool) map[string]int64 {
	out := map[string]int64{}
	if ks == nil {
		return out
	}
	for k, v := range ks.inFlight {
		if allowed[k] {
			out[k] = v
		}
	}
	return out
}

func copyHistMap(ks *keyStats, allowed map[string]bool) map[string]histogram {
	out := map[string]histogram{}
	if ks == nil {
		return out
	}
	for k, h := range ks.duration {
		if allowed[k] {
			out[k] = h.clone()
		}
	}
	return out
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func breakerInt(state string) int {
	switch state {
	case "half-open":
		return 1
	case "open":
		return 2
	default:
		return 0
	}
}
