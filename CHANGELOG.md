# Changelog

All notable changes to this project will be documented in this file.

## v0.8.3 — 2026-12-02

### Added
- Standards-compliant `GET /metrics` and `GET /v1/metrics` endpoints serving Prometheus Exposition Format `0.0.4` (and structured JSON via `?format=json` or `Accept: application/json`):
  - **Key-scoped (default):** Every API key sees strictly its own request counts, token counts, duration histograms, live in-flight count, model availability, and key-scoped `vllm:*` compatibility series — filtered to that key's allowed models with zero exposure of other keys or backend URLs.
  - **Detailed (`detailed_metrics: true` per key, toggleable in Admin → API Keys, or Admin cookie):** Adds proxy-wide aggregate metrics, per-backend health/circuit-breaker/in-flight/latency metrics, `eidonix-connect` hub site & service slot utilization, and optional upstream engine Prometheus metrics (via per-model `metrics_path: /metrics`, e.g. Flare aggregate & per-replica metrics) with `model` and `backend` labels attached.

## v0.8.2 — 2026-12-02

### Added
- `POST /v1/images/edits` added to `AllowedPaths` so OpenAI-compatible image editing requests (both multipart and JSON) proxy cleanly to image backends.

### Changed
- Updated repository, GHCR image (`ghcr.io/eidonix-ai/go-llm-proxy`), and documentation links following transfer to the `eidonix-ai` organization.

## v0.8.1 — 2026-12-02

### Fixed
- Prevented stale pre-`v0.8.0` `Path=/admin` and `Path=/usage` cookies from shadowing the unified `Path=/` login cookie by checking all matching cookies and explicitly expiring legacy cookie paths on login.

## v0.8.0 — 2026-12-02

### Added

- Per-model upstream auth header configuration (`auth_header_name`, `auth_scheme: bearer | raw`) so gateways like LiteLLM or custom proxies can receive `api_key` in a custom header instead of `Authorization: Bearer`.
- Per-model `extra_body` defaults deep-merged into outgoing Chat Completions requests (client keys and `thinking_off` win), e.g. `chat_template_kwargs: {enable_thinking: true}`.
- Unified `/admin` and `/usage` login session (admins switch between Admin and Usage without a second login; separate viewer passwords stay scoped to `/usage`; password rotation revokes active sessions), refreshed Web UI, and PaddleOCR/Audio endpoints surfaced on the Setup page.
- Usage SQLite performance & reliability: fixed `modernc.org/sqlite` `_pragma=` DSN syntax so WAL mode and `busy_timeout=5000` actually apply (eliminating `SQLITE_BUSY` errors), added a live-updated `usage_daily_rollup` table with non-blocking chunked backfill and a 15s dashboard cache.
- Security hardening: quote-safe HTML/JS escaping (`esc`/`escAttr`), fail-closed Qdrant isolation (supporting `batch`, blocking ID-based deletes, scoping `prefetch`), `connect://` identifier validation, cloud-metadata SSRF blocking in admin probes, right-to-left `X-Forwarded-For` parsing, scrubbed/capped upstream error logging, expanded private-IP SSRF ranges, and upgraded to Go 1.27.4 (0 `govulncheck` vulnerabilities).
- `POST /v1/decisions` (OpenAI's Decisions API) is proxied to the model's
  backend unchanged, like embeddings and rerank; a backend without it
  answers with its own error. Usage logging reads `input_tokens` /
  `output_tokens` when a response has no `prompt_tokens`.
- Per-key `max_concurrent` caps a key's model requests in flight at once,
  streaming or not; more get 429 with `Retry-After` until one finishes.
  0 or unset = no limit. Set it per key on the admin API Keys page.
- Upstream requests honor `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY`
  (vision image fetches excepted). See docs/deployment.md.
- `max_request_body_mb` (default 50, the previous fixed limit; 1-2048) sets
  the request body limit on every endpoint, for clients whose image or PDF
  requests exceed 50 MB. A body over the limit is logged with its path.
- Documents: `POST /restructure-pages` alongside `/layout-parsing`, and both
  under `/v1` as well, forwarding PaddleOCR-VL's pipeline contract unchanged.
  `/v1/capabilities` lists it as `documents_restructure`.
- Self-service API keys: an `enrollment` block (public URL, SMTP relay with
  STARTTLS and an optional password file, code-link download links, join
  keys limited to email domains and models) and public `/join` pages. A
  person confirms a work email through a one-time link and is shown their own
  key once, or replaces the key they have. Every submission gets the same
  answer; rate limited per IP, address and join key. Managed on the new admin
  Enrollment tab; enrolled keys show their email and join key on API Keys.
  See docs/config-reference.md.
- Claude Code auto mode: an optional `auto_mode` block (`model`,
  `block_probability`) answers the permission classifier requests on
  `/v1/messages` from the first-token logprobs of a decision model instead of a
  generated reply, with a fallback to the ordinary translated path. Settable on
  the admin Model Helpers tab. See docs/claude-code.md.
- Messages endpoint: per-model `thinking_off` (raw object merged into the Chat
  Completions request when the client disables thinking), `output_config.effort`
  to `reasoning_effort`, `output_config.format` json_schema to `response_format`,
  `disable_parallel_tool_use`, replay of thinking blocks as `reasoning_content`,
  text/content/url document sources, images and documents inside tool results,
  glob model aliases and `[1m]`-style suffix stripping, `max_tokens` clamped to
  the context window, cache-read usage and `stop_sequence` stop reasons.
- `message_start` and pings are sent as soon as the backend accepts a streaming
  request, with a ping every 15 s while it is quiet.

### Changed

- `/v1/chat/completions` and the other OpenAI-style passthrough routes return
  the backend's cleaned error message with an OpenAI error code (for example
  `context_length_exceeded`, `invalid_prompt`) instead of "backend returned
  HTTP 400", as the Responses endpoint already did.
- PDF documents are always rewritten to text for translated Messages requests
  (previously vision-capable models received the internal `pdf_data` part and
  failed); `rewrite_documents: off` now yields OpenAI `file` parts.
- Backend errors on the Messages endpoint carry the Anthropic status and type
  for the failure (backend 401/403 become 502), the scrubbed backend message,
  context-overflow errors rewritten to `prompt is too long: N tokens > M maximum`,
  and the backend's retry headers. Streaming requests that fail before any
  output get the real HTTP status instead of 200 plus an SSE error.
- Tool results are sent before user text in the same turn.
- A translated stream that ends without a `finish_reason` or with a read error
  now ends with an `overloaded_error` event instead of `end_turn`.

