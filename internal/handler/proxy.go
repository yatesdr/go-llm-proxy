package handler

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"

	"go-llm-proxy/internal/api"
	"go-llm-proxy/internal/auth"
	"go-llm-proxy/internal/config"
	"go-llm-proxy/internal/httputil"
	"go-llm-proxy/internal/lb"
	"go-llm-proxy/internal/metrics"
	"go-llm-proxy/internal/pipeline"
	"go-llm-proxy/internal/usage"
)

type ProxyHandler struct {
	config   *config.ConfigStore
	client   *http.Client
	usage    *usage.UsageLogger // nil if logging disabled
	pipeline *pipeline.Pipeline
}

func NewProxyHandler(cs *config.ConfigStore, usage *usage.UsageLogger, pipeline *pipeline.Pipeline) *ProxyHandler {
	return &ProxyHandler{
		config:   cs,
		usage:    usage,
		pipeline: pipeline,
		client:   httputil.NewHTTPClient(),
	}
}

// proxyRequestContext bundles the per-request metadata that flows through the
// proxy handler methods, avoiding 10+ parameter sprawl.
type proxyRequestContext struct {
	model       *config.ModelConfig
	modelName   string
	aliasFrom   string
	endpoint    string
	requestBody []byte
	keyName     string
	keyHash     string
	startTime   time.Time
}

