package handler

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go-llm-proxy/internal/config"
	"go-llm-proxy/internal/pipeline"
)

func TestExtractModelFromJSON_Valid(t *testing.T) {
	body := []byte(`{"model":"gpt-4","messages":[]}`)
	if got := ExtractModelFromJSON(body); got != "gpt-4" {
		t.Fatalf("expected gpt-4, got: %q", got)
	}
}

func TestExtractModelFromJSON_Missing(t *testing.T) {
	body := []byte(`{"messages":[]}`)
	if got := ExtractModelFromJSON(body); got != "" {
		t.Fatalf("expected empty, got: %q", got)
	}
}

func TestExtractModelFromJSON_Invalid(t *testing.T) {
	body := []byte(`not json`)
	if got := ExtractModelFromJSON(body); got != "" {
		t.Fatalf("expected empty for invalid JSON, got: %q", got)
	}
}

func TestExtractModelFromJSON_Empty(t *testing.T) {
	body := []byte(`{}`)
	if got := ExtractModelFromJSON(body); got != "" {
		t.Fatalf("expected empty for empty object, got: %q", got)
	}
}

func TestRewriteModelName_Replaces(t *testing.T) {
	body := []byte(`{"model":"old-model","temperature":0.7}`)
	result := RewriteModelName(body, "new-model")

	var m map[string]json.RawMessage
	if err := json.Unmarshal(result, &m); err != nil {
		t.Fatalf("result is not valid JSON: %v", err)
	}

	var model string
	if err := json.Unmarshal(m["model"], &model); err != nil {
		t.Fatalf("failed to unmarshal model: %v", err)
	}
	if model != "new-model" {
		t.Fatalf("expected new-model, got: %q", model)
	}
}

func TestRewriteModelName_PreservesOtherFields(t *testing.T) {
	body := []byte(`{"model":"old","temperature":0.7,"max_tokens":100}`)
	result := RewriteModelName(body, "new")

	var m map[string]json.RawMessage
	if err := json.Unmarshal(result, &m); err != nil {
		t.Fatalf("result is not valid JSON: %v", err)
	}

	if _, ok := m["temperature"]; !ok {
		t.Fatal("temperature field was lost")
	}
	if _, ok := m["max_tokens"]; !ok {
		t.Fatal("max_tokens field was lost")
	}
}

func TestRewriteModelName_InvalidJSON(t *testing.T) {
	body := []byte(`not json`)
	result := RewriteModelName(body, "new")
	if string(result) != string(body) {
		t.Fatalf("expected original body returned for invalid JSON")
	}
}

func TestRewriteModelName_NoModelField(t *testing.T) {
	body := []byte(`{"temperature":0.7}`)
	result := RewriteModelName(body, "new")
	if string(result) != string(body) {
		t.Fatalf("expected original body when no model field present")
	}
}

func TestFindModel_Found(t *testing.T) {
	cfg := &config.Config{
		Models: []config.ModelConfig{
			{Name: "model-a", Backend: "http://localhost/v1"},
			{Name: "model-b", Backend: "http://localhost/v1"},
		},
	}

	m := config.FindModel(cfg, "model-b")
	if m == nil || m.Name != "model-b" {
		t.Fatalf("expected model-b, got: %v", m)
	}
}

func TestFindModel_NotFound(t *testing.T) {
	cfg := &config.Config{
		Models: []config.ModelConfig{
			{Name: "model-a", Backend: "http://localhost/v1"},
		},
	}

	m := config.FindModel(cfg, "nonexistent")
	if m != nil {
		t.Fatalf("expected nil, got: %v", m)
	}
}