### Fixed

- Docker: the `linux/arm64` image contained an amd64 binary, because the
  Dockerfile's `TARGETARCH` default overrode the platform BuildKit sets.
- Responses translation: `input_text`, `input_image` and `input_file` items
  sent at the top level of `input` (no wrapping message), as Codex does for
  images in multi-turn history, were silently dropped. They now join the user
  message before them or open one, translated like the same part inside a
  message (an image that is really a PDF goes to the PDF pipeline).
- Web search: at most 5 searches per client request across every round of
  the proxy's search loop (`max_uses` can lower it, not raise it; Claude Code
  sends 8), and a round's searches run concurrently instead of one after
  another. Calls past the limit get a "limit reached" tool result instead of
  a provider call. `POST /v1/search` logs each search with its key name.
- Native Responses passthrough fills in `"detail":"auto"` on `input_image`
  parts that omit it; vLLM rejected such requests with a 400.
- The admin Detect button now reads the context window of the configured
  upstream model when a backend serves several names (vLLM
  `--served-model-name a b c`), instead of reporting none.
- Chat Completions responses keep `choices[].logprobs` (streaming and not)
  when the proxy re-serializes them to strip reasoning and think tags.
- Admin model saves no longer drop `rewrite_documents`.
- Reasoning arriving after text no longer reuses the text block's index;
  repeated tool-call ids no longer open duplicate tool blocks.
- Per-model timeout stays armed until response headers arrive on the Messages
  paths.

## v0.6.1 — 2026-08-18

### Fixed

- Context-window auto-detection no longer mutates the live config snapshot
  in place; it publishes a new immutable snapshot instead, and discards a
  detection result if the target model changed backend while the request
  was in flight.
- `UsageLogger` now owns a single writer goroutine reading from an internal
  queue, replacing the previous pattern of spawning an unsynchronized
  goroutine per logged request — removes a data race between concurrent
  logging calls and `Close()`.
- SSE keepalive writes during pipeline processing now use a channel +
  `WaitGroup` handshake instead of a mutex shared with the main response
  goroutine, guaranteeing the keepalive goroutine has fully stopped before
  the caller writes the real response.
- `usage.db` query performance: added a composite `(timestamp, key_hash,
  total_tokens)` index and used it explicitly for the per-key activity
  query (API Keys page) and the usage dashboard's per-user summary. The
  prior single-column indexes let the planner fall back to a full scan
  across every row ever logged rather than bounding to the requested
  window — increasingly expensive as the (unbounded, unpruned) usage table
  grows over the life of a deployment.

## v0.6.0 — 2026-08-18

### Added

- Redesigned admin console (Eidonix design system): rebuilt API Keys, LLM,
  Audio, and Documents pages for higher density and consistent iconography;
  in-place key reveal/rotate via modal instead of page rearrangement; custom
  searchable model picker; round health-dot status vocabulary; live
  Detect-context-window and Test-backend actions in the model editor.
- Per-model **Vision** / **Documents** / **Web Search** rewrite controls,
  each independently settable to Auto / Rewrite / None, replacing the old
  single protocol-wide pipeline toggle.
- Context-window auto-detection now also probes Anthropic and Bedrock
  backends (previously OpenAI-compatible only).
- TTS voice discovery through `GET /v1/audio/voices`, routed across the
  configured TTS backends with authentication and model restrictions intact.
- Configured Whisper and TTS workload names in the authenticated
  `GET /v1/models` discovery response.
- Docker: `GET /healthz` (unauthenticated) backs a container `HEALTHCHECK`.
- Docker: `GO_LLM_ADMIN_PASSWORD` / `GO_LLM_USAGE_DASHBOARD_PASSWORD`
  environment variables bootstrap the admin console and usage dashboard
  password without editing `config.yaml` — only used when the corresponding
  YAML field is left unset.

### Changed

- Usage metrics now flow through a bounded single-writer queue that is drained
  during shutdown, replacing per-request fire-and-forget SQLite goroutines.
- Updated the Go and Docker build toolchains to 1.26.6 and
  `golang.org/x/sys` to 0.44.0 to incorporate current security fixes.
- Auto-rewrite defaults for the vision/documents/search pipeline stages now
  key off each model's actual capability (`supports_vision`, whether a
  search key resolves) instead of its backend protocol — a vision-incapable
  model on an Anthropic-protocol backend (e.g. MiniMax) no longer silently
  skips image/document rewriting.
- Audio response chunks are flushed immediately and carry
  `X-Accel-Buffering: no`, allowing interactive TTS playback through nginx.
- Docker Compose now mounts the `/config` directory rather than the
  `config.yaml` file directly — a single-file bind mount fails the admin
  UI's atomic write-then-rename with `device or resource busy`.
- Docker image now defaults usage logging to `/data/usage.db`, inside the
  persisted volume, instead of a relative path that landed outside it.
- Docker build context now respects `.dockerignore` from the repository
  root (previously ignored, since `docker/.dockerignore` was never read by
  a build invoked with `context: .`), cutting the published image's build
  context from ~580MB to under 2MB.

### Fixed

- Context-window auto-detection now publishes immutable config snapshots
  instead of mutating models still being read by live requests.
- Streaming pipeline keepalives are fully joined before the response handler
  resumes writing, preventing concurrent writes to `http.ResponseWriter`.
- Usage logging now drains accepted records before SQLite closes, preventing
  the final requests during graceful shutdown from losing their metrics.
- OpenAI `POST /v1/chat/completions` requests targeting an Anthropic-type
  backend are now translated to `/v1/messages` instead of being passed to the
  nonexistent upstream `/v1/chat/completions` route. Request and response
  translation covers streaming, tools, images, sampling fields, usage, model
  aliases, proxy-managed search resends, and one-shot backend failover.
- Saving the web search key configuration no longer fails with "missing key"
  on a config that only has the legacy singular `web_search_key` field set.
- `+ Add Key` button no longer wraps onto its own line in the API Keys card
  header.

## v0.5.0 — 2026-08-16

### Added

- Dedicated **Audio** configuration for Whisper transcription/translation and
  TTS speech generation, each with its own model name, upstream model, timeout,
  and backend list.
- Dedicated **Documents** configuration for PaddleOCR using its official
  `POST /layout-parsing` request and response contract.
- Direct PaddleOCR layout extraction in the PDF pipeline. Native PDF text stays
  first; scanned documents use PaddleOCR Markdown before the legacy OCR/vision
  fallbacks.