func (p *ProxyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httputil.WriteError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	cleanPath := path.Clean(r.URL.Path)
	requireAnthropic := false
	if strings.HasPrefix(cleanPath, "/anthropic/") {
		cleanPath = strings.TrimPrefix(cleanPath, "/anthropic")
		requireAnthropic = true
	}

	if !AllowedPaths.MatchString(cleanPath) {
		httputil.WriteError(w, http.StatusNotFound, "unsupported endpoint")
		return
	}

	bodyLimit := p.config.Get().RequestBodyLimit()
	r.Body = http.MaxBytesReader(w, r.Body, bodyLimit)
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		logBodyLimit(r, err, bodyLimit)
		httputil.WriteError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}

	contentType := r.Header.Get("Content-Type")
	isMultipart := strings.HasPrefix(contentType, "multipart/form-data")

	var modelName string
	if isMultipart {
		modelName = ExtractModelFromMultipart(body, contentType)
	} else {
		modelName = ExtractModelFromJSON(body)
	}
	if modelName == "" {
		httputil.WriteError(w, http.StatusBadRequest, "missing model field in request")
		return
	}

	cfg := p.config.Get()
	requestedModel := modelName
	modelName = config.ResolveModelName(cfg, requestedModel)
	aliasFrom := ""
	if modelName != requestedModel {
		aliasFrom = requestedModel
		slog.Info("resolved model alias", "model", modelName, "alias_from", aliasFrom)
		if isMultipart {
			body = RewriteModelInMultipart(body, contentType, modelName)
		} else {
			body = RewriteModelName(body, modelName)
		}
	}

	key := auth.KeyFromContext(r.Context())
	if !auth.KeyAllowsModel(key, modelName) {
		httputil.WriteError(w, http.StatusForbidden, "not authorized for requested model")
		return
	}

	model := config.FindModel(cfg, modelName)
	if model == nil {
		RecordUnknownRequest(r, requestedModel, strings.TrimPrefix(cleanPath, "/v1/"))
		httputil.WriteError(w, http.StatusNotFound, "unknown model")
		return
	}

	if requireAnthropic && model.Type != config.BackendAnthropic {
		httputil.WriteError(w, http.StatusBadRequest, "model is not an anthropic backend")
		return
	}

	// Pick a backend for this request (sticky across a conversation's turns).
	// Everything below sees the chosen backend through the model view, so
	// search loops, probes, and pipeline sub-requests inherit it.
	r = withAffinity(r, body)
	model, releaseBackend := lb.ResolveModel(cfg, model, body)
	defer releaseBackend()
	if key != nil {
		defer trackMetricsInFlight(config.KeyHash(key.Key), modelName)()
	} else {
		defer trackMetricsInFlight("", modelName)()
	}

	if model.Model != modelName {
		if isMultipart {
			body = RewriteModelInMultipart(body, contentType, model.Model)
		} else {
			body = RewriteModelName(body, model.Model)
		}
	}

	// AWS Bedrock backends use the Converse API (translated from Chat
	// Completions, signed with SigV4 or a Bedrock API key). Dispatched here
	// because the wire protocol diverges entirely from the standard OpenAI-
	// compatible passthrough below. Implementation in proxy_bedrock.go.
	if model.Type == config.BackendBedrock {
		if cleanPath != "/v1/chat/completions" {
			httputil.WriteError(w, http.StatusBadRequest,
				"bedrock models only support /v1/chat/completions on this endpoint; use /v1/messages for the Anthropic protocol")
			return
		}
		if isMultipart {
			httputil.WriteError(w, http.StatusBadRequest, "multipart requests are not supported for bedrock backends")
			return
		}
		keyName := ""
		keyHash := ""
		if key != nil {
			keyName = key.Name
			keyHash = usage.HashKey(key.Key)
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Duration(model.Timeout)*time.Second)
		defer cancel()
		p.handleBedrockChat(ctx, w, body, modelName, aliasFrom, model, keyName, keyHash, r.Header.Get("X-Request-ID"), time.Now())
		return
	}

	// Pipeline + search: parse body once for both if needed.
	isChatCompletions := cleanPath == "/v1/chat/completions" && !isMultipart
	var parsedChatReq map[string]any

	if p.pipeline != nil && isChatCompletions && p.pipeline.BodyNeedsProcessing(body) {
		if err := json.Unmarshal(body, &parsedChatReq); err != nil {
			slog.Warn("pipeline: failed to parse request body for processing", "error", err)
		} else {
			processed, pErr := p.pipeline.ProcessRequest(r.Context(), parsedChatReq, model)
			if pErr != nil {
				slog.Warn("pipeline: processing failed, sending original request", "error", pErr)
			} else {
				parsedChatReq = processed
				if newBody, mErr := json.Marshal(processed); mErr != nil {
					slog.Error("pipeline: failed to re-marshal processed request", "error", mErr)
				} else {
					body = newBody
				}
			}
		}
	}

	// Check if post-response search is possible. Reuse already-parsed body if available.
	searchEnabled := false
	if p.pipeline != nil && isChatCompletions && p.pipeline.ResolveWebSearchKey(model) != "" {
		if parsedChatReq != nil {
			searchEnabled = true
		} else if err := json.Unmarshal(body, &parsedChatReq); err == nil {
			searchEnabled = true
		}
	}

	// Apply model's default sampling parameters and extra_body to Chat Completions requests.
	if isChatCompletions && model.HasRequestDefaults() {
		if parsedChatReq == nil {
			if err := json.Unmarshal(body, &parsedChatReq); err != nil {
				slog.Warn("failed to parse chat request for defaults", "error", err)
			}
		}
		if parsedChatReq != nil {
			model.ApplySamplingDefaults(parsedChatReq)
			if newBody, err := json.Marshal(parsedChatReq); err == nil {
				body = newBody
			}
		}
	}

	// Anthropic backends expose Messages rather than Chat Completions. The
	// dedicated bridge translates both request and response shapes while
	// preserving the Chat pipeline, model defaults, sticky backend selection,
	// failover, tools, and streaming semantics.
	if model.Type == config.BackendAnthropic && isChatCompletions {
		keyName, keyHash := "", ""
		if key != nil {
			keyName = key.Name
			keyHash = usage.HashKey(key.Key)
		}
		slog.Info("proxying chat completions request (anthropic translation)",
			"model", modelName, "key", keyName)
		p.handleAnthropicChat(w, r, body, modelName, aliasFrom, model, cfg, parsedChatReq,
			searchEnabled, keyName, keyHash, time.Now())
		return
	}

	// Build the upstream URL.
	relPath := cleanPath
	if model.Type != config.BackendAnthropic {
		relPath = strings.TrimPrefix(cleanPath, "/v1")
	}
	upstreamURL := strings.TrimRight(model.Backend, "/") + relPath

	// model.Timeout bounds the wait for response headers and non-streaming
	// bodies; it is disarmed below once the response turns out to be a 2xx
	// event stream (see armUntilHeaders).
	ctx, cancel, disarmTimeout := armUntilHeaders(r.Context(), model)
	defer cancel()
	// One search budget for every round of this request's search loop.
	ctx = pipeline.WithSearchBudget(ctx, 0)

	upReq, err := http.NewRequestWithContext(ctx, r.Method, upstreamURL, bytes.NewReader(body))
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "failed to create upstream request")
		return
	}

	copyHeaders(upReq.Header, r.Header, model.Type)
	applyBackendAuthHeaders(upReq, model)

	keyName := ""
	keyHash := ""
	if key != nil {
		keyName = key.Name
		keyHash = usage.HashKey(key.Key)
	}
	slog.Info("proxying request", "model", modelName, "path", cleanPath, "key", keyName)

	startTime := time.Now()
	rc := proxyRequestContext{
		model: model, modelName: modelName, aliasFrom: aliasFrom, endpoint: cleanPath,
		requestBody: body, keyName: keyName, keyHash: keyHash, startTime: startTime,
	}

	resp, err := p.client.Do(upReq)

	// One-shot failover: a transport error or 5xx from the chosen backend —
	// before anything was written to the client — retries once on another
	// model replica. A cold prefix cache beats a 502.
	if (err != nil && ctx.Err() == nil) || (err == nil && resp.StatusCode >= 500) {
		if alt, altRelease := lb.ResolveAlternate(cfg, model, model.Backend); alt != nil {
			defer altRelease()
			// The failed attempt is recorded here; with no alternate the
			// outcome is recorded once, below / by logUsage.
			lb.RecordAttempt(model.Backend, statusOf(resp), err, false)
			slog.Warn("failing over to alternate backend",
				"model", modelName, "failed", model.Backend, "alternate", alt.Backend, "error", err)
			if resp != nil {
				resp.Body.Close()
			}
			model = alt
			rc.model = alt
			altReq, altErr := http.NewRequestWithContext(ctx, r.Method, strings.TrimRight(model.Backend, "/")+relPath, bytes.NewReader(body))
			if altErr == nil {
				copyHeaders(altReq.Header, r.Header, model.Type)
				applyBackendAuthHeaders(altReq, model)
				resp, err = p.client.Do(altReq)
			}
		}
	}

	if err != nil {
		lb.RecordAttempt(model.Backend, 0, err, r.Context().Err() != nil)
		if ctx.Err() != nil {
			httputil.WriteError(w, http.StatusGatewayTimeout, "upstream request timed out")
			return
		}
		slog.Error("upstream request failed", "error", err, "model", modelName)
		httputil.WriteError(w, http.StatusBadGateway, "upstream request failed")
		return
	}
	defer resp.Body.Close()

	isStreaming := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	disarmIfStream(resp, disarmTimeout)

	copyResponseHeaders(w, resp)
	httputil.SetSecurityHeaders(w)

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxUpstreamErrorReadBytes))
		slog.Error("upstream returned error", "model", modelName, "status", resp.StatusCode,
			"body", scrubErrorBodyForLog(errBody))
		if model.Type == config.BackendAnthropic {
			httputil.WriteError(w, resp.StatusCode, fmt.Sprintf("backend returned HTTP %d", resp.StatusCode))
		} else {
			// Same cleaned message and OpenAI error code the Responses
			// endpoint returns, so clients see why a request was rejected.
			writeUpstreamError(w, classifyUpstreamError(resp.StatusCode, errBody, resp.Header))
		}

		logUsage(p.usage, usageLogInput{
			startTime: startTime, statusCode: resp.StatusCode,
			keyName: keyName, keyHash: keyHash,
			model: modelName, aliasFrom: aliasFrom, endpoint: cleanPath,
			backend:      model.Backend,
			requestBytes: int64(len(body)), responseBytes: int64(len(errBody)),
		})
		return
	}

	if searchEnabled && !isStreaming {
		p.handleNonStreamingWithSearch(w, resp, parsedChatReq, rc)
		return
	}
	if searchEnabled && isStreaming {
		p.handleStreamingWithSearch(ctx, w, resp, parsedChatReq, rc)
		return
	}

	// For Chat Completions (without search), filter <think> tags from content.
	if isChatCompletions && isStreaming {
		usageData := streamChatWithThinkFilter(w, resp)
		logUsageFromChatResponse(p.usage, usageData, rc, 0)
		return
	}
	if isChatCompletions && !isStreaming {
		p.handleNonStreamingChatWithFilter(w, resp, rc)
		return
	}

	w.WriteHeader(resp.StatusCode)
	p.streamRawResponse(w, resp, rc, isStreaming)
}

