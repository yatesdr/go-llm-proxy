package metrics

import (
	"strings"
	"testing"
)

func TestKeyScopedIsolationAndVLLMCompat(t *testing.T) {
	c := NewCollector()
	c.Observe(Observation{
		KeyHash:      "hash-a",
		Model:        "GLM-5.3-Flash",
		Endpoint:     "/v1/chat/completions",
		Backend:      "connect://mre-auburn-hills/glm/v1",
		StatusCode:   200,
		InputTokens:  1200,
		OutputTokens: 300,
		DurationMS:   450,
	})
	c.Observe(Observation{
		KeyHash:      "hash-b",
		Model:        "DeepSeek-V4.1",
		Endpoint:     "/v1/chat/completions",
		Backend:      "connect://eidonix-woodcrest/cn4/v1",
		StatusCode:   200,
		InputTokens:  99999,
		OutputTokens: 8888,
		DurationMS:   2000,
	})
	release := c.TrackInFlight("hash-a", "GLM-5.3-Flash")
	defer release()

	// Key A is restricted to GLM-5.3-Flash and detailed=false.
	out := c.RenderPrometheus(SnapshotInput{
		KeyHash:  "hash-a",
		Detailed: false,
		Models: []ModelInfo{
			{Name: "GLM-5.3-Flash", Available: true},
		},
	})

	for _, want := range []string{
		`llm_proxy_model_available{model="GLM-5.3-Flash"} 1`,
		`llm_proxy_requests_total{model="GLM-5.3-Flash",endpoint="/v1/chat/completions",status_class="2xx"} 1`,
		`llm_proxy_tokens_total{model="GLM-5.3-Flash",direction="input"} 1200`,
		`llm_proxy_tokens_total{model="GLM-5.3-Flash",direction="output"} 300`,
		`llm_proxy_requests_in_flight{model="GLM-5.3-Flash"} 1`,
		`llm_proxy_request_duration_seconds_bucket{model="GLM-5.3-Flash",le="0.5"} 1`,
		`llm_proxy_request_duration_seconds_count{model="GLM-5.3-Flash"} 1`,
		`vllm:prompt_tokens_total{model_name="GLM-5.3-Flash"} 1200`,
		`vllm:generation_tokens_total{model_name="GLM-5.3-Flash"} 300`,
		`vllm:request_success_total{model_name="GLM-5.3-Flash"} 1`,
		`vllm:num_requests_running{model_name="GLM-5.3-Flash"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}

	// Must never leak other keys, disallowed models, backend URLs, or aggregate metrics.
	for _, forbid := range []string{
		"DeepSeek-V4.1",
		"99999",
		"connect://",
		"llm_proxy_aggregate_",
		"llm_proxy_backend_",
		"llm_proxy_connect_",
	} {
		if strings.Contains(out, forbid) {
			t.Errorf("key-scoped output leaked %q:\n%s", forbid, out)
		}
	}
}

func TestDetailedMetricsAggregateConnectAndUpstreamFlare(t *testing.T) {
	c := NewCollector()
	c.Observe(Observation{
		KeyHash:      "hash-a",
		Model:        "GLM-5.3-Flash",
		Endpoint:     "/v1/chat/completions",
		Backend:      "connect://mre-auburn-hills/glm/v1",
		StatusCode:   200,
		InputTokens:  100,
		OutputTokens: 20,
		DurationMS:   200,
	})
	c.Observe(Observation{
		KeyHash:      "hash-b",
		Model:        "GLM-5.3-Flash",
		Endpoint:     "/v1/chat/completions",
		Backend:      "connect://mre-auburn-hills/glm/v1",
		StatusCode:   200,
		InputTokens:  500,
		OutputTokens: 80,
		DurationMS:   400,
	})

	flareRaw := `# HELP flare_kv_codec_active Active lossless KV checkpoint codec placement.
# TYPE flare_kv_codec_active gauge
flare_kv_codec_active{replica="a",placement="gpu"} 1
flare_kv_codec_active{replica="b",placement="gpu"} 1
# HELP flare_http_inflight_requests Current inflight requests.
# TYPE flare_http_inflight_requests gauge
flare_http_inflight_requests 3
`

	out := c.RenderPrometheus(SnapshotInput{
		KeyHash:  "hash-a",
		Detailed: true,
		Models: []ModelInfo{
			{
				Name:      "GLM-5.3-Flash",
				Available: true,
				Backends: []BackendInfo{
					{URL: "connect://mre-auburn-hills/glm/v1", Healthy: true, Breaker: "closed", InFlight: 3},
				},
			},
		},
		ConnectSites: []ConnectSiteInfo{
			{
				Name:     "mre-auburn-hills",
				Online:   true,
				Sessions: 1,
				Services: []ConnectServiceInfo{
					{Name: "glm", Kind: "http", Healthy: true, InFlight: 3, MaxConcurrent: 64},
				},
			},
		},
		UpstreamMetrics: []UpstreamMetrics{
			{Model: "GLM-5.3-Flash", Backend: "connect://mre-auburn-hills/glm/v1", Body: flareRaw},
		},
	})

	for _, want := range []string{
		`llm_proxy_tokens_total{model="GLM-5.3-Flash",direction="input"} 100`,
		`llm_proxy_aggregate_tokens_total{model="GLM-5.3-Flash",direction="input"} 600`,
		`llm_proxy_backend_healthy{model="GLM-5.3-Flash",backend="connect://mre-auburn-hills/glm/v1"} 1`,
		`llm_proxy_backend_in_flight{model="GLM-5.3-Flash",backend="connect://mre-auburn-hills/glm/v1"} 3`,
		`llm_proxy_connect_site_online{site="mre-auburn-hills"} 1`,
		`llm_proxy_connect_service_in_flight{site="mre-auburn-hills",service="glm"} 3`,
		`llm_proxy_connect_service_max_concurrent{site="mre-auburn-hills",service="glm"} 64`,
		`flare_kv_codec_active{replica="a",placement="gpu",model="GLM-5.3-Flash",backend="connect://mre-auburn-hills/glm/v1"} 1`,
		`flare_kv_codec_active{replica="b",placement="gpu",model="GLM-5.3-Flash",backend="connect://mre-auburn-hills/glm/v1"} 1`,
		`flare_http_inflight_requests{model="GLM-5.3-Flash",backend="connect://mre-auburn-hills/glm/v1"} 3`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestMergeUpstreamPrometheusDeduplicatesHeaders(t *testing.T) {
	body := "# HELP flare_http_requests_total Total.\n# TYPE flare_http_requests_total counter\nflare_http_requests_total{replica=\"a\"} 5\n"
	merged := MergeUpstreamPrometheus([]UpstreamMetrics{
		{Model: "m1", Backend: "http://b1:8000/v1", Body: body},
		{Model: "m2", Backend: "http://b2:8000/v1", Body: body},
	}, map[string]bool{"m1": true, "m2": true})
	if count := strings.Count(merged, "# HELP flare_http_requests_total"); count != 1 {
		t.Fatalf("expected 1 # HELP header, got %d:\n%s", count, merged)
	}
	if count := strings.Count(merged, "# TYPE flare_http_requests_total"); count != 1 {
		t.Fatalf("expected 1 # TYPE header, got %d:\n%s", count, merged)
	}
	if !strings.Contains(merged, `model="m1"`) || !strings.Contains(merged, `model="m2"`) {
		t.Fatalf("missing merged samples:\n%s", merged)
	}
}

func TestSanitizeBackendStripsCredentialsAndQuery(t *testing.T) {
	got := SanitizeBackend("https://user:secret@host.example.com:8443/v1?api_key=abc#frag")
	if got != "https://host.example.com:8443/v1" {
		t.Fatalf("got %q", got)
	}
}