func TestAllowedPaths(t *testing.T) {
	allowed := []string{
		"/v1/chat/completions",
		"/v1/completions",
		"/v1/embeddings",
		"/v1/rerank",
		"/v1/decisions",
		"/v1/images/generations",
		"/v1/images/edits",
		"/v1/audio/transcriptions",
		"/v1/audio/translations",
		"/v1/audio/speech",
		// /v1/messages is now handled by MessagesHandler, not ProxyHandler.
	}
	for _, p := range allowed {
		if !AllowedPaths.MatchString(p) {
			t.Errorf("expected %q to be allowed", p)
		}
	}

	denied := []string{
		"/v1/models",
		"/v1/fine-tunes",
		"/v1/chat/completions/extra",
		"/v1/decisions/extra",
		"/v2/chat/completions",
		"/v1/",
		"/",
	}
	for _, p := range denied {
		if AllowedPaths.MatchString(p) {
			t.Errorf("expected %q to be denied", p)
		}
	}
}

// newTestProxyHandler creates a ProxyHandler backed by a fake upstream server.
// The upstream handler receives the proxied request for assertions.
// OpenAI backends get /v1 in the base URL; Anthropic backends do not (matching real conventions).
func newTestProxyHandler(t *testing.T, modelType string, upstream http.HandlerFunc) (*ProxyHandler, *httptest.Server) {
	t.Helper()
	ts := httptest.NewServer(upstream)

	backend := ts.URL + "/v1"
	if modelType == config.BackendAnthropic {
		backend = ts.URL
	}

	cfg := &config.Config{
		Models: []config.ModelConfig{
			{
				Name:    "test-model",
				Backend: backend,
				APIKey:  "backend-secret",
				Model:   "test-model",
				Timeout: 10,
				Type:    modelType,
			},
		},
	}
	cs := config.NewTestConfigStore(cfg)
	return NewProxyHandler(cs, nil, nil), ts
}

func TestProxyHandler_OpenAIAuthHeader(t *testing.T) {
	var gotAuth string
	proxy, ts := newTestProxyHandler(t, "", func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	})
	defer ts.Close()

	body := strings.NewReader(`{"model":"test-model","messages":[]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, req)

	if gotAuth != "Bearer backend-secret" {
		t.Fatalf("expected Bearer auth, got: %q", gotAuth)
	}
}

// Anthropic Messages API tests moved to messages_test.go (MessagesHandler).

func TestProxyHandler_OpenAIUpstreamPath(t *testing.T) {
	var gotPath string
	proxy, ts := newTestProxyHandler(t, "", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
	})
	defer ts.Close()

	body := strings.NewReader(`{"model":"test-model","messages":[]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, req)

	// OpenAI backend has /v1 in base URL, proxy strips /v1 -> upstream sees /v1/chat/completions
	if gotPath != "/v1/chat/completions" {
		t.Fatalf("expected upstream path /v1/chat/completions, got: %q", gotPath)
	}
}

// TestProxyHandler_DecisionsPassthrough: /v1/decisions is forwarded to the
// model's backend unchanged and the backend's answer comes back as-is.
func TestProxyHandler_DecisionsPassthrough(t *testing.T) {
	const reqBody = `{"model":"test-model","input":"x","questions":[{"type":"predicate","name":"q","instructions":"y"}]}`
	const respBody = `{"answers":[{"type":"predicate","name":"q","probability":0.9}],"usage":{"input_tokens":12}}`
	var gotPath, gotBody string
	proxy, ts := newTestProxyHandler(t, "", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(respBody))
	})
	defer ts.Close()

	req := httptest.NewRequest(http.MethodPost, "/v1/decisions", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, req)

	if w.Code != http.StatusOK || w.Body.String() != respBody {
		t.Fatalf("status %d body %q, want 200 and the backend's body", w.Code, w.Body.String())
	}
	if gotPath != "/v1/decisions" {
		t.Errorf("upstream path %q, want /v1/decisions", gotPath)
	}
	if gotBody != reqBody {
		t.Errorf("upstream body changed:\n got %s\nwant %s", gotBody, reqBody)
	}
}

// Anthropic path/prefix tests moved to messages_test.go (MessagesHandler).