// maxUsageCaptureBytes bounds how much of the upstream response body we
// keep in memory for token-usage extraction. Non-streaming responses carry
// usage near the top of the JSON; streaming responses carry the include_usage
// chunk near the end. Capturing the full body (up to MaxResponseBodySize =
// 100 MB) into a buffer per request doesn't scale under concurrency — a
// handful of parallel large streams can OOM the process.
//
// For non-streaming, 1 MB is well beyond any realistic LLM response (even
// 100K tokens of JSON is ~400 KB).
//
// For streaming, we capture both the prefix (first chunk often has model
// metadata) and the tail (final chunk has usage), which is handled below
// via a head+tail ring strategy.
const (
	maxUsageCaptureBytes   = 1 * 1024 * 1024
	streamTailCaptureBytes = 64 * 1024
)

// streamRawResponse streams the upstream response to the client without parsing.
func (p *ProxyHandler) streamRawResponse(w http.ResponseWriter, resp *http.Response,
	rc proxyRequestContext, isStreaming bool) {

	flusher, canFlush := w.(http.Flusher)
	buf := make([]byte, 4096)
	var totalBytes int64
	capture := newCaptureBuffer(isStreaming)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			totalBytes += int64(n)
			if totalBytes > api.MaxResponseBodySize {
				slog.Error("upstream response exceeded size limit", "model", rc.modelName, "bytes", totalBytes)
				capture.discard()
				break
			}
			if p.usage != nil {
				capture.write(buf[:n])
			}
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				break
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if readErr != nil {
			break
		}
	}

	var tokens usage.TokenUsage
	if body := capture.bytes(); body != nil {
		tokens = usage.ExtractTokenUsage(body, rc.model.Type, isStreaming)
	}
	durMS := time.Since(rc.startTime).Milliseconds()
	observeMetrics(metrics.Observation{
		KeyHash:      rc.keyHash,
		Model:        rc.modelName,
		Endpoint:     rc.endpoint,
		Backend:      rc.model.Backend,
		StatusCode:   resp.StatusCode,
		InputTokens:  int64(tokens.InputTokens),
		OutputTokens: int64(tokens.OutputTokens),
		DurationMS:   durMS,
	})
	if p.usage != nil {
		rec := usage.UsageRecord{
			Timestamp:     rc.startTime,
			KeyHash:       rc.keyHash,
			KeyName:       rc.keyName,
			Model:         rc.modelName,
			AliasFrom:     rc.aliasFrom,
			Backend:       rc.model.Backend,
			Endpoint:      rc.endpoint,
			StatusCode:    resp.StatusCode,
			RequestBytes:  int64(len(rc.requestBody)),
			ResponseBytes: totalBytes,
			InputTokens:   tokens.InputTokens,
			OutputTokens:  tokens.OutputTokens,
			TotalTokens:   tokens.TotalTokens,
			DurationMS:    durMS,
		}
		p.usage.Log(rec)
	}
}