- Admin health tests for Chat, Audio, and Document backends.

### Changed

- Removed named pools from the active configuration model. Every Chat, Audio,
  and Document service now owns a `backends` list directly; adding another
  backend to that list adds capacity and enables balancing/failover.
- Replaced the Pools and Processors-oriented admin workflow with focused
  **Chat**, **Audio**, and **Documents** tabs.
- Simplified and made the admin interface responsive for narrow screens.
- Audio and Document routing now shares the backend health, draining,
  concurrency, weighted selection, circuit-breaker, and one-shot failover
  behavior used by Chat.

### Compatibility

- Existing `backend`, model-level `api_key`, `pool`, and top-level `pools`
  configuration is migrated once at startup to model-owned backend lists. The
  original file is preserved as `config.yaml.pre-backend-lists`.
- Legacy generic OCR/audio model configuration remains readable as a fallback
  during rollout, while the new admin interface writes only the dedicated
  Audio and Documents sections.

### Verified

- Full unit suite, race tests for config/routing/handler/pipeline packages,
  `go vet ./...`, static Linux/amd64 build, admin JavaScript syntax checks, and
  the live PaddleOCR 1.6 `/layout-parsing` contract on CN0.

## v0.3.9

### Security

- **Per-model `processors.web_search_key` was returned in plaintext** by `/admin/models/data` and rendered into a plain-text HTML input on every edit-modal open. All other model secrets (`api_key`, `aws_secret_key`, `aws_session_token`) were masked, but the per-model web search key was missed — an admin opening the Models page would ship the literal key value to the browser over the admin session. Fixed by switching to the same Rotate/Clear UX used by the other secrets: `/admin/models/data` now returns `has_web_search_key` + `web_search_key_mask` (via `MaskSecret`) rather than the raw value, the DTO field is pointer-typed (`*string`) so omitted means "preserve existing" and empty means "clear", and `processorsInputDTO.toConfig` copies the previous value from `existing.Processors.WebSearchKey` when the client omits the field. Form UI uses the shared `secretField` helper, so blank-rotate-with-Save is a no-op (can't accidentally wipe the stored key).

## v0.3.8

### Added

- **Admin Processors page** at `/admin/processors`. Global configuration for vision, audio, and OCR processor models plus the web search API key, via dropdowns wired to the model list (vision dropdown filters to `supports_vision: true`; audio to `supports_audio: true`). Single-key web search for now — multi-provider cascading (Brave/Tavily fall-through) is tracked as follow-up. Routes registered in `main.go`; new tab in the admin nav.
- **`supports_audio` field** on `ModelConfig`, mirroring `supports_vision`. Surfaces as a purple "audio" pill on the model status page alongside the existing "vision" pill. Auto-inferred when a model is named as the global `processors.audio`.
- **Audio processor slot in `ProcessorsConfig`** (new `audio` field). The config value is validated, persisted via `UpdateProcessors`, and carried through reference tracking (`modelReferrers` / `stripModelReferences`). The actual audio-transcription pipeline stage that consumes the field is scheduled for v0.3.9 — the admin page surfaces a hint noting this.
- **Three-tier data-safety classification** on the model status page. Replaces the binary Safe/Warning badges with: 🟢 Local — Safe for data (self-hosted on private IP), 🟢 Bedrock — Safe for data (AWS Zero-Operator-Access; model provider walled off from prompts), 🟡 3rd Party — Warning (direct to model provider). Each tier has a tooltip explaining the underlying guarantee.
- **OpenCode GUI install path** on Windows. Generator now calls out that TUI uses `%APPDATA%\opencode\opencode.json` but GUI uses `%USERPROFILE%\.config\opencode\opencode.json`; a misplaced config is why the GUI silently failed to reach the proxy for one user.
- **`poppler-utils` in the Docker image** to enable `pdftoppm` rasterization for the PDF OCR pipeline.

### Security

- **SSRF via DNS rebinding (vision pipeline) — fixed.** The old `isSSRFSafe` check resolved the image hostname once up-front, then passed the hostname string to the vision backend, which resolved it again. A short-TTL DNS record could flip between a public IP (check) and `169.254.169.254` or loopback (fetch). Fixed structurally: the proxy now fetches the image in-process via an SSRF-safe `http.Transport` whose dialer validates every resolved IP at connect time (`net.Dialer.Control`), base64-encodes it, and forwards a `data:` URL to the vision backend — so the backend never makes an outbound request of its own. Expanded the blocklist to cover `0.0.0.0`, `::`, CGNAT (`100.64.0.0/10`), and IPv4-mapped IPv6 (`::ffff:*`).
- **Rate-limiter DoS / brute-force amplification — fixed.** Prior `evictOldest()` was an O(n) scan over up to 100,000 tracked IPs under a write lock that the auth hot path also took. An attacker with an IPv6 /64 could push the tracker to capacity, then every subsequent failed-auth request scanned 100k entries while blocking *all* auth checks system-wide. Replaced the linear scan with a doubly-linked-list LRU so insert/evict are O(1) and auth latency is independent of tracker size.
- **Usage dashboard session takeover — fixed.** Cookie value was a deterministic HMAC of the password — no per-session entropy, no server-side expiry, no way to revoke without rotating the password, no logout endpoint. Captured cookies retained access forever. Replaced with 256-bit random session tokens backed by a bounded server-side store with explicit TTL and logout. The `Secure` flag is now set only when the request arrived over TLS or from a trusted proxy (previously any client could spoof `X-Forwarded-Proto: https`).
- **AWS error-body log leakage — fixed.** Bedrock error responses include AWS account IDs, ARNs, and request IDs; these were being written verbatim to logs. Added `awsauth.ScrubAWSErrorBody` to redact identifiers before logging.
- **HTTP transport lacked phase-level timeouts.** Every upstream call used `&http.Client{}` with default transport — no dial, TLS-handshake, or response-header timeout, so a slow-loris upstream could pin a goroutine for the full context window. Added explicit timeouts at every phase plus bounded idle-connection pool.
- **Qdrant admin-endpoint isolation bypass — fixed.** App keys could list, create, or delete collections through `/qdrant/collections/*` — the isolation filter only applied to points-level routes. Flipped to strict allowlist: only isolation-covered operational paths (points upsert / search / scroll / query / count / delete + GET collection schema) are accepted. All other paths return 403.
- **Bedrock streaming size cap.** `streamBedrockToAnthropicSSE` / `streamBedrockToChatSSE` had no aggregate byte limit; a compromised or runaway upstream could stream unbounded data. Now capped at `api.MaxResponseBodySize` (100 MB), matching every other SSE path.
- **Goroutine leak + data race on client disconnect during streaming search.** When a client disconnected mid-search, the handler broke out of its wait loop but left the search goroutine running and read its output variables racily. Extracted `waitForSearchOrDisconnect` helper that awaits the goroutine (bounded by a grace period) before returning, applied to all three streaming handlers (Messages, Responses, ProxyChat).
- **Memory bloat on large streaming responses.** `streamRawResponse` captured the full body (up to 100 MB) into memory solely for token-usage extraction, doubling memory per request and risking OOM under concurrency. Introduced `captureBuffer` that keeps a 16 KB prefix + 64 KB rolling tail for streaming (enough to catch both the first-chunk metadata and the final `include_usage` chunk), or a 1 MB cap for non-streaming.
- **Multipart model-field OOM — fixed.** `ExtractModelFromMultipart` read the `model` field via `io.ReadAll` with no size cap; a 50 MB field could OOM the parser. Now capped at 1 KB.
- **Auth timing side-channel — fixed.** `findKey` and `findAppKey` early-returned on the first matching key, leaking which index matched via total request latency. Changed to iterate all keys unconditionally so total time is independent of match position.

- **SSRF via DNS rebinding (vision pipeline) — fixed.** The old `isSSRFSafe` check resolved the image hostname once up-front, then passed the hostname string to the vision backend, which resolved it again. A short-TTL DNS record could flip between a public IP (check) and `169.254.169.254` or loopback (fetch). Fixed structurally: the proxy now fetches the image in-process via an SSRF-safe `http.Transport` whose dialer validates every resolved IP at connect time (`net.Dialer.Control`), base64-encodes it, and forwards a `data:` URL to the vision backend — so the backend never makes an outbound request of its own. Expanded the blocklist to cover `0.0.0.0`, `::`, CGNAT (`100.64.0.0/10`), and IPv4-mapped IPv6 (`::ffff:*`).
- **Rate-limiter DoS / brute-force amplification — fixed.** Prior `evictOldest()` was an O(n) scan over up to 100,000 tracked IPs under a write lock that the auth hot path also took. An attacker with an IPv6 /64 could push the tracker to capacity, then every subsequent failed-auth request scanned 100k entries while blocking *all* auth checks system-wide. Replaced the linear scan with a doubly-linked-list LRU so insert/evict are O(1) and auth latency is independent of tracker size.
- **Usage dashboard session takeover — fixed.** Cookie value was a deterministic HMAC of the password — no per-session entropy, no server-side expiry, no way to revoke without rotating the password, no logout endpoint. Captured cookies retained access forever. Replaced with 256-bit random session tokens backed by a bounded server-side store with explicit TTL and logout. The `Secure` flag is now set only when the request arrived over TLS or from a trusted proxy (previously any client could spoof `X-Forwarded-Proto: https`).
- **AWS error-body log leakage — fixed.** Bedrock error responses include AWS account IDs, ARNs, and request IDs; these were being written verbatim to logs. Added `awsauth.ScrubAWSErrorBody` to redact identifiers before logging.
- **HTTP transport lacked phase-level timeouts.** Every upstream call used `&http.Client{}` with default transport — no dial, TLS-handshake, or response-header timeout, so a slow-loris upstream could pin a goroutine for the full context window. Added explicit timeouts at every phase plus bounded idle-connection pool.
- **Qdrant admin-endpoint isolation bypass — fixed.** App keys could list, create, or delete collections through `/qdrant/collections/*` — the isolation filter only applied to points-level routes. Flipped to strict allowlist: only isolation-covered operational paths (points upsert / search / scroll / query / count / delete + GET collection schema) are accepted. All other paths return 403.
- **Bedrock streaming size cap.** `streamBedrockToAnthropicSSE` / `streamBedrockToChatSSE` had no aggregate byte limit; a compromised or runaway upstream could stream unbounded data. Now capped at `api.MaxResponseBodySize` (100 MB), matching every other SSE path.
- **Goroutine leak + data race on client disconnect during streaming search.** When a client disconnected mid-search, the handler broke out of its wait loop but left the search goroutine running and read its output variables racily. Extracted `waitForSearchOrDisconnect` helper that awaits the goroutine (bounded by a grace period) before returning, applied to all three streaming handlers (Messages, Responses, ProxyChat).
- **Memory bloat on large streaming responses.** `streamRawResponse` captured the full body (up to 100 MB) into memory solely for token-usage extraction, doubling memory per request and risking OOM under concurrency. Introduced `captureBuffer` that keeps a 16 KB prefix + 64 KB rolling tail for streaming (enough to catch both the first-chunk metadata and the final `include_usage` chunk), or a 1 MB cap for non-streaming.
- **Multipart model-field OOM — fixed.** `ExtractModelFromMultipart` read the `model` field via `io.ReadAll` with no size cap; a 50 MB field could OOM the parser. Now capped at 1 KB.
- **Auth timing side-channel — fixed.** `findKey` and `findAppKey` early-returned on the first matching key, leaking which index matched via total request latency. Changed to iterate all keys unconditionally so total time is independent of match position.

### Changed

- Consolidated ten hand-rolled `usage.UsageRecord` constructions behind a single `logUsage` helper with typed `logUsageChat` / `logUsageConverse` adapters; fields can no longer drift between call sites.
- Extracted `prepareBedrockRequest` plumbing shared by `MessagesHandler.handleBedrock` and `ProxyHandler.handleBedrockChat` (URL build, SigV4 vs API-key auth, headers).
- Split model-extraction / multipart rewrite helpers out of `shared.go` into a dedicated `model_rewrite.go`.
- Rate limiter exposes `IsTrustedProxy` for reuse by the usage dashboard's TLS-detection path.
- **Pipeline output uses XML-like tags** so target models don't conflate pipeline-injected content with user-authored text. `[Image description: ...]` → `<image_description>...</image_description>`; `[Page text: ...]` → `<page_text>...</page_text>`; `[PDF: foo.pdf]\n\n...` → `<pdf_content filename="foo.pdf" source="text|ocr|vision">\n...\n</pdf_content>`. Failure strings are unchanged. Breaking for downstream consumers that parsed the bracket format — no public schema involved, but operators with custom logging on these strings should update.
- **Context-window detection precedence flipped.** Backend-detected values now win over configured values (the live backend is more authoritative than a hand-edit). Config-provided `context_window` is now the fallback, used only when detection errors or returns zero. Previously detection was skipped entirely when config had a value set, so a stale config permanently masked the real backend capability.
- **Model-edit admin form restructured.** Required fields (name, type, backend, upstream model, api_key) grouped at the top under a blue "Required" heading; dashed separator; optional sections ordered by likelihood of needing configuration: Capabilities → Bedrock credentials → Protocol overrides → Sampling defaults → Per-model processors. Every tooltip updated to document the default value and explain when you'd change the field.
- **Admin table layout rebuilt.** Switched to `table-layout:fixed` with explicit column widths on every `<th>`; action-button cell no longer applies `display:flex` directly to `<td>` (which broke table-row baseline alignment) — flex now lives on an `.action-group` div inside the cell; uniform 48px row height; shared container widened from 960px to 1200px. Fixes cross-page row-height drift, Delete-button clipping, and Models-page horizontal overflow on the 8-column layout.
- **Secret rotation is non-destructive when input is blank.** On both the model-edit form and the processors page, clicking Rotate then Save with an empty input is now a no-op (previously it sent `""` to the backend and wiped the stored value). The explicit Clear button remains the only way to delete a secret. Input placeholders updated to make the semantics obvious at a glance.

### Fixed

- **Bedrock context window auto-detection.** v0.3.7 attempted a `/models` probe against `bedrock-runtime.*.amazonaws.com`, which doesn't exist on that endpoint, producing a spurious warning for every Bedrock model at startup. Replaced with a prefix-match lookup table of well-known Bedrock models (Claude, Nova, Llama, Mistral, Cohere, Z.ai GLM, DeepSeek, Titan) so common models get a sensible default. Unknown models log at debug (not warn) and the operator can always set `context_window` explicitly.
- **Bedrock models missing `context_window` in `/v1/models`.** Non-lookup-table Bedrock models (`zai.glm-4.7`, `moonshot.kimi-k2-thinking`) were dropped from the response because detection returned 0 and never wrote a value; the config-provided override was ignored because the old code path treated the config value as a reason to *skip* detection entirely. The new precedence (see Changed) preserves config values as fallback when detection returns zero.
- **JS SyntaxError breaking the admin Users and Models pages.** Go raw-string literals `\\'` produced `\\'` in the emitted JS, which the browser parsed as escaped-backslash + string-terminator — a parse error on `newKeyVal\'` that stopped the admin JS bundle from executing, leaving the table stuck on "Loading…". Corrected to `\'` in `admin_users.go:222` and `admin_models.go:571-572`.
- **Flaky Bedrock context-window lookup.** `lookupBedrockContextWindow` iterated the map until the first prefix match; map iteration is random in Go, so `cohere.command-r-plus-v1:0` could match `cohere.command` (4000) before `cohere.command-r-plus` (128000). Switched to longest-prefix-match so the result is deterministic.
- **Scanned-PDF extraction broken via Anthropic Messages.** `processPDFs` picked exactly one fallback model (OCR if configured, else vision) and called it once. Since paddleOCR-style OCR backends reject raw `data:application/pdf` input, every scanned PDF silently failed. Replaced with a three-stage cascade: native text extraction → rasterize PDF to PNG pages → send each page to dedicated OCR model → vision fallback with raw PDF. Rasterization uses `pdftoppm` (poppler-utils) or `gs` (Ghostscript) if available; if neither is installed, stage 2 is skipped and the vision model handles scanned PDFs directly.
- **Tool-role image OCR failure was terminal.** Parallel fix in `processImages`: tool-role images (Codex `view_image` output, screenshots) now cascade OCR → vision. User-role natural photos keep the vision-only path — dedicated OCR models hallucinate on photographs and this is documented in the code.
- **Failure cache poisoning.** PDF extraction failures were written to `pdfCache.Store` (permanent). Added `boundedCache.StoreWithTTL` and moved all cascade failure placeholders to a 5-minute TTL so transient upstream hiccups no longer permanently block a document.
- **Cross-API PDF ingestion inconsistency.** Chat Completions and Responses API clients submitting PDFs as `image_url` with `data:application/pdf;base64,...` were silently routed through the vision pipeline (which can't extract text reliably). Added `NormalizePDFDataURLs` which runs before image and PDF processing, converting any PDF data URL into the pipeline-internal `pdf_data` shape that Anthropic's `document` block already produced. The Responses translator also emits `pdf_data` directly for `input_image` parts whose URL is a PDF data URL, so Codex-style clients route correctly from entry point.
- **Vision response parser ignored `reasoning_content`.** `describeImage` read only `message.content`; reasoning vision backends (Qwen3-VL variants that thought before answering) could emit an empty `content` with the actual description in `reasoning_content`, especially when `finish_reason=length` truncated mid-thinking. Now falls back to `reasoning_content` when `content` is empty.
- Race in `TestHealthStore_AuthHeaders` — concurrent health-check goroutines wrote to shared captured-header vars without synchronization.
- Broken indentation under bare-brace `else` branches in `messages.go` (compile-correct today, trap for the next edit).
- Dead `applyConverseSamplingDefaultsForChat` one-line wrapper removed.
- `.gitignore` now covers platform-suffixed build artifacts (`go-llm-proxy-linux`, etc).

### Verified

- Live-tested end-to-end against AWS Bedrock (`zai.glm-4.7-flash` on-demand + `us.amazon.nova-lite-v1:0` inference profile, us-east-2) across all four client × stream-mode combinations plus tool calls.
- Empirically confirmed `/v1/models` now reports `context_window` for `zai.glm-4.7` (202752) and `moonshot.kimi-k2-thinking` (262144) from the configured values.
- Full unit test suite (`go test -race ./...`) green across all packages.
- New cascade tests cover: OCR success + vision not called; OCR empty → vision rescues; OCR error → vision rescues; both fail → TTL-cached placeholder; single-processor configuration does not duplicate calls; user-role images never hit OCR.
- Cross-API normalization tested for Anthropic Messages (`document`), Chat Completions (`image_url` with PDF data URL), and Responses API (`input_image` with PDF data URL).

## v0.3.7

### Added
- **AWS Bedrock backend** — new `type: bedrock` model type proxies to Bedrock's Converse / ConverseStream API. Both `/v1/messages` (Anthropic-protocol clients) and `/v1/chat/completions` (OpenAI-protocol clients) work end-to-end against the same Bedrock-hosted model — the proxy translates each client shape to Converse, signs the request, then translates the response back. Streaming, tool calls, vision (data URLs), and reasoning content are supported in both directions. Configured per model with `region` plus either `api_key` (Bedrock API key — bearer auth) or `aws_access_key` + `aws_secret_key` (IAM credentials, falling back to `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`/`AWS_SESSION_TOKEN` env vars). Backend URL auto-derives from the region; override only for VPC endpoints.
- **Hand-rolled SigV4 signer** (`internal/awsauth`) — implements AWS Signature Version 4 for Bedrock requests. Validated against the canonical AWS-published signing-key derivation vector. No AWS SDK dependency; the implementation is ~330 lines.
- **AWS event-stream decoder** (`internal/awsstream`) — parses `application/vnd.amazon.eventstream` binary frames (prelude + headers + payload + CRC32) used by Bedrock streaming responses. Powers the streaming bridges that translate Bedrock events into Anthropic SSE and OpenAI Chat Completions SSE.
- **Inference-profile model IDs** — Bedrock cross-region inference profile IDs (e.g. `us.anthropic.claude-sonnet-4-20250514-v1:0`) are accepted unchanged as the `model` field; the proxy URL-escapes them correctly for both the request path and SigV4 canonical URI.
- **Documentation** — new "Bedrock backends" section in `docs/config-reference.md` covering both auth styles, field reference, and notes on vision / tools / reasoning. `config.yaml.example` includes a commented Bedrock entry.

### Changed
- `type` field in model config now accepts `bedrock` in addition to `openai` and `anthropic`. Unknown types still error out.
- `/v1/responses` returns a 400 with a helpful pointer (`use /v1/chat/completions or /v1/messages`) when targeted at a Bedrock-typed model — the Responses API has no Converse equivalent.

## v0.3.6

### Added
- **Qdrant vector database proxy** — new `/qdrant/*` endpoint proxies requests to a Qdrant backend with separate authentication via app keys. Configured under `services.qdrant` in config. App keys are independent from model API keys, allowing fine-grained access control for vector database operations.
- **App isolation for Qdrant** — automatic multi-tenant isolation without client changes. The proxy injects an `app` field into point payloads on writes and adds a filter clause on searches/queries to restrict results to the calling app's data. Apps cannot access each other's vectors.
- **Sampling defaults: `frequency_penalty`, `presence_penalty`, `reasoning_effort`** — three new fields in per-model `defaults` config. Injected when the client doesn't send its own values. Prevents repetition loops on prone models and gives reasoning models a default thinking budget for simple clients.

### Security
- **Qdrant path traversal protection** — `/qdrant/*` paths are normalized with `path.Clean()` and `..` sequences are rejected, preventing directory traversal attacks against the Qdrant backend.
- **Deduplicated constant-time key comparison** — extracted shared `constantTimeKeyMatch()` helper used by both model API key and app key authentication. Removed unused `FindAppKey()` from config that used non-constant-time comparison.

### Fixed
- **Context windows not refreshed on hot reload** — context window auto-detection now re-runs after config reload, so adding or changing models updates the status page without a restart.
- **Inconsistent config hot reload** — file watcher now monitors the parent directory instead of the config file directly. Editors that save via rename (vim, etc.) no longer cause the watcher to lose track of the file.
- **Content-Length mismatch on proxied responses** — removed forwarding of backend `Content-Length` header since the proxy may re-marshal the body (think tag filtering, search loops), changing its size. Go's HTTP server now sets the correct length automatically.

## v0.3.5

### Added
- **`/v1/rerank` endpoint** — added reranking to the allowed proxy paths for backends that support it.

### Fixed
- **Context window detection using training size instead of runtime** — proxy now queries the llama.cpp `/props` endpoint first for the actual runtime `n_ctx` (respects `--ctx-size`), falling back to `/models` for other backends. Previously reported the training context size which could be much larger than allocated.

## v0.3.4

### Added
- **Recursive streaming search loop** — when the model requests additional searches after receiving results, the proxy now executes them (up to 10 iterations) instead of passing unexecutable `function_call` items to the client. Fixes "Try again" churn with search-heavy queries.
- **Content buffering for search transitions** — buffers content when web search is enabled and discards "transition text" like "Let me search..." when followed by search tool calls. Prevents intermediate model commentary from appearing in client output.
- **Search result sources in web_search_call** — `web_search_call` output items now include a `sources` array with URL citations, matching the Responses API spec and enabling proper Codex search result display.
- **Think tag filtering for Chat Completions** — `<think>...</think>` tags are now stripped from Chat Completions responses (streaming and non-streaming), not just Responses API. Reasoning models using think tags now work cleanly with all API formats.
- **External backend detection for health checks** — backends pointing to external APIs (api.openai.com, api.anthropic.com, etc.) are now detected and only checked once at startup, then updated based on actual usage. Prevents spamming external APIs with health check requests.
- **Per-model sampling defaults** — new `defaults:` config section per model to set default `temperature`, `top_p`, `top_k`, `max_new_tokens`, and `stop` parameters. Defaults are injected into requests that don't specify them, useful for backends like SGLang that lack server-side default configuration.

### Fixed
- **Tool call event duplication** — when the proxy executes searches, it no longer emits `function_call` events followed by `web_search_call` events for the same search. Only the `web_search_call` items are emitted.
- **Pending search calls at iteration limit** — when the search loop hits max iterations with pending search tool calls, they are now discarded instead of being emitted as orphaned `function_call` items.

---

### Added
- **Model availability tracking** — background health checker probes each backend every 30 seconds using HEAD requests, tracking online/offline status per model. New `GET /v1/models/status` endpoint exposes real-time health data. Config generator page now displays Online/Offline badges for each model including error messages when offline.

### Fixed
- **Responses API auto-detection with SGLang** — native passthrough probe now treats HTTP 500 and 405 as "not supported" (in addition to 404), falling back to Chat Completions translation. SGLang returns 500 for unrecognized routes instead of 404, which previously caused the proxy to retry native passthrough indefinitely instead of falling back.


## v0.3.3

### Fixed
- **PowerShell Tavily MCP config** — `claude mcp add-json` has quoting issues in PowerShell. Config generator now writes MCP server config directly to `~/.claude.json` using native PowerShell JSON handling

## v0.3.2

### Added
- **`/v1/messages/count_tokens` endpoint** — proxies to native Anthropic backends, returns rough estimate for translated backends (fixes Claude Code context management)
- **Standalone config generator** for GitHub Pages deployment
- **Usage dashboard** requests/tokens chart toggle

### Changed
- Translate `server_tool_use` and `web_search_tool_result` blocks in conversation history so search context survives multi-turn translated conversations
- Post-response search tool loop for Chat Completions clients (OpenCode, Qwen Code): streaming + non-streaming detection and re-send
- Extract `copyResponseHeaders`, `proxyRequestContext`, and `logUsageFromChatResponse` helpers to reduce duplication in proxy
- README: full compatibility matrix, supported clients list, config generator link in docs nav

### Fixed
- **PowerShell config generator** — write `--settings` JSON to a temp file to avoid PowerShell quoting issues with inline JSON containing curly braces and colons

## v0.3.1

### Security
- **SSRF protection for vision pipeline** — image URLs are now validated before forwarding to vision backends. Blocks private/internal network ranges (RFC 1918, loopback, link-local, cloud metadata 169.254.x), non-http(s) schemes, and DNS-rebinding attacks. Data URIs are always allowed.
- **Sanitize backend error responses** — the compact endpoint (`/v1/responses/compact`) was forwarding raw backend error bodies to clients, potentially leaking internal URLs, API keys, or infrastructure details. Now returns a generic error like all other endpoints.
- **Sanitize internal error messages** — Go error strings from translation, pipeline processing, search, and vision model failures are now logged server-side only. Clients receive generic error messages without internal details.
- **Rate limiter eviction at capacity** — when the IP tracker reaches its 100K entry limit, the oldest record is now evicted instead of silently dropping the new entry. Prevents distributed attacks from bypassing rate limiting.

### Changed
- Keepalive goroutine race condition fix consolidated into `runPipelineWithKeepalives()` with `sync.Mutex` (both Messages and Responses handlers)
- Image and PDF caches migrated from `sync.Map` to `boundedCache` (max 1024 entries with full eviction)
- Brave Search URL construction uses `url.QueryEscape` instead of manual string replacement
- `sendChatCompletionsRequest` makes a shallow copy before setting `stream=false` to avoid mutating the caller's map
- `WriteError` now returns context-appropriate error types (authentication_error, rate_limit_error, server_error) instead of always returning invalid_request_error
- Context window detection uses `httputil.NewHTTPClient()` (redirect-refusing) instead of default `http.Client`
- Usage logging deduplicated into shared `logUsageRecord()` helper
- PDF processor uses `normalizeContentParts()` for consistent `[]any`/`[]map[string]any` handling

## v0.3.0

### Added
- **Full Codex CLI compatibility** — all pipeline features (web search, image description, PDF OCR) tested and working end-to-end with Codex
  - Recognize `web_search` tool type (current Codex) in addition to legacy `web_search_preview`
  - Emit proper `reasoning` output items with streaming `reasoning_summary_text.delta` events for Codex's thinking display
  - Emit `web_search_call` output items for Codex's native search UI
  - Handle structured `function_call_output` (arrays/objects) from Codex's `view_image` tool — was silently dropping image data
  - Handle `mcp_tool_call_output` and `mcp_list_tools` item types in Responses API input translation
  - Enrich usage format with `input_tokens_details` / `output_tokens_details` fields
- **Dual vision + OCR image pipeline**
  - User-attached images: vision model description only (no OCR — dedicated OCR models hallucinate on photos)
  - Tool output images (Codex `view_image`, screenshots): dedicated OCR model with `OCR:` prompt
  - Scanned PDFs (Claude Code `processPDFs` fallback): OCR model preferred over vision model, ~17x faster with PaddleOCR-VL
  - Separate cache keys per mode (`:v` for vision, `:o` for OCR)
- **Brave Search API support** — auto-detected from `web_search_key` prefix (`BSA` → Brave, `tvly-` → Tavily). No new config fields needed
- **Proxy MCP search for Qwen Code** — config generator adds proxy `/mcp/sse` endpoint to Qwen Code's `mcpServers`, enabling Brave Search support via proxy
- **Pipeline documentation** (`docs/pipeline.md`) — comprehensive reference for image, PDF, and web search behavior per coding client
- **Recommended model recipes** in quick start and config-reference — Qwen3-VL-8B for vision, PaddleOCR-VL-1.5 for OCR, Tavily/Brave for search

### Changed
- Landing page diagram: split local/cloud backends, add Web Search service, add cloud API passthrough example
- Compatibility matrix: distinguish proxy-side vs client-side features, show OCR model usage, all four clients support web search
- Config generator: per-client search key hints, Qwen Code proxy MCP integration, OpenCode prioritizes client-side Tavily over proxy MCP when key entered
- Renamed "Qwen Coder" → "Qwen Code" throughout

### Fixed
- **Responses API `[]map[string]any` content type mismatch** — vision pipeline failed to detect images from Responses API translation path. Added `normalizeContentParts()` to handle both `[]any` and `[]map[string]any`
- **Structured tool output silently dropped** — `inputItem.Output` was typed as `string` but Codex `view_image` returns `[{type: input_image, ...}]`. Changed to `json.RawMessage` with `translateToolOutput()` for arrays/objects
- **OCR not triggering for Codex PDFs** — heuristic required 3+ images per tool message; Codex sends 1 per `view_image`. Changed to trigger OCR for all tool-role images
- **Config generator syntax error** — stray closing brace in OpenCode MCP config broke the page

## v0.2.1

### Added
- **Processing pipeline** for transparent content handling on text-only backends
  - **Vision pipeline**: images sent to text-only models are described by a vision-capable model and replaced with text. Configurable via `processors.vision` in config.
  - **Web search**: proxy intercepts server-side search tools (`web_search_20250305` for Claude Code, `web_search_preview` for Codex), executes via Tavily, and injects results. Configurable via `processors.web_search_key`. Works in both streaming and non-streaming modes with multi-iteration tool loops.
  - **PDF processing**: text extraction via pure Go library with vision model fallback for scanned/image PDFs. Anthropic `type: "document"` blocks translated to text before sending to backend.
  - **Per-model processor overrides**: `supports_vision`, `force_pipeline`, per-model `processors` block with `vision: none` to disable
  - Auto-infer `supports_vision` on models referenced as vision processors
  - SSE keepalive comments during pipeline processing to prevent client timeout
- **MCP SSE endpoint** (`/mcp/sse`, `/mcp/messages`) exposing `web_search` tool for OpenCode, Qwen Code, and any MCP-compatible client
- **Config generator restored** (full UI, ~1200 lines)
  - Tool selector: Claude Code, Codex, OpenCode, Qwen Code
  - Claude Code: Sonnet/Opus/Haiku model selectors, thinking toggles, `settings.json` and start scripts (.sh/.bat/.ps1)
  - Codex: model, reasoning effort, context window selectors, `config.toml` and start scripts
  - OpenCode: build/plan agent selectors with model checkboxes, `opencode.json`
  - Qwen Code: default + additional model multi-select, `settings.json`
  - Per-OS installation instructions, download buttons, copy-to-clipboard
  - Proxy-side web search awareness: skips client Tavily MCP when proxy has `web_search_key`, uses proxy MCP endpoint for OpenCode
  - SVG logo, "Data Safety" column, `CLAUDE_CODE_DISABLE_1M_CONTEXT` env var
  - MCP config card shown when web search is configured
- **Landing page redesign** with compatibility matrix, visual diagram, and coding agent focus

### Changed
- Consolidated `doc/` into `docs/` for GitHub Pages compatibility
- Moved Docker files into `docker/` directory
- Simplified `docker-compose.yml` to config-file-driven settings
- Rewrote `README.md`, `config.yaml.example`, and all documentation for pipeline features
- `docs/index.html` redesigned with hero section, compatibility matrix, and updated doc links

### Fixed
- **Streaming `content_block_stop` re-buffering**: tool_use stop events were re-buffered by `bufferOrEmit()` after replay, never reaching the client. Claude Code saw incomplete tool_use blocks and couldn't execute tools (Read, Bash, etc.). Fixed by emitting stop events directly after replay.
- **Vision `[]map[string]any` type mismatch**: Messages API translation produces `[]map[string]any` message slices, but `processImages` only handled `[]any`. Images silently passed through unprocessed to text-only backends.
- **Reasoning tokens consuming vision budget**: vision model calls with thinking enabled could produce empty content (all tokens spent on chain-of-thought). Fixed by disabling thinking for vision utility calls.
- **Client context cancellation killing vision calls**: vision HTTP calls now use a dedicated 60s timeout detached from the client connection, surviving client disconnects during processing.
- **Copy button on HTTP**: fallback to `execCommand("copy")` when `navigator.clipboard` API unavailable in non-secure contexts.
- Config page logo sizing (missing `.header-logo` CSS class)

## v0.2.0

### Added
- **OpenAI Responses API support** (`POST /v1/responses`, `POST /v1/responses/compact`)
  - Native passthrough for backends that support the Responses API (e.g. OpenAI, Azure OpenAI)
  - Automatic translation to Chat Completions for backends that don't (vLLM, llama-server, etc.)
  - Auto-detection with cached fallback: probes backend on first request, caches the result
  - Streaming SSE translation with full event lifecycle (created, deltas, done, completed)
  - Reasoning token support: translates `delta.reasoning` from Chat Completions into Responses API reasoning events
  - Context compaction endpoint with model-based summarization fallback for non-native backends
  - Proper `type` field in all SSE event payloads per Responses API spec
  - Streaming error handling: upstream errors wrapped as `response.failed` SSE events
- **Codex CLI support** in the config generator
  - Generates `config.toml` with custom provider, reasoning effort, context window, and web search settings
  - Start command mode using `-c` CLI overrides (no config file changes needed)
  - API keys embedded directly via `experimental_bearer_token` (env var alternative commented in output)
  - Tavily MCP web search integration (with `http_headers` for embedded key)
  - Context window auto-detection displayed in UI with amber highlight when not detected
  - Filters Anthropic-protocol models from Codex model selector
- **`responses_mode` config field** per model: `auto` (default), `native`, or `translate`
  - `native`: always passthrough, never fall back to translation
  - `translate`: always translate to Chat Completions, skip native probe
  - `auto`: probe on first request, cache result, fall back as needed
- **Context window auto-detection** from backends at startup
  - Queries `/v1/models` for `max_model_len` (vLLM), `meta.n_ctx_train` (llama-server), or `max_input_tokens` (Anthropic)
  - Async, non-blocking — failures logged as warnings
  - Results served through `/v1/models` endpoint in `max_model_len` field
  - Manual override via `context_window` config field per model
- **Per-request usage logging** to SQLite with token extraction for OpenAI and Anthropic formats
  - `--log-metrics` CLI flag or `log_metrics` config field
  - Configurable database path via `usage_db` config field
- **Usage dashboard** at `/usage` with password authentication
  - Daily, per-user, and per-model breakdowns with token counts
  - JSON data API at `/usage/data` with configurable time range
  - Rate-limited login with secure cookie-based sessions
- **CLI usage reports**: `--usage-report` and `--model-report` flags with tabular output
- Documentation: `docs/codex.md` (Codex setup, Responses API details), `docs/usage.md` (usage logging and dashboard)

### Changed
- Trusted proxies now update on config reload (previously required a restart)
- Improved error handling throughout: streaming writes, multipart rewriting, and HTTP responses
- Improved IPv6 support for private IP detection in config page
- Rate limiter comments clarified to match actual behavior
- `/v1/models` response now includes `max_model_len` when available
- `fsnotify` correctly listed as direct dependency in go.mod

### Fixed
- Context window detection now holds write lock during config update to prevent race with config reload
- Usage dashboard `?days` parameter capped at 365 to prevent expensive queries
- Responses API streaming handler enforces `maxResponseBodySize` (100 MB) matching the main proxy handler

## v0.1.0

### Added
- OpenAI and Anthropic API passthrough proxy with model routing
- Anthropic Messages API support via `/v1/messages` and explicit `/anthropic/` route prefix
- Anthropic-style client authentication via `x-api-key` header (in addition to `Authorization: Bearer`)
- Backend type configuration (`type: anthropic`) for models using the Anthropic Messages API
  - Sends `x-api-key` header upstream instead of `Authorization: Bearer`
  - Forwards `Anthropic-Version` and `Anthropic-Beta` request headers to upstream
  - Forwards `Request-Id` response header from upstream
  - Preserves `/v1` in upstream path (Anthropic convention: base URL omits `/v1`)
- Model name rewriting (expose friendly names while backends use internal identifiers)
- API key authentication with per-key model access control
- IP-based rate limiting and throttling for failed auth attempts
- Streaming (SSE) support with proper flush handling
- Hot-reload config via filesystem watching and `SIGHUP`
- Graceful shutdown with connection draining
- Interactive `--adduser` CLI for API key creation
- Config generator web UI at `GET /` for Claude Code, Qwen Code, and OpenCode
- Multi-platform builds (Linux, macOS, Windows) and Docker images (amd64, arm64)
- Comprehensive config validation (URLs, types, duplicates, key-model references)
- Security hardening: path allowlist, body size limits, constant-time key comparison, SSRF prevention