// newTestProxyHandlerWithSearch creates a ProxyHandler with search enabled.
func newTestProxyHandlerWithSearch(t *testing.T, upstream http.HandlerFunc) (*ProxyHandler, *httptest.Server) {
	t.Helper()
	ts := httptest.NewServer(upstream)
	cfg := &config.Config{
		Processors: config.ProcessorsConfig{WebSearchKey: "tvly-test"},
		Models: []config.ModelConfig{{
			Name: "test-model", Backend: ts.URL + "/v1", APIKey: "secret",
			Model: "test-model", Timeout: 30,
		}},
	}
	cs := config.NewTestConfigStore(cfg)
	pl := pipeline.NewPipeline(cs, http.DefaultClient)
	return NewProxyHandler(cs, nil, pl), ts
}

func TestProxyHandler_StreamingPassthrough_NoToolCalls(t *testing.T) {
	// Backend returns a normal streaming response with no tool calls.
	// Search is enabled, but the response should pass through cleanly.
	proxy, ts := newTestProxyHandlerWithSearch(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		chunks := []string{
			`{"id":"c1","model":"test-model","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
			`{"id":"c1","model":"test-model","choices":[{"index":0,"delta":{"content":"Hello world"},"finish_reason":null}]}`,
			`{"id":"c1","model":"test-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
			flusher.Flush()
		}
		fmt.Fprintf(w, "data: [DONE]\n\n")
		flusher.Flush()
	})
	defer ts.Close()

	body := `{"model":"test-model","messages":[{"role":"user","content":"Hi"}],"stream":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	respBody := w.Body.String()
	if !strings.Contains(respBody, "Hello world") {
		t.Fatalf("expected content to pass through, got: %s", respBody)
	}
	if !strings.Contains(respBody, "[DONE]") {
		t.Fatal("expected [DONE] marker in passthrough")
	}
}

func TestProxyHandler_StreamingReplay_NonSearchToolCalls(t *testing.T) {
	// Backend returns a tool call that is NOT web_search (e.g., "bash").
	// Search is enabled but the tool call should be replayed to client, not intercepted.
	proxy, ts := newTestProxyHandlerWithSearch(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		chunks := []string{
			`{"id":"c1","model":"test-model","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
			`{"id":"c1","model":"test-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"bash","arguments":""}}]},"finish_reason":null}]}`,
			`{"id":"c1","model":"test-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"cmd\":\"ls\"}"}}]},"finish_reason":null}]}`,
			`{"id":"c1","model":"test-model","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
			flusher.Flush()
		}
		fmt.Fprintf(w, "data: [DONE]\n\n")
		flusher.Flush()
	})
	defer ts.Close()

	body := `{"model":"test-model","messages":[{"role":"user","content":"Run ls"}],"stream":true,"tools":[{"type":"function","function":{"name":"bash","description":"Run bash","parameters":{"type":"object"}}}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	respBody := w.Body.String()
	// The bash tool call should be replayed to the client.
	if !strings.Contains(respBody, "bash") {
		t.Fatalf("expected bash tool call replayed, got: %s", respBody)
	}
	if !strings.Contains(respBody, "[DONE]") {
		t.Fatal("expected [DONE] after replay")
	}
}

func TestProxyHandler_NonStreaming_UnparseableResponse(t *testing.T) {
	// Backend returns non-JSON response. Search is enabled but should fall back to raw passthrough.
	proxy, ts := newTestProxyHandlerWithSearch(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("not json at all"))
	})
	defer ts.Close()

	body := `{"model":"test-model","messages":[{"role":"user","content":"Hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if w.Body.String() != "not json at all" {
		t.Fatalf("expected raw response passthrough, got: %s", w.Body.String())
	}
}

func TestProxyCustomUpstreamAuthHeader(t *testing.T) {
	var gotCustom, gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCustom = r.Header.Get("X-Litellm-Api-Key")
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer ts.Close()

	cs := config.NewTestConfigStore(&config.Config{
		Models: []config.ModelConfig{{
			Name:           "litellm-model",
			Model:          "litellm-model",
			Backend:        ts.URL + "/v1",
			APIKey:         "secret-lt-key",
			AuthHeaderName: "x-litellm-api-key",
			AuthScheme:     config.AuthSchemeRaw,
			Timeout:        30,
		}},
	})
	proxy := NewProxyHandler(cs, nil, nil)

	body := `{"model":"litellm-model","messages":[{"role":"user","content":"Hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer client-proxy-key")
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	if gotCustom != "secret-lt-key" {
		t.Errorf("X-Litellm-Api-Key = %q, want secret-lt-key", gotCustom)
	}
	if gotAuth != "" {
		t.Errorf("Authorization should not be sent, got %q", gotAuth)
	}
}

func TestMessagesAndResponsesCustomUpstreamAuthHeader(t *testing.T) {
	var gotHeaders []string
	var gotAuths []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = append(gotHeaders, r.Header.Get("X-Litellm-Api-Key"))
		gotAuths = append(gotAuths, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"chatcmpl-1","model":"litellm-model","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	defer ts.Close()

	cs := config.NewTestConfigStore(&config.Config{
		Models: []config.ModelConfig{{
			Name:           "litellm-model",
			Model:          "litellm-model",
			Backend:        ts.URL + "/v1",
			APIKey:         "secret-lt-key",
			AuthHeaderName: "x-litellm-api-key",
			AuthScheme:     config.AuthSchemeRaw,
			ResponsesMode:  config.ResponsesModeTranslate,
			Timeout:        30,
		}},
	})

	msgH := NewMessagesHandler(cs, nil, nil)
	mreq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"litellm-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	mreq.Header.Set("Content-Type", "application/json")
	mw := httptest.NewRecorder()
	msgH.ServeHTTP(mw, mreq)
	if mw.Code != http.StatusOK {
		t.Fatalf("messages status = %d: %s", mw.Code, mw.Body.String())
	}

	respH := NewResponsesHandler(cs, nil, nil)
	rreq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"litellm-model","input":"hi"}`))
	rreq.Header.Set("Content-Type", "application/json")
	rw := httptest.NewRecorder()
	respH.ServeHTTP(rw, rreq)
	if rw.Code != http.StatusOK {
		t.Fatalf("responses status = %d: %s", rw.Code, rw.Body.String())
	}

	if len(gotHeaders) != 2 {
		t.Fatalf("expected 2 upstream calls, got %d", len(gotHeaders))
	}
	for i := range gotHeaders {
		if gotHeaders[i] != "secret-lt-key" {
			t.Errorf("call %d X-Litellm-Api-Key = %q, want secret-lt-key", i, gotHeaders[i])
		}
		if gotAuths[i] != "" {
			t.Errorf("call %d Authorization should be empty, got %q", i, gotAuths[i])
		}
	}
}

func TestProxyExtraBodyDefaults(t *testing.T) {
	var captured map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&captured)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer ts.Close()

	cs := config.NewTestConfigStore(&config.Config{
		Models: []config.ModelConfig{{
			Name:    "glm-5.1",
			Model:   "glm-5.1",
			Backend: ts.URL + "/v1",
			Timeout: 30,
			ExtraBody: map[string]any{
				"chat_template_kwargs": map[string]any{
					"enable_thinking": true,
				},
			},
		}},
	})
	proxy := NewProxyHandler(cs, nil, nil)

	body := `{"model":"glm-5.1","messages":[{"role":"user","content":"Hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	kw, _ := captured["chat_template_kwargs"].(map[string]any)
	if kw["enable_thinking"] != true {
		t.Fatalf("expected chat_template_kwargs.enable_thinking=true, got %#v", captured["chat_template_kwargs"])
	}
}