// handleNonStreamingWithSearch parses a non-streaming Chat Completions response,
// detects web_search tool calls, executes them, and re-sends until a final response.
func (p *ProxyHandler) handleNonStreamingWithSearch(w http.ResponseWriter, resp *http.Response,
	chatReq map[string]any, rc proxyRequestContext) {

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, api.MaxResponseBodySize))
	if err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "failed to read upstream response")
		return
	}

	var chatResp api.ChatResponse
	if err := json.Unmarshal(respBody, &chatResp); err != nil {
		w.WriteHeader(resp.StatusCode)
		w.Write(respBody)
		return
	}

	if len(chatResp.Choices) > 0 && pipeline.HasSearchToolCall(chatResp.Choices[0].Message.ToolCalls) {
		ctx := resp.Request.Context()
		finalResp, err := p.pipeline.HandleNonStreamingSearchLoop(ctx, chatReq, rc.model, &chatResp,
			func(req map[string]any) (*api.ChatResponse, error) {
				return sendChatCompletionsRequest(ctx, p.client, req, rc.model)
			}, 5)
		if err != nil {
			slog.Error("proxy search loop failed", "model", rc.modelName, "error", err)
		} else {
			chatResp = *finalResp
		}
	}

	// Filter think tags from content.
	filterNonStreamingContent(&chatResp)

	finalBody, err := json.Marshal(chatResp)
	if err != nil {
		finalBody = respBody
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(finalBody)

	logUsageFromChatResponse(p.usage, chatResp.Usage, rc, int64(len(finalBody)))
}

