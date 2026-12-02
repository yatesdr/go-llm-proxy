package config

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"go-llm-proxy/internal/httputil"
)

// ProbeResult reports what a one-shot backend probe discovered. Used by the
// admin UI to verify a backend as it is added to a workload.
type ProbeResult struct {
	Reachable     bool   `json:"reachable"`
	Status        int    `json:"status,omitempty"`         // HTTP status of the reachability check
	Engine        string `json:"engine,omitempty"`         // "llama.cpp", "openai-compatible", or "unknown"
	ContextWindow int    `json:"context_window,omitempty"` // detected runtime context size (0 = unknown)
	Error         string `json:"error,omitempty"`
}

// ProbeBackendForModel checks a backend URL for reachability, engine details,
// and context-window metadata. The model ID hint is needed for Anthropic
// (/v1/models/{id}) and Bedrock (static model-ID lookup) detection.
func ProbeBackendForModel(backendURL, apiKey, backendType, modelForDetection string) ProbeResult {
	return ProbeBackendForModelWithAuth(backendURL, apiKey, backendType, "", "", modelForDetection)
}

// ProbeBackendForModelWithAuth is like ProbeBackendForModel, using optional
// upstream auth header name and scheme overrides.
func ProbeBackendForModelWithAuth(backendURL, apiKey, backendType, authHeaderName, authScheme, modelForDetection string) ProbeResult {
	client := httputil.NewProbeHTTPClient()
	client.Timeout = 10 * time.Second
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}

	probeModel := ModelConfig{
		Backend:        backendURL,
		APIKey:         apiKey,
		Type:           backendType,
		AuthHeaderName: authHeaderName,
		AuthScheme:     authScheme,
		Model:          modelForDetection,
	}

	res := ProbeResult{}

	if httputil.IsConnectURL(backendURL) {
		// Never HEAD through the hub: ask its catalog instead.
		ctx, cancel := context.WithTimeout(context.Background(), client.Timeout)
		up, reason := CheckConnectBackend(ctx, client, backendURL)
		cancel()
		if !up {
			res.Error = reason
			return res
		}
		res.Reachable = true
	} else {
		req, err := http.NewRequest(http.MethodHead, backendURL, nil)
		if err != nil {
			res.Error = "invalid backend URL: " + err.Error()
			return res
		}
		ApplyUpstreamAuthHeaders(req, probeModel)
		resp, err := client.Do(req)
		if err != nil {
			res.Error = err.Error()
			return res
		}
		resp.Body.Close()
		res.Status = resp.StatusCode
		if resp.StatusCode >= 500 {
			res.Error = fmt.Sprintf("server error: HTTP %d", resp.StatusCode)
			return res
		}
		res.Reachable = true
	}

	if backendType == BackendAnthropic {
		if ctx, err := detectAnthropic(client, probeModel); err == nil && ctx > 0 {
			res.Engine = "anthropic"
			res.ContextWindow = ctx
		} else {
			res.Engine = "anthropic"
		}
		return res
	}
	if backendType == BackendBedrock {
		res.Engine = "bedrock"
		if ctx := lookupBedrockContextWindow(modelForDetection); ctx > 0 {
			res.ContextWindow = ctx
		}
		return res
	}

	base := strings.TrimRight(backendURL, "/")
	if ctx := detectLlamaCppProps(client, base, probeModel); ctx > 0 {
		res.Engine = "llama.cpp"
		res.ContextWindow = ctx
		return res
	}
	if ctx, ok := probeModelsEndpoint(client, base, probeModel, modelForDetection); ok {
		res.Engine = "openai-compatible"
		res.ContextWindow = ctx
		return res
	}
	res.Engine = "unknown"
	return res
}

// probeModelsEndpoint GETs {base}/models and reports whether it looks like an
// OpenAI-compatible backend, plus a context window for the entry matching
// modelID, or for the sole entry when only one model is served. vLLM lists
// one entry per served model name, so a name match is needed when it has
// several.
func probeModelsEndpoint(client *http.Client, base string, model ModelConfig, modelID string) (ctxWindow int, ok bool) {
	req, err := http.NewRequest(http.MethodGet, base+"/models", nil)
	if err != nil {
		return 0, false
	}
	ApplyUpstreamAuthHeaders(req, model)
	resp, err := client.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, false
	}
	var result struct {
		Data []struct {
			ID          string `json:"id"`
			MaxModelLen int    `json:"max_model_len"`
			Meta        struct {
				NCtxTrain int `json:"n_ctx_train"`
			} `json:"meta"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return 0, false
	}
	for _, m := range result.Data {
		if (modelID != "" && m.ID == modelID) || len(result.Data) == 1 {
			if m.MaxModelLen > 0 {
				return m.MaxModelLen, true
			}
			if m.Meta.NCtxTrain > 0 {
				return m.Meta.NCtxTrain, true
			}
		}
	}
	return 0, true
}