// handleNonStreamingChatWithFilter handles non-streaming Chat Completions responses,
// filtering <think>...</think> tags from the content.
func (p *ProxyHandler) handleNonStreamingChatWithFilter(w http.ResponseWriter, resp *http.Response, rc proxyRequestContext) {
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, api.MaxResponseBodySize))
	if err != nil {
		httputil.WriteError(w, http.StatusBadGateway, "failed to read upstream response")
		return
	}

	var chatResp api.ChatResponse
	if err := json.Unmarshal(respBody, &chatResp); err != nil {
		// Can't parse - pass through unchanged.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		w.Write(respBody)
		return
	}

	// Filter think tags from content.
	filterNonStreamingContent(&chatResp)

	finalBody, err := json.Marshal(chatResp)
	if err != nil {
		finalBody = respBody
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(finalBody)

	logUsageFromChatResponse(p.usage, chatResp.Usage, rc, int64(len(finalBody)))
}

// handleStreamingWithSearch parses an SSE stream from a Chat Completions backend,
// detecting web_search tool calls. If found, it executes the search and re-streams.
// If no search calls are detected, the stream passes through to the client unchanged.
func (p *ProxyHandler) handleStreamingWithSearch(ctx context.Context, w http.ResponseWriter,
	resp *http.Response, chatReq map[string]any, rc proxyRequestContext) {

	flusher, canFlush := w.(http.Flusher)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	flush := func() {
		if canFlush {
			flusher.Flush()
		}
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 256*1024), 256*1024)

	var searchState pipeline.StreamingSearchState
	var finishReason string
	var usageData *api.ChunkUsage
	var bufferedLines []string
	buffering := false
	var contentAccum strings.Builder
	var responseBytes int64

	for scanner.Scan() {
		line := scanner.Text()
		responseBytes += int64(len(line)) + 1

		if responseBytes > api.MaxResponseBodySize {
			break
		}

		if !strings.HasPrefix(line, "data: ") {
			if !buffering {
				fmt.Fprintf(w, "%s\n", line)
				flush()
			} else {
				bufferedLines = append(bufferedLines, line)
			}
			continue
		}

		data := line[6:]
		if data == "[DONE]" {
			if !buffering {
				fmt.Fprintf(w, "data: [DONE]\n\n")
				flush()
			}
			break
		}

		var chunk api.ChatChunk
		if json.Unmarshal([]byte(data), &chunk) != nil {
			if !buffering {
				fmt.Fprintf(w, "%s\n", line)
				flush()
			}
			continue
		}

		if chunk.Usage != nil {
			usageData = chunk.Usage
		}

		if len(chunk.Choices) > 0 {
			choice := chunk.Choices[0]
			delta := choice.Delta

			if delta.Content != nil && *delta.Content != "" {
				contentAccum.WriteString(*delta.Content)
			}

			for _, tc := range delta.ToolCalls {
				if tc.ID != "" {
					if !buffering {
						buffering = true
					}
					name := ""
					if tc.Function != nil {
						name = tc.Function.Name
					}
					searchState.AccumulateToolCall(tc.ID, name)
				}
				if tc.Function != nil && tc.Function.Arguments != "" {
					searchState.AppendArgs(tc.Index, tc.Function.Arguments)
				}
			}

			if choice.FinishReason != nil {
				finishReason = *choice.FinishReason
			}
		}

		if buffering {
			bufferedLines = append(bufferedLines, line)
		} else {
			fmt.Fprintf(w, "%s\n", line)
			flush()
		}
	}

	if buffering && finishReason == "tool_calls" && searchState.OnlySearchCalls() {
		slog.Debug("proxy: detected web_search in streaming response, executing search",
			"model", rc.modelName, "calls", len(searchState.ToolCalls()))

		toolCalls := searchState.ToChatChoiceToolCalls()
		searchDone := make(chan struct{})
		var newChatReq map[string]any
		var searchErr error

		go func() {
			defer close(searchDone)
			newChatReq, _, searchErr = p.pipeline.ExecuteSearchAndResend(
				ctx, chatReq, rc.model, toolCalls, contentAccum.String())
		}()

		completed := waitForSearchOrDisconnect(ctx, searchDone,
			func() {
				fmt.Fprintf(w, ": searching\n\n")
				flush()
			},
			2*time.Second, 5*time.Second, "proxy streaming")
		if !completed {
			// Client disconnected; goroutine has been awaited so no race
			// and no leak — just stop emitting to a dead connection.
			return
		}

		if searchErr != nil {
			slog.Warn("proxy streaming search failed, replaying original", "error", searchErr)
			replayBufferedLines(w, bufferedLines)
			flush()
		} else if newChatReq != nil {
			p.reStreamFromBackend(ctx, w, flusher, canFlush, newChatReq, rc.model)
		}
	} else if buffering {
		replayBufferedLines(w, bufferedLines)
		flush()
	}

	logUsageFromChatResponse(p.usage, usageData, rc, responseBytes)
}

// replayBufferedLines writes accumulated SSE lines back to the client.
func replayBufferedLines(w http.ResponseWriter, lines []string) {
	for _, l := range lines {
		fmt.Fprintf(w, "%s\n", l)
	}
	fmt.Fprintf(w, "\ndata: [DONE]\n\n")
}

// logUsageFromChatResponse logs usage from a Chat Completions response
// (streaming or non-streaming). Thin wrapper around logUsageChat that
// extracts fields from the per-request proxyRequestContext — saves 6 lines
// of boilerplate at each of the 4 call sites in this file.
func logUsageFromChatResponse(ul *usage.UsageLogger, usageData *api.ChunkUsage,
	rc proxyRequestContext, responseBytes int64) {
	logUsageChat(ul, usageLogInput{
		startTime:     rc.startTime,
		statusCode:    http.StatusOK,
		keyName:       rc.keyName,
		keyHash:       rc.keyHash,
		model:         rc.modelName,
		aliasFrom:     rc.aliasFrom,
		backend:       rc.model.Backend,
		endpoint:      rc.endpoint,
		requestBytes:  int64(len(rc.requestBody)),
		responseBytes: responseBytes,
	}, usageData)
}

// reStreamFromBackend sends a new streaming request and forwards the SSE response raw.
func (p *ProxyHandler) reStreamFromBackend(ctx context.Context, w http.ResponseWriter,
	flusher http.Flusher, canFlush bool, chatReq map[string]any, model *config.ModelConfig) {

	chatReq["stream"] = true
	chatReq["stream_options"] = map[string]any{"include_usage": true}
	model.ApplySamplingDefaults(chatReq)
	newBody, err := json.Marshal(chatReq)
	if err != nil {
		slog.Error("proxy search re-stream: marshal failed", "error", err)
		return
	}
	flush := func() {
		if canFlush {
			flusher.Flush()
		}
	}
	if model.Type == config.BackendAnthropic {
		p.reStreamFromAnthropic(ctx, w, newBody, model, flush)
		return
	}

	upstreamURL := strings.TrimRight(model.Backend, "/") + api.ChatCompletionsPath
	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL, bytes.NewReader(newBody))
	if err != nil {
		slog.Error("proxy search re-stream: request build failed", "error", err)
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Accept", "text/event-stream")
	applyBackendAuthHeaders(upReq, model)

	resp, err := p.client.Do(upReq)
	if err != nil {
		slog.Error("proxy search re-stream: upstream failed", "error", err)
		return
	}
	defer resp.Body.Close()

	// Use the think tag filter for re-streamed content.
	reStreamWithThinkFilter(w, resp.Body, flusher, canFlush)
}
